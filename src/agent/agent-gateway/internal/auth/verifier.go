/*
 * Tencent is pleased to support the open source community by making BK-CI 蓝鲸持续集成平台 available.
 *
 * Copyright (C) 2019 Tencent.  All rights reserved.
 *
 * BK-CI 蓝鲸持续集成平台 is licensed under the MIT license.
 *
 * A copy of the MIT License is included in this file.
 *
 *
 * Terms of the MIT License:
 * ---------------------------------------------------
 * Permission is hereby granted, free of charge, to any person obtaining a copy of this software and associated
 * documentation files (the "Software"), to deal in the Software without restriction, including without limitation the
 * rights to use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies of the Software, and to
 * permit persons to whom the Software is furnished to do so, subject to the following conditions:
 *
 * The above copyright notice and this permission notice shall be included in all copies or substantial portions of
 * the Software.
 *
 * THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR IMPLIED, INCLUDING BUT NOT
 * LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN
 * NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY,
 * WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE
 * SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
 */

package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"

	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

// 握手鉴权错误定义。
var (
	ErrRateLimited    = errors.New("handshake rate limit exceeded")
	ErrUnauthorized   = errors.New("agent authentication failed")
	ErrTokenRevoked   = errors.New("agent session token revoked")
	ErrVerifyDegraded = errors.New("environment verify upstream unavailable")
)

// AgentIdentity 保存通过当前握手验证的节点身份。
type AgentIdentity struct {
	ProjectID    string `json:"projectId"`
	AgentID      string `json:"agentId"`
	Status       string `json:"status"`
	Zone         string `json:"zone,omitempty"`
	UsedToken    bool   `json:"-"`
	NeedsRefresh bool   `json:"-"`
}

// RevocationStore 仅管理令牌吊销，首次握手必须通过实时身份校验。
type RevocationStore interface {
	IsRevoked(ctx context.Context, agentID string) (bool, error)
	RevokeAgent(ctx context.Context, agentID string, ttl time.Duration) error
}

// UpstreamVerifier 抽象调用 environment 微服务校验首次握手密钥的客户端。
type UpstreamVerifier interface {
	// VerifySecret 返回 (身份信息, 是否为明确拒绝如不存在/密钥错/已删除, 错误)。
	// 超时或 5xx 时拒绝本次握手并允许客户端退避重试。
	VerifySecret(ctx context.Context, projectID, agentID, secretKey string) (AgentIdentity, bool, error)
}

// HTTPUpstreamVerifier 通过 HTTP POST /api/service/thirdPartyAgent/v2/verify 调用 environment 服务。
type HTTPUpstreamVerifier struct {
	baseURL      string
	serviceToken string
	client       *http.Client
	jwt          *ServiceJWT
}

// NewHTTPUpstreamVerifier 创建基于 HTTP 的回源校验客户端。
func NewHTTPUpstreamVerifier(baseURL, serviceToken string, jwt *ServiceJWT) *HTTPUpstreamVerifier {
	return &HTTPUpstreamVerifier{
		baseURL:      strings.TrimRight(baseURL, "/"),
		serviceToken: serviceToken,
		jwt:          jwt,
		client:       &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 4 * time.Second},
	}
}

type envVerifyReq struct {
	ProjectID string `json:"projectId"`
	AgentID   string `json:"agentId"`
	SecretKey string `json:"secretKey"`
}

type envVerifyResp struct {
	Status  int           `json:"status"`
	Message string        `json:"message"`
	Data    AgentIdentity `json:"data"`
}

// VerifySecret 区分身份拒绝和临时服务错误。
func (h *HTTPUpstreamVerifier) VerifySecret(
	ctx context.Context, projectID, agentID, secretKey string,
) (AgentIdentity, bool, error) {
	if h.baseURL == "" {
		return AgentIdentity{}, false, ErrVerifyDegraded
	}
	body, err := json.Marshal(envVerifyReq{
		ProjectID: projectID,
		AgentID:   agentID,
		SecretKey: secretKey,
	})
	if err != nil {
		return AgentIdentity{}, false, err
	}
	req, err := http.NewRequestWithContext(
		ctx, http.MethodPost, h.baseURL+"/api/service/thirdPartyAgent/v2/verify", bytes.NewReader(body),
	)
	if err != nil {
		return AgentIdentity{}, false, err
	}
	req.Header.Set(tunnelv1.HeaderProjectID, projectID)
	req.Header.Set("Content-Type", "application/json")
	if h.serviceToken != "" {
		req.Header.Set(tunnelv1.HeaderServiceToken, h.serviceToken)
	}
	if err := h.jwt.Authorize(req); err != nil {
		return AgentIdentity{}, false, err
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return AgentIdentity{}, false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized ||
		resp.StatusCode == http.StatusForbidden ||
		resp.StatusCode == http.StatusNotFound {
		return AgentIdentity{}, true, ErrUnauthorized
	}
	if resp.StatusCode >= 500 {
		return AgentIdentity{}, false, fmt.Errorf("upstream status %d", resp.StatusCode)
	}
	var parsed envVerifyResp
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return AgentIdentity{}, false, err
	}
	// 校验应答必须明确返回本次请求的身份，不能从请求反填缺失字段。
	id := parsed.Data
	if resp.StatusCode != http.StatusOK || parsed.Status != 0 ||
		id.AgentID == "" || id.ProjectID == "" || id.AgentID != agentID || id.ProjectID != projectID {
		return AgentIdentity{}, true, ErrUnauthorized
	}
	return id, false, nil
}

// HandshakeAuthenticator 整合令牌桶握手限速、Bearer Token 本地验签、吊销表 10s 缓存、
// 相同凭据的并发握手共用一次回源请求，仅在请求期间合并。
type HandshakeAuthenticator struct {
	signer      *TokenSigner
	upstream    UpstreamVerifier
	store       RevocationStore
	salt        string
	limiter     *rate.Limiter
	verifySem   chan struct{}
	sfGroup     singleflight.Group
	nowFn       func() time.Time
	revokeMu    sync.RWMutex
	revokeCache map[string]time.Time
}

// NewHandshakeAuthenticator 创建握手鉴权协调器。
func NewHandshakeAuthenticator(
	signer *TokenSigner,
	upstream UpstreamVerifier,
	store RevocationStore,
	salt string,
	ratePerSec int,
	maxVerifyConc int,
) *HandshakeAuthenticator {
	if ratePerSec <= 0 {
		ratePerSec = 500
	}
	if maxVerifyConc <= 0 {
		maxVerifyConc = 128
	}
	return &HandshakeAuthenticator{
		signer:      signer,
		upstream:    upstream,
		store:       store,
		salt:        salt,
		limiter:     rate.NewLimiter(rate.Limit(ratePerSec), ratePerSec),
		verifySem:   make(chan struct{}, maxVerifyConc),
		nowFn:       time.Now,
		revokeCache: make(map[string]time.Time),
	}
}

// Signer 返回底层 Token 签发器供注册响应或续签使用。
func (a *HandshakeAuthenticator) Signer() *TokenSigner {
	return a.signer
}

// VerifyBearer 对重连令牌验签并检查吊销状态。
func (a *HandshakeAuthenticator) VerifyBearer(ctx context.Context, header string) (Claims, error) {
	now := a.nowFn()
	claims, err := a.signer.Verify(header, now)
	if err != nil {
		return Claims{}, ErrUnauthorized
	}
	if a.isAgentRevoked(ctx, claims.AgentID, now) {
		return Claims{}, ErrTokenRevoked
	}
	return claims, nil
}

// AuthenticateRequest 校验 WebSocket Upgrade 请求头。
// 优先检验 Authorization Bearer Token（重连仍需同步注册）；无 Token 时执行首次握手 secretKey 校验。
func (a *HandshakeAuthenticator) AuthenticateRequest(ctx context.Context, h http.Header) (AgentIdentity, error) {
	if !a.limiter.Allow() {
		return AgentIdentity{}, ErrRateLimited
	}
	now := a.nowFn()
	if authHeader := strings.TrimSpace(h.Get(tunnelv1.HeaderAuthorization)); authHeader != "" {
		claims, err := a.VerifyBearer(ctx, authHeader)
		if err != nil {
			return AgentIdentity{}, err
		}
		if project := strings.TrimSpace(h.Get(tunnelv1.HeaderProjectID)); project != "" && project != claims.ProjectID {
			return AgentIdentity{}, ErrUnauthorized
		}
		return AgentIdentity{
			ProjectID:    claims.ProjectID,
			AgentID:      claims.AgentID,
			UsedToken:    true,
			NeedsRefresh: claims.RemainingRatioNeedRefresh(now),
		}, nil
	}

	projectID := strings.TrimSpace(h.Get(tunnelv1.HeaderProjectID))
	agentID := strings.TrimSpace(h.Get(tunnelv1.HeaderAgentID))
	secretKey := strings.TrimSpace(h.Get(tunnelv1.HeaderAgentSecret))
	if projectID == "" || agentID == "" || secretKey == "" {
		return AgentIdentity{}, ErrUnauthorized
	}
	if a.isAgentRevoked(ctx, agentID, now) {
		return AgentIdentity{}, ErrTokenRevoked
	}
	return a.verifyFirstHandshake(ctx, projectID, agentID, secretKey)
}

func (a *HandshakeAuthenticator) verifyFirstHandshake(
	ctx context.Context, projectID, agentID, secretKey string,
) (AgentIdentity, error) {
	saltedHash := a.hashSecret(agentID, secretKey)
	sfKey := projectID + ":" + agentID + ":" + saltedHash

	resCh := a.sfGroup.DoChan(sfKey, func() (any, error) {
		select {
		case a.verifySem <- struct{}{}:
			defer func() { <-a.verifySem }()
		default:
			return AgentIdentity{}, ErrRateLimited
		}

		verifyCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()

		if a.upstream == nil {
			return AgentIdentity{}, ErrVerifyDegraded
		}
		id, explicitReject, err := a.upstream.VerifySecret(verifyCtx, projectID, agentID, secretKey)
		if explicitReject {
			return AgentIdentity{}, ErrUnauthorized
		}
		if err != nil {
			return AgentIdentity{}, ErrVerifyDegraded
		}
		return id, nil
	})

	select {
	case <-ctx.Done():
		return AgentIdentity{}, ctx.Err()
	case res := <-resCh:
		if res.Err != nil {
			return AgentIdentity{}, res.Err
		}
		return res.Val.(AgentIdentity), nil
	}
}

// InvalidateLocalRevokeCache 在收到吊销通知时立即刷新本副本 10s 本地吊销缓存。
func (a *HandshakeAuthenticator) InvalidateLocalRevokeCache(agentID string) {
	a.revokeMu.Lock()
	a.revokeCache[agentID] = a.nowFn().Add(10 * time.Second)
	a.revokeMu.Unlock()
}

func (a *HandshakeAuthenticator) isAgentRevoked(ctx context.Context, agentID string, now time.Time) bool {
	a.revokeMu.RLock()
	until := a.revokeCache[agentID]
	a.revokeMu.RUnlock()
	if now.Before(until) {
		return true
	}
	if a.store == nil {
		return false
	}
	revoked, err := a.store.IsRevoked(ctx, agentID)
	if err != nil {
		// Redis 不可用时按 RFC §5.2 规定默认放行，避免 Redis 抖动踢掉全网连接。
		return false
	}
	// 只缓存已吊销结果，避免另一副本完成吊销后仍用旧的放行结果。
	if revoked {
		a.InvalidateLocalRevokeCache(agentID)
	}
	return revoked
}

func (a *HandshakeAuthenticator) hashSecret(agentID, secretKey string) string {
	sum := sha256.Sum256([]byte(a.salt + ":" + agentID + ":" + secretKey))
	return hex.EncodeToString(sum[:])
}
