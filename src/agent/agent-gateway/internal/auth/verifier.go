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
	"crypto/subtle"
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

// AgentIdentity 表示握手通过后确认的节点身份及是否为回源降级放行。
type AgentIdentity struct {
	ProjectID    string `json:"projectId"`
	AgentID      string `json:"agentId"`
	Status       string `json:"status"`
	Zone         string `json:"zone,omitempty"`
	UsedToken    bool   `json:"-"`
	NeedsRefresh bool   `json:"-"`
	DegradedAuth bool   `json:"-"`
}

// VerifyCacheStore 抽象网关用于持久化加盐密钥哈希与 Token 吊销表的存储后端（生产为 Redis，单测可用内存）。
type VerifyCacheStore interface {
	DeleteSecretHash(ctx context.Context, agentID string) error
	SaveSecretHash(ctx context.Context, agentID string, entry CachedVerifyEntry, ttl time.Duration) error
	LoadSecretHash(ctx context.Context, agentID string) (CachedVerifyEntry, bool, error)
	IsRevoked(ctx context.Context, agentID string) (bool, error)
	RevokeAgent(ctx context.Context, agentID string, ttl time.Duration) error
}

// CachedVerifyEntry 保存加盐后的 secretKey SHA-256 摘要（绝不保存明文）及基础节点归属信息。
type CachedVerifyEntry struct {
	ProjectID  string `json:"projectId"`
	AgentID    string `json:"agentId"`
	SaltedHash string `json:"saltedHash"`
	Status     string `json:"status"`
}

// UpstreamVerifier 抽象调用 environment 微服务校验首次握手密钥的客户端。
type UpstreamVerifier interface {
	// VerifySecret 返回 (身份信息, 是否为明确拒绝如不存在/密钥错/已删除, 错误)。
	// 当 upstream 超时或 5xx 时 explicitReject=false, err!=nil，允许触发加盐哈希缓存降级校验。
	VerifySecret(ctx context.Context, projectID, agentID, secretKey string) (AgentIdentity, bool, error)
}

// HTTPUpstreamVerifier 通过 HTTP POST /internal/agent/verify 调用 environment 服务。
type HTTPUpstreamVerifier struct {
	baseURL      string
	serviceToken string
	client       *http.Client
}

// NewHTTPUpstreamVerifier 创建基于 HTTP 的回源校验客户端。
func NewHTTPUpstreamVerifier(baseURL, serviceToken string) *HTTPUpstreamVerifier {
	return &HTTPUpstreamVerifier{
		baseURL:      strings.TrimRight(baseURL, "/"),
		serviceToken: serviceToken,
		client:       &http.Client{Timeout: 4 * time.Second},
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

// VerifySecret 调用 environment 内部校验接口；对 401/403/404 视为明确拒绝（禁止降级），对超时与 5xx 允许降级。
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
	req.Header.Set("Content-Type", "application/json")
	if h.serviceToken != "" {
		req.Header.Set(tunnelv1.HeaderServiceToken, h.serviceToken)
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
// singleflight 回源校验以及后台故障期间的加盐哈希降级校验（对应 RFC §3.2）。
type HandshakeAuthenticator struct {
	signer       *TokenSigner
	upstream     UpstreamVerifier
	store        VerifyCacheStore
	salt         string
	limiter      *rate.Limiter
	verifySem    chan struct{}
	sfGroup      singleflight.Group
	cacheTTL     time.Duration
	nowFn        func() time.Time
	pendingPurge sync.Map
	revokeMu     sync.RWMutex
	revokeCache  map[string]time.Time
}

// NewHandshakeAuthenticator 创建握手鉴权协调器。
func NewHandshakeAuthenticator(
	signer *TokenSigner,
	upstream UpstreamVerifier,
	store VerifyCacheStore,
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
		cacheTTL:    7 * 24 * time.Hour,
		nowFn:       time.Now,
		revokeCache: make(map[string]time.Time),
	}
}

// Signer 返回底层 Token 签发器供注册响应或续签使用。
func (a *HandshakeAuthenticator) Signer() *TokenSigner {
	return a.signer
}

// VerifyBearer 供握手和长轮询共用。已建连的 poll / send 不消耗握手限流额度。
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

// AuthenticateRequest 校验 WSS Upgrade 或 POST /agent-v2/session 请求头。
// 优先检验 Authorization Bearer Token（重连零回源）；无 Token 时执行首次握手 secretKey 校验。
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
			// 全局回源并发已满时优先尝试降级哈希缓存，避免拖垮 environment。
			return a.fallbackVerify(context.Background(), projectID, agentID, saltedHash)
		}

		verifyCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()

		if a.upstream == nil {
			return a.fallbackVerify(verifyCtx, projectID, agentID, saltedHash)
		}
		id, explicitReject, err := a.upstream.VerifySecret(verifyCtx, projectID, agentID, secretKey)
		if err == nil {
			if a.store != nil {
				if err := a.store.SaveSecretHash(verifyCtx, agentID, CachedVerifyEntry{
					ProjectID:  id.ProjectID,
					AgentID:    id.AgentID,
					SaltedHash: saltedHash,
					Status:     id.Status,
				}, a.cacheTTL); err == nil {
					a.pendingPurge.Delete(agentID)
				}
			}
			return id, nil
		}
		if explicitReject {
			if a.store != nil {
				purgeCtx, stop := context.WithTimeout(context.Background(), time.Second)
				defer stop()
				if err := a.store.DeleteSecretHash(purgeCtx, agentID); err != nil {
					a.pendingPurge.Store(agentID, time.Now().Add(a.cacheTTL))
				}
			}
			return AgentIdentity{}, ErrUnauthorized
		}
		fallbackCtx, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		return a.fallbackVerify(fallbackCtx, projectID, agentID, saltedHash)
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

func (a *HandshakeAuthenticator) fallbackVerify(
	ctx context.Context, projectID, agentID, saltedHash string,
) (AgentIdentity, error) {
	if a.store == nil {
		return AgentIdentity{}, ErrVerifyDegraded
	}
	if expiry, blocked := a.pendingPurge.Load(agentID); blocked {
		if time.Now().After(expiry.(time.Time)) || a.store.DeleteSecretHash(ctx, agentID) == nil {
			a.pendingPurge.Delete(agentID)
		}
		return AgentIdentity{}, ErrVerifyDegraded
	}
	cached, ok, err := a.store.LoadSecretHash(ctx, agentID)
	if err != nil || !ok {
		return AgentIdentity{}, ErrVerifyDegraded
	}
	if cached.ProjectID != projectID {
		return AgentIdentity{}, ErrUnauthorized
	}
	if subtle.ConstantTimeCompare([]byte(cached.SaltedHash), []byte(saltedHash)) != 1 {
		return AgentIdentity{}, ErrUnauthorized
	}
	return AgentIdentity{
		ProjectID:    cached.ProjectID,
		AgentID:      cached.AgentID,
		Status:       cached.Status,
		DegradedAuth: true,
	}, nil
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
