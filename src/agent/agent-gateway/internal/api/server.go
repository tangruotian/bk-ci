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

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/audit"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/auth"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/config"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/conn"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/drain"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/events"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/policy"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/route"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/session"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

const headerInternalHop = "X-AGW-Internal-Hop"

// GatewayServer 组装网关对外接入端点（WSS）与对内微服务接口（/internal/v1/*），
// 并内置无状态的跨副本一跳 HTTP 转发器，使后台调用方无需感知 Agent 具体连在哪个副本上。
type GatewayServer struct {
	cfg           *config.Config
	authenticator *auth.HandshakeAuthenticator
	sessions      *session.Manager
	routes        route.Store
	publisher     *events.Publisher
	guard         *policy.Guard
	auditor       *audit.Logger
	drainer       *drain.Drainer
	wsHandler     *conn.WSHandler
	processor     *conn.FrameProcessor
	forwardClient *http.Client
	mux           *http.ServeMux
}

// Dependencies 允许在生产环境与多副本集成测试中注入自定义存储、回源校验与事件接收器。
type Dependencies struct {
	Routes        route.Store
	Verifier      auth.UpstreamVerifier
	ConfigFetcher conn.ConfigFetcher
	EventSink     events.Sink
	Auditor       *audit.Logger
}

// NewGatewayServer 初始化并装配完整的 agent-gateway HTTP 服务实例。
func NewGatewayServer(cfg *config.Config, deps Dependencies) (*GatewayServer, error) {
	signer, err := auth.NewTokenSigner(
		cfg.ActiveKeyID, cfg.ActivePrivKey, cfg.PreviousKeyID, cfg.PreviousPubKey, cfg.TokenTTL,
	)
	if err != nil {
		return nil, err
	}
	authenticator := auth.NewHandshakeAuthenticator(
		signer, deps.Verifier, deps.Routes, cfg.HashSalt, cfg.HandshakeRatePS, cfg.VerifyMaxConc,
	)
	sessMgr := session.NewManager()
	pub := events.NewPublisher(deps.EventSink, deps.Routes, cfg.OfflineGracePeriod, cfg.EventFlushInterval)
	aud := deps.Auditor
	if aud == nil {
		aud = audit.NewLogger(nil)
	}
	guard := policy.NewGuard(cfg.CallerTokens)
	drainer := drain.NewDrainer(sessMgr, cfg.ConsulAddr, cfg.ConsulServiceName+"-"+cfg.PodInstanceID)

	srv := &GatewayServer{
		cfg:           cfg,
		authenticator: authenticator,
		sessions:      sessMgr,
		routes:        deps.Routes,
		publisher:     pub,
		guard:         guard,
		auditor:       aud,
		drainer:       drainer,
		forwardClient: &http.Client{Timeout: 35 * time.Second},
		mux:           http.NewServeMux(),
	}

	processor := conn.NewFrameProcessor(
		cfg.PodInstanceID,
		cfg.RouteFallbackTTL,
		cfg.ServiceToken,
		authenticator,
		sessMgr,
		deps.Routes,
		pub,
		deps.ConfigFetcher,
		srv.kickRemoteSession,
		cfg.MetricsIntervalSec,
	)
	srv.processor = processor
	srv.wsHandler = conn.NewWSHandler(authenticator, processor, cfg.PingInterval, cfg.ReadIdleTimeout)
	srv.registerRoutes()
	return srv, nil
}

// Handler 返回完整的 HTTP 路由处理器。
func (s *GatewayServer) Handler() http.Handler {
	return s.mux
}

// Publisher 返回事件发布器（供优雅停机或测试确定性冲刷调用）。
func (s *GatewayServer) Publisher() *events.Publisher {
	return s.publisher
}

// Sessions 返回本副本会话管理器。
func (s *GatewayServer) Sessions() *session.Manager {
	return s.sessions
}

// Drainer 返回优雅摘流器。
func (s *GatewayServer) Drainer() *drain.Drainer {
	return s.drainer
}

// StartLeaseLoop 启动本副本 5s 一次的存活租约续期协程。
func (s *GatewayServer) StartLeaseLoop(ctx context.Context) {
	if s.routes == nil {
		return
	}
	_ = s.routes.RegisterPodLease(ctx, s.cfg.PodInstanceID, s.cfg.AdvertiseAddr, s.cfg.PodLeaseTTL)
	go func() {
		ticker := time.NewTicker(s.cfg.PodRenewInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = s.routes.RegisterPodLease(
					context.Background(), s.cfg.PodInstanceID, s.cfg.AdvertiseAddr, s.cfg.PodLeaseTTL,
				)
			}
		}
	}()
}

// Close 关闭事件投递器。
func (s *GatewayServer) Close() error {
	return s.publisher.Close()
}

func (s *GatewayServer) registerRoutes() {
	// 健康探针（摘流期间返回 503 让 LB / OpenResty 自动摘除本节点新连接）
	s.mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		if s.drainer.IsDraining() {
			http.Error(w, "draining", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	// 正式多副本的就绪检查。保留 /healthz 供单机调试和存活检查使用。
	s.mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if s.drainer.IsDraining() || s.routes == nil || strings.TrimSpace(s.cfg.RedisAddr) == "" ||
			strings.TrimSpace(s.cfg.EnvironmentBaseURL) == "" || strings.TrimSpace(s.cfg.AMQPURL) == "" ||
			strings.TrimSpace(s.cfg.ServiceToken) == "" {
			http.Error(w, "gateway not ready", http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if addr, alive, err := s.routes.GetPodAddr(ctx, s.cfg.PodInstanceID); err != nil || !alive || addr != s.cfg.AdvertiseAddr {
			http.Error(w, "gateway lease not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	// 对外接入层路由（同时兼容 OpenResty 透传 /agent-v2/* 与剥离前缀后的 /*）
	s.mux.HandleFunc("/agent-v2/ws", s.handleExternalWS)
	s.mux.HandleFunc("/ws", s.handleExternalWS)

	// 对内微服务接口（/internal/v1/*）
	s.mux.HandleFunc("/internal/v1/agents/push:batch", s.withServiceAuth(s.handlePushBatch))
	s.mux.HandleFunc("/internal/v1/agents/online:batch", s.withServiceAuth(s.handleOnlineBatch))
	// MQ 短停不摘除 WS 连接，调度健康由运维单独按副本检查。
	s.mux.HandleFunc("/internal/v1/admin/queue", s.withServiceAuth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		status := s.sessions.QueueStatus()
		code := http.StatusOK
		if !status.Fresh {
			code = http.StatusServiceUnavailable
		}
		writeJSON(w, code, status)
	}))
	s.mux.HandleFunc("/internal/v1/admin/drain", s.withServiceAuth(s.handleAdminDrain))
	s.mux.HandleFunc("/internal/v1/admin/kick", s.withServiceAuth(s.handleAdminKick))
	s.mux.HandleFunc("/internal/v1/admin/revoke", s.withServiceAuth(s.handleAdminRevoke))
	s.mux.HandleFunc("/internal/v1/agents/", s.withServiceAuth(s.handleAgentSubroutes))
}

func (s *GatewayServer) handleExternalWS(w http.ResponseWriter, r *http.Request) {
	if s.drainer.IsDraining() {
		w.Header().Set("Retry-After", "2")
		http.Error(w, "pod draining", http.StatusServiceUnavailable)
		return
	}
	s.wsHandler.ServeHTTP(w, r)
}

func (s *GatewayServer) withServiceAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get(tunnelv1.HeaderServiceToken)
		if !s.guard.AllowPath(s.guard.Principal(token), r.URL.Path) {
			http.Error(w, "forbidden service token", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// handleAgentSubroutes 解析 /internal/v1/agents/{projectId}/{agentId}/{action}（invoke | invoke:stream | capabilities）。
func (s *GatewayServer) handleAgentSubroutes(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/internal/v1/agents/")
	parts := strings.Split(trimmed, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" {
		http.NotFound(w, r)
		return
	}
	projectID, agentID, action := parts[0], parts[1], parts[2]
	switch action {
	case "invoke":
		s.handleInvoke(w, r, projectID, agentID)
	case "invoke:stream":
		s.handleInvokeStream(w, r, projectID, agentID)
	case "capabilities":
		s.handleCapabilities(w, r, projectID, agentID)
	default:
		http.NotFound(w, r)
	}
}

func (s *GatewayServer) handleInvoke(
	w http.ResponseWriter, r *http.Request, projectID, agentID string,
) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	var req tunnelv1.InternalInvokeReq
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	if req.Caller != s.guard.Principal(r.Header.Get(tunnelv1.HeaderServiceToken)) ||
		!s.guard.AllowMethod(req.Caller, req.Method) {
		writeJSON(w, http.StatusOK, tunnelv1.InternalInvokeResp{
			Code:     tunnelv1.CodeForbidden,
			ErrorMsg: "caller " + req.Caller + " not permitted to invoke " + req.Method,
		})
		return
	}

	sess, forwarded := s.locateOrForward(w, r, projectID, agentID, bodyBytes)
	if forwarded {
		return
	}
	if sess == nil {
		return
	}

	if req.Method == tunnelv1.MethodCIBuildStart && !sess.BeginClaim(req.Claim) {
		writeJSON(w, http.StatusOK, tunnelv1.InternalInvokeResp{
			Code: tunnelv1.CodeSlotBusy, NotSent: true, ErrorMsg: "stale build claim",
		})
		return
	}

	timeout := normalizeTimeout(req.TimeoutMs)
	start := time.Now()
	deadline := start.Add(timeout)
	callCtx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()

	respEnv, callErr := sess.Invoke(
		callCtx, req.Method, req.Params, req.TraceID, req.Caller, req.Operator, deadline,
	)
	costMs := time.Since(start).Milliseconds()

	var out tunnelv1.InternalInvokeResp
	out.CostMs = costMs
	if callErr != nil {
		out.Code, out.ErrorMsg = mapCallError(callErr)
		out.NotSent = errors.Is(callErr, session.ErrNotSent)
	} else {
		out.Code = respEnv.Code
		out.ErrorMsg = respEnv.ErrorMsg
		out.Truncated = respEnv.Code == tunnelv1.CodeTruncated
		if len(respEnv.Payload) > 0 {
			if respEnv.PayloadIsJson {
				out.Data = respEnv.Payload
			} else {
				out.Data = decodeKnownProtoPayload(req.Method, respEnv.Payload)
			}
		}
	}

	if req.Method == tunnelv1.MethodCIBuildStart {
		var ack struct {
			Decision string `json:"decision"`
		}
		accepted := out.Code == tunnelv1.CodeOK && json.Unmarshal(out.Data, &ack) == nil && ack.Decision == "ACCEPTED"
		s.sessions.FinishClaim(sess, req.Claim.Docker, accepted)
	}

	s.auditor.Record(audit.Entry{
		TraceID:   req.TraceID,
		Caller:    req.Caller,
		Operator:  req.Operator,
		ProjectID: projectID,
		AgentID:   agentID,
		Method:    req.Method,
		Code:      out.Code,
		CostMs:    costMs,
		RespBytes: len(out.Data),
	})
	writeJSON(w, http.StatusOK, out)
}

func (s *GatewayServer) handleInvokeStream(
	w http.ResponseWriter, r *http.Request, projectID, agentID string,
) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	var req tunnelv1.InternalInvokeReq
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	// 构建只走带会话领取凭证的同步入口。
	if req.Method == tunnelv1.MethodCIBuildStart ||
		req.Caller != s.guard.Principal(r.Header.Get(tunnelv1.HeaderServiceToken)) ||
		!s.guard.AllowMethod(req.Caller, req.Method) {
		http.Error(w, "forbidden method for caller", http.StatusForbidden)
		return
	}

	sess, forwarded := s.locateOrForward(w, r, projectID, agentID, bodyBytes)
	if forwarded || sess == nil {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	timeout := normalizeTimeout(req.TimeoutMs)
	start := time.Now()
	deadline := start.Add(timeout)
	callCtx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()

	streamCh, err := sess.InvokeStream(
		callCtx, req.Method, req.Params, req.TraceID, req.Caller, req.Operator, deadline,
	)
	if err != nil {
		code, msg := mapCallError(err)
		writeJSON(w, http.StatusOK, tunnelv1.InternalInvokeResp{Code: code, ErrorMsg: msg})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	totalBytes := 0
	var finalCode int32
	for {
		select {
		case <-callCtx.Done():
			finalCode = tunnelv1.CodeCanceled
			s.auditor.Record(audit.Entry{
				TraceID:   req.TraceID,
				Caller:    req.Caller,
				Operator:  req.Operator,
				ProjectID: projectID,
				AgentID:   agentID,
				Method:    req.Method,
				Code:      finalCode,
				CostMs:    time.Since(start).Milliseconds(),
				RespBytes: totalBytes,
			})
			return
		case env, open := <-streamCh:
			if !open {
				s.auditor.Record(audit.Entry{
					TraceID:   req.TraceID,
					Caller:    req.Caller,
					Operator:  req.Operator,
					ProjectID: projectID,
					AgentID:   agentID,
					Method:    req.Method,
					Code:      finalCode,
					CostMs:    time.Since(start).Milliseconds(),
					RespBytes: totalBytes,
				})
				return
			}
			totalBytes += len(env.Payload)
			finalCode = env.Code
			eventPayload, _ := json.Marshal(map[string]any{
				"seq":      env.Seq,
				"eof":      env.Type == tunnelv1.FrameType_STREAM_END || env.Type == tunnelv1.FrameType_RESP,
				"code":     env.Code,
				"errorMsg": env.ErrorMsg,
				"data":     string(env.Payload),
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", eventPayload)
			flusher.Flush()
		}
	}
}

func (s *GatewayServer) handleCapabilities(
	w http.ResponseWriter, r *http.Request, projectID, agentID string,
) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	caller := s.guard.Principal(r.Header.Get(tunnelv1.HeaderServiceToken))
	if !s.guard.AllowMethod(caller, tunnelv1.MethodSysDescribe) {
		http.Error(w, "forbidden capability query", http.StatusForbidden)
		return
	}
	sess, forwarded := s.locateOrForward(w, r, projectID, agentID, nil)
	if forwarded || sess == nil {
		return
	}

	hash, cached := sess.RegistryHashAndCachedSchema()
	if len(cached) > 0 {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(cached)
		return
	}

	deadline := time.Now().Add(5 * time.Second)
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	respEnv, err := sess.Invoke(ctx, tunnelv1.MethodSysDescribe, nil, "", caller, "", deadline)
	if err != nil {
		code, msg := mapCallError(err)
		writeJSON(w, http.StatusOK, tunnelv1.InternalInvokeResp{Code: code, ErrorMsg: msg})
		return
	}
	if respEnv.Code == tunnelv1.CodeOK && len(respEnv.Payload) > 0 {
		sess.CacheCapabilitiesSchema(hash, respEnv.Payload)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(respEnv.Payload)
}

func (s *GatewayServer) handlePushBatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req tunnelv1.InternalPushBatchReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	start := time.Now()
	principal := s.guard.Principal(r.Header.Get(tunnelv1.HeaderServiceToken))
	alreadyHopped := r.Header.Get(headerInternalHop) != ""
	results := make([]tunnelv1.InternalPushResult, 0, len(req.Items))
	remoteBatches := make(map[string][]tunnelv1.InternalPushItem)

	for _, item := range req.Items {
		// 批量接口只发送配置事件，构建等需要同步应答的方法不能绕过领取检查。
		if req.Caller != principal || item.Method != tunnelv1.MethodSysConfigUpdate ||
			!s.guard.AllowMethod(principal, item.Method) {
			results = append(results, tunnelv1.InternalPushResult{
				AgentID: item.AgentID,
				Status:  "forbidden",
				Code:    tunnelv1.CodeForbidden,
			})
			continue
		}
		if sess, ok := s.sessions.Get(item.AgentID); ok && sess.IsRegistered() {
			if item.ProjectID != sess.ProjectID {
				results = append(results, tunnelv1.InternalPushResult{
					AgentID: item.AgentID, Status: "forbidden", Code: tunnelv1.CodeForbidden,
				})
				continue
			}
			if err := sess.PushEvent(item.TraceID, item.Method, item.Params); err != nil {
				results = append(results, tunnelv1.InternalPushResult{
					AgentID: item.AgentID,
					Status:  "dropped",
					Code:    tunnelv1.CodeRateLimited,
					Message: err.Error(),
				})
			} else {
				results = append(results, tunnelv1.InternalPushResult{
					AgentID: item.AgentID,
					Status:  "delivered",
					Code:    tunnelv1.CodeOK,
				})
			}
			continue
		}
		if alreadyHopped || s.routes == nil {
			results = append(results, tunnelv1.InternalPushResult{
				AgentID: item.AgentID,
				Status:  "offline",
				Code:    tunnelv1.CodeOffline,
			})
			continue
		}
		rec, podAddr, online, err := s.routes.GetRoute(r.Context(), item.AgentID)
		if err != nil {
			results = append(results, tunnelv1.InternalPushResult{
				AgentID: item.AgentID,
				Status:  "unknown",
				Code:    tunnelv1.CodeDependencyUnavailable,
			})
			continue
		}
		if !online || rec == nil || rec.PodInstanceID == s.cfg.PodInstanceID || podAddr == "" {
			results = append(results, tunnelv1.InternalPushResult{
				AgentID: item.AgentID,
				Status:  "offline",
				Code:    tunnelv1.CodeOffline,
			})
			continue
		}
		remoteBatches[podAddr] = append(remoteBatches[podAddr], item)
	}

	for podAddr, items := range remoteBatches {
		forwardedRes := s.forwardPushBatch(r.Context(), podAddr, req.Caller, items)
		results = append(results, forwardedRes...)
	}
	{
		byAgent := make(map[string][]int32)
		for _, res := range results {
			byAgent[res.AgentID] = append(byAgent[res.AgentID], res.Code)
		}
		for _, item := range req.Items {
			code := tunnelv1.CodeDependencyUnavailable
			if codes := byAgent[item.AgentID]; len(codes) > 0 {
				code = codes[0]
				byAgent[item.AgentID] = codes[1:]
			}
			s.auditor.Record(audit.Entry{
				TraceID:   item.TraceID,
				Caller:    principal,
				ProjectID: item.ProjectID,
				AgentID:   item.AgentID,
				Method:    item.Method,
				Code:      code,
				CostMs:    time.Since(start).Milliseconds(),
			})
		}
	}
	writeJSON(w, http.StatusOK, tunnelv1.InternalPushBatchResp{Results: results})
}

func (s *GatewayServer) forwardPushBatch(
	ctx context.Context, podAddr, caller string, items []tunnelv1.InternalPushItem,
) []tunnelv1.InternalPushResult {
	raw, _ := json.Marshal(tunnelv1.InternalPushBatchReq{Caller: caller, Items: items})
	req, err := http.NewRequestWithContext(
		ctx, http.MethodPost, strings.TrimRight(podAddr, "/")+"/internal/v1/agents/push:batch", bytes.NewReader(raw),
	)
	if err == nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(headerInternalHop, "1")
		req.Header.Set(tunnelv1.HeaderServiceToken, s.cfg.CallerTokens[caller])
		resp, doErr := s.forwardClient.Do(req)
		if doErr == nil {
			defer resp.Body.Close()
			var parsed tunnelv1.InternalPushBatchResp
			if json.NewDecoder(resp.Body).Decode(&parsed) == nil {
				return parsed.Results
			}
		}
	}
	fallback := make([]tunnelv1.InternalPushResult, len(items))
	for i, it := range items {
		fallback[i] = tunnelv1.InternalPushResult{
			AgentID: it.AgentID,
			Status:  "unknown",
			Code:    tunnelv1.CodeDependencyUnavailable,
		}
	}
	return fallback
}

// handleOnlineBatch 实现三态在线查询（online / offline / unknown），防止 Redis 异常期间对账任务误杀全网。
func (s *GatewayServer) handleOnlineBatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req tunnelv1.InternalOnlineBatchReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	states := make(map[string]tunnelv1.InternalOnlineItem, len(req.AgentIDs))
	if s.routes == nil {
		for _, id := range req.AgentIDs {
			if sess, ok := s.sessions.Get(id); ok && sess.IsRegistered() {
				states[id] = tunnelv1.InternalOnlineItem{
					State:       tunnelv1.OnlineStateOnline,
					SessionID:   sess.SessionID,
					Transport:   sess.Transport(),
					ConnectedAt: sess.ConnectedAt,
				}
			} else {
				states[id] = tunnelv1.InternalOnlineItem{State: tunnelv1.OnlineStateOffline}
			}
		}
		writeJSON(w, http.StatusOK, tunnelv1.InternalOnlineBatchResp{States: states})
		return
	}

	lookups, err := s.routes.BatchGetRoutes(r.Context(), req.AgentIDs)
	if err != nil {
		for _, id := range req.AgentIDs {
			if sess, ok := s.sessions.Get(id); ok && sess.IsRegistered() {
				states[id] = tunnelv1.InternalOnlineItem{
					State:       tunnelv1.OnlineStateOnline,
					SessionID:   sess.SessionID,
					Transport:   sess.Transport(),
					ConnectedAt: sess.ConnectedAt,
				}
			} else {
				states[id] = tunnelv1.InternalOnlineItem{State: tunnelv1.OnlineStateUnknown}
			}
		}
		writeJSON(w, http.StatusOK, tunnelv1.InternalOnlineBatchResp{
			Degraded: true,
			States:   states,
		})
		return
	}

	for _, id := range req.AgentIDs {
		item, ok := lookups[id]
		if !ok {
			states[id] = tunnelv1.InternalOnlineItem{State: tunnelv1.OnlineStateUnknown}
		} else if item.Online && item.Record != nil {
			states[id] = tunnelv1.InternalOnlineItem{
				State:       tunnelv1.OnlineStateOnline,
				SessionID:   item.Record.SessionID,
				Transport:   item.Record.Transport,
				ConnectedAt: item.Record.ConnectedAt,
			}
		} else {
			states[id] = tunnelv1.InternalOnlineItem{State: tunnelv1.OnlineStateOffline}
		}
	}
	writeJSON(w, http.StatusOK, tunnelv1.InternalOnlineBatchResp{States: states})
}

func (s *GatewayServer) handleAdminDrain(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		WindowSec int `json:"windowSec"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	window := 60 * time.Second
	if req.WindowSec > 0 {
		window = time.Duration(req.WindowSec) * time.Second
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), window+10*time.Second)
		defer cancel()
		s.drainer.Execute(ctx, window)
	}()
	writeJSON(w, http.StatusAccepted, map[string]any{
		"status":         "draining",
		"activeSessions": s.sessions.Count(),
	})
}

func (s *GatewayServer) handleAdminKick(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AgentID   string `json:"agentId"`
		SessionID string `json:"sessionId"`
		Revoked   bool   `json:"revoked"`
	}
	if json.NewDecoder(r.Body).Decode(&req) == nil && req.AgentID != "" {
		// 跨副本接管只结束旧连接，吊销才需要阻断后续握手。
		if req.Revoked {
			s.authenticator.InvalidateLocalRevokeCache(req.AgentID)
		}
		if sess, ok := s.sessions.Get(req.AgentID); ok {
			if req.SessionID == "" || sess.SessionID == req.SessionID {
				sess.Close("kicked by newer session on peer pod")
				s.processor.OnDisconnect(sess)
			}
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (s *GatewayServer) handleAdminRevoke(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AgentID string `json:"agentId"`
	}
	if json.NewDecoder(r.Body).Decode(&req) == nil && req.AgentID != "" {
		// 即使共享吊销或跨副本通知失败，也先清理当前副本上的会话。
		s.authenticator.InvalidateLocalRevokeCache(req.AgentID)
		if sess, ok := s.sessions.Get(req.AgentID); ok {
			sess.Close("agent token revoked")
			s.processor.OnDisconnect(sess)
		}
		if s.routes != nil {
			if err := s.routes.RevokeAgent(r.Context(), req.AgentID, s.cfg.TokenTTL); err != nil {
				http.Error(w, "revoke unavailable", http.StatusServiceUnavailable)
				return
			}
			rec, addr, online, err := s.routes.GetRoute(r.Context(), req.AgentID)
			if err != nil ||
				(online && rec != nil && rec.PodInstanceID != s.cfg.PodInstanceID &&
					!s.kickPeer(r.Context(), addr, req.AgentID, rec.SessionID, true)) {
				http.Error(w, "revoke peer unavailable", http.StatusServiceUnavailable)
				return
			}
		}

	}
	w.WriteHeader(http.StatusOK)
}

func (s *GatewayServer) kickRemoteSession(
	ctx context.Context, targetPodAddr, agentID, oldSessionID string,
) {
	s.kickPeer(ctx, targetPodAddr, agentID, oldSessionID, false)
}

func (s *GatewayServer) kickPeer(ctx context.Context, targetPodAddr, agentID, oldSessionID string, revoked bool) bool {
	raw, _ := json.Marshal(map[string]any{
		"revoked":   revoked,
		"agentId":   agentID,
		"sessionId": oldSessionID,
	})
	req, err := http.NewRequestWithContext(
		ctx, http.MethodPost, strings.TrimRight(targetPodAddr, "/")+"/internal/v1/admin/kick", bytes.NewReader(raw),
	)
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(tunnelv1.HeaderServiceToken, s.cfg.CallerTokens["peer"])
	resp, err := s.forwardClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// locateOrForward 先查本副本内存会话；若不在本副本且尚未经过跨副本转发，则查 Redis 路由透明一跳转发至目标副本。
func (s *GatewayServer) locateOrForward(
	w http.ResponseWriter, r *http.Request, projectID, agentID string, rawBody []byte,
) (*session.Session, bool) {
	if sess, ok := s.sessions.Get(agentID); ok && sess.IsRegistered() {
		if sess.ProjectID != projectID {
			writeJSON(w, http.StatusOK, tunnelv1.InternalInvokeResp{Code: tunnelv1.CodeForbidden, ErrorMsg: "project mismatch"})
			return nil, true
		}
		return sess, false
	}
	if r.Header.Get(headerInternalHop) != "" || s.routes == nil {
		writeJSON(w, http.StatusOK, tunnelv1.InternalInvokeResp{
			Code:     tunnelv1.CodeOffline,
			ErrorMsg: "agent not connected",
		})
		return nil, true
	}

	rec, podAddr, online, err := s.routes.GetRoute(r.Context(), agentID)
	if err != nil {
		writeJSON(w, http.StatusOK, tunnelv1.InternalInvokeResp{
			Code:     tunnelv1.CodeDependencyUnavailable,
			NotSent:  true,
			ErrorMsg: "route dependency unavailable",
		})
		return nil, true
	}
	if !online || rec == nil || rec.PodInstanceID == s.cfg.PodInstanceID || podAddr == "" {
		writeJSON(w, http.StatusOK, tunnelv1.InternalInvokeResp{
			Code:     tunnelv1.CodeOffline,
			ErrorMsg: "agent offline",
		})
		return nil, true
	}

	targetURL := strings.TrimRight(podAddr, "/") + r.URL.RequestURI()
	proxyReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(rawBody))
	if err != nil {
		writeJSON(w, http.StatusOK, tunnelv1.InternalInvokeResp{
			NotSent:  true,
			Code:     tunnelv1.CodeInternalError,
			ErrorMsg: err.Error(),
		})
		return nil, true
	}
	proxyReq.Header = r.Header.Clone()
	proxyReq.Header.Set(headerInternalHop, "1")

	resp, err := s.forwardClient.Do(proxyReq)
	if err != nil {
		writeJSON(w, http.StatusOK, tunnelv1.InternalInvokeResp{
			Code:     tunnelv1.CodeDependencyUnavailable,
			ErrorMsg: "forward peer pod failed: " + err.Error(),
		})
		return nil, true
	}
	defer resp.Body.Close()

	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	flusher, canFlush := w.(http.Flusher)
	if canFlush && strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		buf := make([]byte, 4096)
		for {
			n, readErr := resp.Body.Read(buf)
			if n > 0 {
				_, _ = w.Write(buf[:n])
				flusher.Flush()
			}
			if readErr != nil {
				break
			}
		}
	} else {
		_, _ = io.Copy(w, resp.Body)
	}
	return nil, true
}

func normalizeTimeout(timeoutMs int64) time.Duration {
	if timeoutMs <= 0 {
		return 10 * time.Second
	}
	if timeoutMs > 30000 {
		return 30 * time.Second
	}
	return time.Duration(timeoutMs) * time.Millisecond
}

func mapCallError(err error) (int32, string) {
	switch {
	case errors.Is(err, session.ErrUnconfirmed), errors.Is(err, context.DeadlineExceeded):
		return tunnelv1.CodeTimeout, "agent invoke deadline exceeded"
	case errors.Is(err, context.Canceled):
		return tunnelv1.CodeCanceled, "invoke canceled"
	case errors.Is(err, session.ErrQueueFull):
		return tunnelv1.CodeRateLimited, "agent outbound queue full"
	case errors.Is(err, session.ErrSessionClosed):
		return tunnelv1.CodeOffline, "agent disconnected during invoke"
	default:
		return tunnelv1.CodeInternalError, err.Error()
	}
}

func decodeKnownProtoPayload(method string, raw []byte) json.RawMessage {
	if method == tunnelv1.MethodCIBuildStart {
		ack := &tunnelv1.BuildStartAck{}
		if err := tunnelv1UnmarshalProto(raw, ack); err == nil {
			b, _ := json.Marshal(map[string]any{
				"decision":      ack.Decision.String(),
				"reason":        ack.Reason,
				"runningNormal": ack.RunningNormal,
				"runningDocker": ack.RunningDocker,
			})
			return b
		}
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
