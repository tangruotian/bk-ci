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

package conn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/auth"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/events"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/route"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/session"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

var errRegistrationRejected = errors.New("registration rejected by environment")

// ConfigFetcher 调用 Environment 同步注册并取得初始配置。
// 注册失败时不能发布可接单会话，由客户端重新建连。
type ConfigFetcher interface {
	FetchInitialConfig(ctx context.Context, projectID, agentID string, reg *tunnelv1.RegisterRequest) ([]byte, error)
}

// HTTPConfigFetcher 调用 environment 服务完成 V2 首次注册同步并获取全量初始配置。
type HTTPConfigFetcher struct {
	baseURL      string
	serviceToken string
	client       *http.Client
	jwt          *auth.ServiceJWT
}

// NewHTTPConfigFetcher 创建基于 HTTP 的初始配置拉取器。
func NewHTTPConfigFetcher(baseURL, serviceToken string, jwt *auth.ServiceJWT) *HTTPConfigFetcher {
	return &HTTPConfigFetcher{
		baseURL:      strings.TrimRight(baseURL, "/"),
		serviceToken: serviceToken,
		jwt:          jwt,
		client:       &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 3 * time.Second},
	}
}

// FetchInitialConfig 向 environment 提交注册元数据并拉取节点配置 JSON。
func (f *HTTPConfigFetcher) FetchInitialConfig(
	ctx context.Context, projectID, agentID string, reg *tunnelv1.RegisterRequest,
) ([]byte, error) {
	if f.baseURL == "" {
		return nil, fmt.Errorf("environment url not configured")
	}
	payload, err := json.Marshal(map[string]any{
		"projectId":         projectID,
		"agentId":           agentID,
		"agentVersion":      reg.GetAgentVersion(),
		"workerVersion":     reg.GetWorkerVersion(),
		"os":                reg.GetOs(),
		"arch":              reg.GetArch(),
		"hostname":          reg.GetHostname(),
		"agentIp":           reg.GetAgentIp(),
		"installPath":       reg.GetInstallPath(),
		"startedUser":       reg.GetStartedUser(),
		"transport":         reg.GetTransport(),
		"propsJson":         string(reg.GetPropsJson()),
		"runningBuildsJson": string(reg.GetRunningBuildsJson()),
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(
		ctx, http.MethodPost, f.baseURL+"/api/service/thirdPartyAgent/v2/register", bytes.NewReader(payload),
	)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(tunnelv1.HeaderProjectID, projectID)
	if f.serviceToken != "" {
		req.Header.Set(tunnelv1.HeaderServiceToken, f.serviceToken)
	}
	if err := f.jwt.Authorize(req); err != nil {
		return nil, err
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		return nil, errRegistrationRejected
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("environment register status %d", resp.StatusCode)
	}
	var wrapper struct {
		Status int             `json:"status"`
		Data   json.RawMessage `json:"data"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &wrapper); err != nil {
		return nil, err
	}
	if wrapper.Status != 0 && wrapper.Status != 1 {
		return nil, fmt.Errorf("environment register failed: %d", wrapper.Status)
	}
	if wrapper.Status == 1 || len(wrapper.Data) == 0 || string(wrapper.Data) == "null" {
		return nil, errRegistrationRejected
	}
	return wrapper.Data, nil
}

// CrossPodKicker 抽象当同一 agentId 连接到新副本时通知旧副本关闭残留连接的回调。
type CrossPodKicker func(ctx context.Context, targetPodAddr, agentID, oldSessionID string)

// FrameProcessor 处理 WebSocket 上行帧。
type FrameProcessor struct {
	metricsIntervalSec int32
	podID              string
	routeTTL           time.Duration
	serviceToken       string
	authenticator      *auth.HandshakeAuthenticator
	sessions           *session.Manager
	routes             route.Store
	publisher          *events.Publisher
	cfgFetcher         ConfigFetcher
	kicker             CrossPodKicker
}

// NewFrameProcessor 创建端侧上行帧处理器。
func NewFrameProcessor(
	podID string,
	routeTTL time.Duration,
	serviceToken string,
	authenticator *auth.HandshakeAuthenticator,
	sessions *session.Manager,
	routes route.Store,
	publisher *events.Publisher,
	cfgFetcher ConfigFetcher,
	kicker CrossPodKicker,
	metricsIntervalSec int32,
) *FrameProcessor {
	if metricsIntervalSec <= 0 {
		metricsIntervalSec = 60
	}
	return &FrameProcessor{
		metricsIntervalSec: metricsIntervalSec,
		podID:              podID,
		routeTTL:           routeTTL,
		serviceToken:       serviceToken,
		authenticator:      authenticator,
		sessions:           sessions,
		routes:             routes,
		publisher:          publisher,
		cfgFetcher:         cfgFetcher,
		kicker:             kicker,
	}
}

// HandleFrame 分发单条上行信封：若为挂起 RPC 的应答则直接唤醒调用方，否则处理注册与状态上报。
func (p *FrameProcessor) HandleFrame(
	ctx context.Context, sess *session.Session, id auth.AgentIdentity, env *tunnelv1.Envelope,
) {
	if env == nil {
		return
	}
	if !sess.IsRegistered() && env.Method != tunnelv1.MethodSysRegister {
		return
	}
	if sess.DeliverIncoming(env) {
		return
	}

	switch env.Method {
	case tunnelv1.MethodSysRegister:
		p.handleRegister(ctx, sess, env)
	case tunnelv1.MethodCIBuildWait:
		var wait tunnelv1.BuildWait
		if env.Type != tunnelv1.FrameType_REQ || env.RequestId == "" || json.Unmarshal(env.Payload, &wait) != nil {
			return
		}
		p.sessions.SetWait(sess, wait)
		resp, _ := tunnelv1.NewJSONResp(env, tunnelv1.CodeOK, "", nil)
		_ = sess.SendFrame(resp)
	case tunnelv1.MethodSysStateReport:
		if p.publisher != nil {
			var state tunnelv1.StateReportPayload
			if json.Unmarshal(env.Payload, &state) != nil || state.IdempotencyKey == "" {
				return
			}
			p.publisher.EnqueueReport(events.EventAgentState, sess.ProjectID, sess.AgentID, sess.SessionID, p.podID, env.Payload)
		}
	case tunnelv1.MethodSysMetricsReport:
		// 复用端侧指标节拍做低频路由校验，不给每个 ping 添加 Redis 请求。
		now := time.Now()
		if due := sess.RouteCheckAt.Load(); p.routes != nil && due > 0 && now.UnixMilli() >= due &&
			sess.RouteCheckAt.CompareAndSwap(due, now.Add(routeCheckInterval).UnixMilli()) {
			if err := p.routes.RenewRoute(ctx, sess.AgentID, sess.SessionID, p.routeTTL); errors.Is(err, route.ErrRouteLost) {
				sess.Close("route missing or superseded")
				return
			} else if err != nil {
				sess.RouteCheckAt.Store(now.Add(time.Minute).UnixMilli())
			}
		}
		if p.publisher != nil {
			p.publisher.EnqueueReport(
				events.EventAgentMetrics, sess.ProjectID, sess.AgentID, sess.SessionID, p.podID, env.Payload,
			)
		}
		// 按本会话最近一次签发的时间判断，覆盖首次密钥连接和重复续签。
		if due := sess.RefreshAt.Load(); due > 0 && time.Now().UnixMilli() >= due && sess.RefreshAt.CompareAndSwap(due, 0) {
			p.pushTokenRefresh(ctx, sess)
		}
	default:
		if env.Type == tunnelv1.FrameType_REQ {
			resp, err := tunnelv1.NewJSONResp(
				env, tunnelv1.CodeMethodNotFound, "unsupported upstream method: "+env.Method, nil,
			)
			if err == nil {
				_ = sess.SendFrame(resp)
			}
		}
	}
}

func (p *FrameProcessor) handleRegister(
	ctx context.Context, sess *session.Session, env *tunnelv1.Envelope,
) {
	reg := &tunnelv1.RegisterRequest{}
	if len(env.Payload) > 0 {
		if env.PayloadIsJson {
			_ = json.Unmarshal(env.Payload, reg)
		} else if err := proto.Unmarshal(env.Payload, reg); err != nil {
			resp, _ := tunnelv1.NewProtoResp(env, tunnelv1.CodeInternalError, "invalid register proto", nil)
			_ = sess.SendFrame(resp)
			return
		}
	}

	// 检查重复安装指纹互踢（10 分钟内超过 3 次交替冲突则拒绝后来者并返回 1012）。
	if p.sessions.CheckFingerprintConflict(sess.AgentID, reg.HostFingerprint) {
		resp, _ := tunnelv1.NewProtoResp(
			env, tunnelv1.CodeFingerprintConflict, "duplicate agent fingerprint conflict detected", nil,
		)
		_ = sess.SendFrame(resp)
		go func() {
			time.Sleep(100 * time.Millisecond)
			sess.Close("fingerprint conflict")
		}()
		return
	}

	// 验证身份并不代表注册成功。Environment 必须写入协议快照并返回配置，
	// 才能替换当前连接，避免新版本停在 HTTP_V1 且再也没有注册机会。
	var initCfg json.RawMessage
	var err error
	if p.cfgFetcher != nil {
		fetchCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		initCfg, err = p.cfgFetcher.FetchInitialConfig(fetchCtx, sess.ProjectID, sess.AgentID, reg)
		cancel()
	}
	var cfg tunnelv1.ConfigUpdatePayload
	if err != nil || json.Unmarshal(initCfg, &cfg) != nil || cfg.ParallelTaskCount == nil || cfg.DockerParallelTaskCount == nil {
		code := tunnelv1.CodeDependencyUnavailable
		if errors.Is(err, errRegistrationRejected) {
			code = tunnelv1.CodeForbidden
		}
		resp, _ := tunnelv1.NewProtoResp(env, code, "agent registration failed", nil)
		_ = sess.SendFrame(resp)
		return
	}

	tokenStr, claims, err := p.authenticator.Signer().Issue(sess.ProjectID, sess.AgentID, time.Now())
	if err != nil {
		resp, _ := tunnelv1.NewProtoResp(env, tunnelv1.CodeInternalError, "issue token failed", nil)
		_ = sess.SendFrame(resp)
		return
	}

	ack := &tunnelv1.RegisterAck{
		SessionId:          sess.SessionID,
		SessionToken:       tokenStr,
		TokenExpireUnixMs:  claims.ExpiresAt,
		MetricsIntervalSec: p.metricsIntervalSec,
		InitialConfigJson:  initCfg,
	}
	resp, err := tunnelv1.NewProtoResp(env, tunnelv1.CodeOK, "", ack)
	if err != nil {
		return
	}
	sess.RefreshAt.Store(claims.ExpiresAt - (claims.ExpiresAt-claims.IssuedAt)/3)
	// 先将注册响应入队，再替换原会话。
	if err := sess.SendRegisterAck(reg, resp); err != nil {
		sess.Close("register ack failed")
		return
	}
	p.sessions.Replace(sess)

	rec := route.Record{
		AgentID:       sess.AgentID,
		ProjectID:     sess.ProjectID,
		PodInstanceID: p.podID,
		SessionID:     sess.SessionID,
		Transport:     sess.Transport(),
		ConnectedAt:   sess.ConnectedAt,
	}
	if p.routes != nil {
		prev, err := p.routes.SaveRoute(ctx, rec, p.routeTTL)
		if err != nil {
			log.Printf("[conn] save route degraded for agent %s: %v", sess.AgentID, err)
		} else if prev != nil && prev.PodInstanceID != "" && prev.PodInstanceID != p.podID && p.kicker != nil {
			if addr, alive, addrErr := p.routes.GetPodAddr(ctx, prev.PodInstanceID); addrErr == nil && alive {
				go p.kicker(context.Background(), addr, sess.AgentID, prev.SessionID)
			}
		}
	}

	sess.RouteCheckAt.Store(time.Now().Add(routeCheckInterval).UnixMilli())
	if p.publisher != nil {
		p.publisher.CancelOffline(sess.AgentID)
	}
}

const routeCheckInterval = 5 * time.Minute

func (p *FrameProcessor) pushTokenRefresh(ctx context.Context, sess *session.Session) {
	if p.routes != nil {
		if revoked, err := p.routes.IsRevoked(ctx, sess.AgentID); err == nil && revoked {
			sess.Close("agent revoked")
			return
		}
	}
	tokenStr, claims, err := p.authenticator.Signer().Issue(sess.ProjectID, sess.AgentID, time.Now())
	if err != nil {
		return
	}
	raw, _ := json.Marshal(tunnelv1.TokenRefreshPayload{
		SessionToken:      tokenStr,
		TokenExpireUnixMs: claims.ExpiresAt,
	})
	if err := sess.PushEvent("", tunnelv1.MethodSysTokenRefresh, raw); err != nil {
		sess.RefreshAt.Store(time.Now().UnixMilli())
		return
	}
	sess.RefreshAt.Store(claims.ExpiresAt - (claims.ExpiresAt-claims.IssuedAt)/3)
}

// OnDisconnect 按原会话清理本地及 Redis 路由，再进入离线宽限期。
func (p *FrameProcessor) OnDisconnect(sess *session.Session) {
	if sess == nil {
		return
	}
	sess.Close("transport disconnected")
	removedLocal := p.sessions.RemoveCAS(sess.AgentID, sess.SessionID)
	if p.routes != nil {
		_, _ = p.routes.DeleteRouteCAS(context.Background(), sess.AgentID, sess.SessionID)
	}
	if removedLocal && sess.IsRegistered() && p.publisher != nil {
		p.publisher.ScheduleOffline(sess.ProjectID, sess.AgentID, sess.SessionID, p.podID)
	}
}
