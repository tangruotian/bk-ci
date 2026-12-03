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

// ConfigFetcher 抽象从 environment 服务同步拉取 Agent 初始配置与原子切换 transport_mode 的接口。
// 当 environment 故障不可达时允许返回错误，网关据此走降级注册（initial_config_json 置空，端侧沿用本地 LKG）。
type ConfigFetcher interface {
	FetchInitialConfig(ctx context.Context, projectID, agentID string, reg *tunnelv1.RegisterRequest) ([]byte, error)
}

// HTTPConfigFetcher 调用 environment 服务完成 V2 首次注册同步并获取全量初始配置。
type HTTPConfigFetcher struct {
	baseURL      string
	serviceToken string
	client       *http.Client
}

// NewHTTPConfigFetcher 创建基于 HTTP 的初始配置拉取器。
func NewHTTPConfigFetcher(baseURL, serviceToken string) *HTTPConfigFetcher {
	return &HTTPConfigFetcher{
		baseURL:      strings.TrimRight(baseURL, "/"),
		serviceToken: serviceToken,
		client:       &http.Client{Timeout: 3 * time.Second},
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
	if f.serviceToken != "" {
		req.Header.Set(tunnelv1.HeaderServiceToken, f.serviceToken)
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
	if wrapper.Status != 0 || len(wrapper.Data) == 0 || string(wrapper.Data) == "null" {
		return nil, errRegistrationRejected
	}
	return wrapper.Data, nil
}

// CrossPodKicker 抽象当同一 agentId 连接到新副本时通知旧副本关闭残留连接的回调。
type CrossPodKicker func(ctx context.Context, targetPodAddr, agentID, oldSessionID string)

// FrameProcessor 统一处理来自 WSS 或 HTTP 长轮询的所有端侧上行 Envelope。
type FrameProcessor struct {
	podID         string
	routeTTL      time.Duration
	serviceToken  string
	authenticator *auth.HandshakeAuthenticator
	sessions      *session.Manager
	routes        route.Store
	publisher     *events.Publisher
	cfgFetcher    ConfigFetcher
	kicker        CrossPodKicker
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
) *FrameProcessor {
	return &FrameProcessor{
		podID:         podID,
		routeTTL:      routeTTL,
		serviceToken:  serviceToken,
		authenticator: authenticator,
		sessions:      sessions,
		routes:        routes,
		publisher:     publisher,
		cfgFetcher:    cfgFetcher,
		kicker:        kicker,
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
	case tunnelv1.MethodSysStateReport:
		if p.publisher != nil {
			var state tunnelv1.StateReportPayload
			if json.Unmarshal(env.Payload, &state) != nil || state.IdempotencyKey == "" {
				return
			}
			aid, sid, key := sess.AgentID, sess.SessionID, state.IdempotencyKey
			p.publisher.EnqueueReport(events.EventAgentState, sess.ProjectID, aid, sid, p.podID, env.Payload, func() {
				// 等消息代理确认后才通知端侧删除。断连则由原始幂等键重发。
				if current, ok := p.sessions.Get(aid); ok && current.SessionID == sid {
					data, _ := json.Marshal(key)
					_ = current.PushEvent("", tunnelv1.MethodSysStateAck, data)
				}
			})
		}
	case tunnelv1.MethodSysMetricsReport:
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

	var initCfg []byte
	if p.cfgFetcher != nil {
		fetchCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		cfgBytes, err := p.cfgFetcher.FetchInitialConfig(fetchCtx, sess.ProjectID, sess.AgentID, reg)
		cancel()
		if errors.Is(err, errRegistrationRejected) {
			resp, _ := tunnelv1.NewProtoResp(env, tunnelv1.CodeForbidden, "agent registration rejected", nil)
			_ = sess.SendFrame(resp)
			return
		}
		if err != nil {
			// environment 暂不可用时返回空的 initial_config_json，让端侧继续使用本地 LKG 配置（RFC §4.3）。
			log.Printf("[conn] environment initial config unavailable for %s, degraded ack: %v", sess.AgentID, err)
		} else {
			initCfg = cfgBytes
		}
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
		MetricsIntervalSec: 60,
		InitialConfigJson:  initCfg,
	}
	resp, err := tunnelv1.NewProtoResp(env, tunnelv1.CodeOK, "", ack)
	if err != nil {
		return
	}
	sess.RefreshAt.Store(claims.ExpiresAt - (claims.ExpiresAt-claims.IssuedAt)/3)
	// 长轮询的 poll 可在 Enqueue 返回前拿到 ACK。先就绪，ACK 入队成功后才替换旧会话。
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

	if p.publisher != nil {
		// 同步注册成功时，Environment 不再反查网关或重复写库；降级时仍保留 MQ 补偿。
		regJSON, _ := json.Marshal(map[string]any{
			"registrationApplied": len(initCfg) > 0,
			"agentVersion":        reg.AgentVersion,
			"workerVersion":       reg.WorkerVersion,
			"os":                  reg.Os,
			"arch":                reg.Arch,
			"hostname":            reg.Hostname,
			"agentIp":             reg.AgentIp,
			"installPath":         reg.InstallPath,
			"startedUser":         reg.StartedUser,
			"hostFingerprint":     reg.HostFingerprint,
			"transport":           sess.Transport(),
			"registryHash":        reg.RegistryHash,
			"propsJson":           validJSON(reg.PropsJson),
			"runningBuildsJson":   validJSON(reg.RunningBuildsJson),
		})
		p.publisher.EnqueueOnline(
			sess.ProjectID, sess.AgentID, sess.SessionID, p.podID, sess.Transport(), regJSON,
		)
	}
}

func validJSON(raw []byte) json.RawMessage {
	if !json.Valid(raw) {
		return nil
	}
	return raw
}

func (p *FrameProcessor) pushTokenRefresh(ctx context.Context, sess *session.Session) {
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
	if p.routes != nil {
		if err := p.routes.RenewRoute(ctx, sess.AgentID, sess.SessionID, p.routeTTL); err != nil {
			log.Printf("[conn] renew agent route: %v", err)
		}
	}
}

// OnDisconnect 在物理连接或长轮询会话终止时执行本地 CAS 摘除、Redis CAS 删路由并排入 60s 离线宽限期。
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
