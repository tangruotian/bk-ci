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

package longpoll

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/auth"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/conn"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/route"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/session"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

const (
	maxOutboundBufferBytes = 1 << 20 // 1MB 每会话下行重发缓冲上限（RFC §3.6）
	headerForwardedOnce    = "X-AGW-LP-Forwarded"
)

// lpSession 维护单个 HTTP 长轮询会话的上下行单调序号、未确认重发缓冲与空闲超时时间。
type lpSession struct {
	// sendMu 串行化序号确认与实际处理，不能持有下行 Enqueue 也要用的 mu 调用 HandleFrame。
	sendMu     sync.Mutex
	mu         sync.Mutex
	sid        string
	sess       *session.Session
	identity   auth.AgentIdentity
	outNextSeq uint64
	outBuffer  []tunnelv1.LongPollItem
	outBytes   int
	inLastSeq  uint64
	notifyCh   chan struct{}
	closed     bool
	lastActive time.Time
}

func newLPSession(sid string, id auth.AgentIdentity) *lpSession {
	lp := &lpSession{
		sid:        sid,
		identity:   id,
		notifyCh:   make(chan struct{}, 1),
		lastActive: time.Now(),
	}
	return lp
}

func (lp *lpSession) TransportName() string {
	return tunnelv1.TransportModeLongPoll
}

// Enqueue 将下行帧写入会话重发缓冲（上限 1MB，超出返回队列满 1005），并唤醒正在挂起的 GET /poll。
func (lp *lpSession) Enqueue(env *tunnelv1.Envelope) error {
	raw, err := tunnelv1.MarshalEnvelope(env)
	if err != nil {
		return err
	}
	lp.mu.Lock()
	defer lp.mu.Unlock()
	if lp.closed {
		return session.ErrSessionClosed
	}
	if lp.outBytes+len(raw) > maxOutboundBufferBytes {
		return session.ErrQueueFull
	}
	lp.outNextSeq++
	lp.outBuffer = append(lp.outBuffer, tunnelv1.LongPollItem{
		Seq:      lp.outNextSeq,
		Envelope: raw,
	})
	lp.outBytes += len(raw)
	select {
	case lp.notifyCh <- struct{}{}:
	default:
	}
	return nil
}

func (lp *lpSession) Close(_ string) error {
	lp.mu.Lock()
	if !lp.closed {
		lp.closed = true
		close(lp.notifyCh)
	}
	lp.mu.Unlock()
	return nil
}

// ackAndDrain 释放客户端已确认序号（<= ack）的旧消息，并返回当前所有待发送分片。
func (lp *lpSession) ackAndDrain(ack uint64) ([]tunnelv1.LongPollItem, chan struct{}, bool) {
	lp.mu.Lock()
	defer lp.mu.Unlock()
	lp.lastActive = time.Now()
	if lp.closed {
		return nil, nil, true
	}
	if ack > 0 && len(lp.outBuffer) > 0 {
		keepIdx := 0
		for keepIdx < len(lp.outBuffer) && lp.outBuffer[keepIdx].Seq <= ack {
			lp.outBytes -= len(lp.outBuffer[keepIdx].Envelope)
			keepIdx++
		}
		if keepIdx > 0 {
			remaining := make([]tunnelv1.LongPollItem, len(lp.outBuffer)-keepIdx)
			copy(remaining, lp.outBuffer[keepIdx:])
			lp.outBuffer = remaining
		}
	}
	if len(lp.outBuffer) > 0 {
		out := make([]tunnelv1.LongPollItem, len(lp.outBuffer))
		copy(out, lp.outBuffer)
		return out, lp.notifyCh, false
	}
	return nil, lp.notifyCh, false
}

// Handler 实现 /agent-v2/session、/agent-v2/poll、/agent-v2/send 备用长轮询传输，
// 并支持通过 sid 内嵌的 podInstanceId 在多副本网关间无粘性一跳转发（RFC §3.6）。
type Handler struct {
	podID         string
	authenticator *auth.HandshakeAuthenticator
	processor     *conn.FrameProcessor
	routes        route.Store
	pollWait      time.Duration
	idleExpire    time.Duration
	httpClient    *http.Client
	mu            sync.RWMutex
	sessions      map[string]*lpSession
	stopCh        chan struct{}
}

// NewHandler 创建 HTTP 长轮询传输处理器并启动空闲会话回收协程。
func NewHandler(
	podID string,
	authenticator *auth.HandshakeAuthenticator,
	processor *conn.FrameProcessor,
	routes route.Store,
	pollWait time.Duration,
	idleExpire time.Duration,
) *Handler {
	if pollWait <= 0 {
		pollWait = 25 * time.Second
	}
	if idleExpire <= 0 {
		idleExpire = 90 * time.Second
	}
	h := &Handler{
		podID:         podID,
		authenticator: authenticator,
		processor:     processor,
		routes:        routes,
		pollWait:      pollWait,
		idleExpire:    idleExpire,
		httpClient:    &http.Client{Timeout: pollWait + 10*time.Second},
		sessions:      make(map[string]*lpSession),
		stopCh:        make(chan struct{}),
	}
	go h.reapLoop()
	return h
}

// Close 停止后台空闲会话清理协程。
func (h *Handler) Close() {
	close(h.stopCh)
}

func (h *Handler) reapLoop() {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-h.stopCh:
			return
		case <-ticker.C:
			now := time.Now()
			var expired []*lpSession
			h.mu.Lock()
			for sid, lp := range h.sessions {
				lp.mu.Lock()
				idle := now.Sub(lp.lastActive) > h.idleExpire || lp.closed ||
					(!lp.sess.IsRegistered() && now.UnixMilli()-lp.sess.ConnectedAt > 30000)
				lp.mu.Unlock()
				if idle {
					expired = append(expired, lp)
					delete(h.sessions, sid)
				}
			}
			h.mu.Unlock()
			for _, lp := range expired {
				h.processor.OnDisconnect(lp.sess)
			}
		}
	}
}

// HandleCreateSession 处理 POST /agent-v2/session：完成鉴权并直接签发返回 {sid, sessionToken, tokenExpireUnixMs}。
// sid 格式为 "<podInstanceId>.<uuid>"，后续任意副本收到该 sid 均可零查库直接识别归属副本。
func (h *Handler) HandleCreateSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	identity, err := h.authenticator.AuthenticateRequest(r.Context(), r.Header)
	if err != nil {
		if errors.Is(err, auth.ErrRateLimited) {
			w.Header().Set("Retry-After", "3")
			http.Error(w, "handshake rate limited", http.StatusServiceUnavailable)
			return
		}
		if errors.Is(err, auth.ErrVerifyDegraded) {
			w.Header().Set("Retry-After", "5")
			http.Error(w, "verify upstream unavailable", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	tokenStr, claims, err := h.authenticator.Signer().Issue(identity.ProjectID, identity.AgentID, time.Now())
	if err != nil {
		http.Error(w, "issue session token failed", http.StatusInternalServerError)
		return
	}

	sid := h.podID + "." + uuid.NewString()
	lp := newLPSession(sid, identity)
	sess := session.NewSession(identity.ProjectID, identity.AgentID, lp)
	sess.SessionID = sid
	lp.sess = sess

	h.mu.Lock()
	h.sessions[sid] = lp
	h.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(tunnelv1.LongPollSessionResp{
		SID:               sid,
		SessionToken:      tokenStr,
		TokenExpireUnixMs: claims.ExpiresAt,
	})
}

// HandlePoll 处理 GET /agent-v2/poll?sid=&ack=：校验 Bearer Token 与 sid 归属一致，无消息时最多挂起 25s。
func (h *Handler) HandlePoll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	sid := strings.TrimSpace(r.URL.Query().Get("sid"))
	claims, ok := h.verifyBearerForSID(w, r, sid)
	if !ok {
		return
	}
	if forwarded := h.maybeForwardToOwnerPod(w, r, sid); forwarded {
		return
	}

	lp, exists := h.getSession(sid)
	if !exists {
		http.Error(w, "session gone", http.StatusGone)
		return
	}
	if lp.sess.AgentID != claims.AgentID || lp.sess.ProjectID != claims.ProjectID {
		http.Error(w, "session token mismatch", http.StatusUnauthorized)
		return
	}

	var ack uint64
	if ackStr := r.URL.Query().Get("ack"); ackStr != "" {
		ack, _ = strconv.ParseUint(ackStr, 10, 64)
	}

	items, notifyCh, closed := lp.ackAndDrain(ack)
	if closed {
		http.Error(w, "session closed", http.StatusGone)
		return
	}
	if len(items) == 0 {
		timer := time.NewTimer(h.pollWait)
		select {
		case <-r.Context().Done():
			timer.Stop()
			return
		case <-timer.C:
		case _, open := <-notifyCh:
			timer.Stop()
			if !open {
				http.Error(w, "session closed", http.StatusGone)
				return
			}
		}
		// 挂起期间可能在其他副本完成吊销，返回数据前再次校验。
		if _, ok := h.verifyBearerForSID(w, r, sid); !ok {
			return
		}
		items, _, closed = lp.ackAndDrain(ack)
		if closed {
			http.Error(w, "session closed", http.StatusGone)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(tunnelv1.LongPollPollResp{Items: items})
}

// HandleSend 处理 POST /agent-v2/send?sid=：按单调 seq 去重并提交给统一的 FrameProcessor。
func (h *Handler) HandleSend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	sid := strings.TrimSpace(r.URL.Query().Get("sid"))
	claims, ok := h.verifyBearerForSID(w, r, sid)
	if !ok {
		return
	}
	if forwarded := h.maybeForwardToOwnerPod(w, r, sid); forwarded {
		return
	}

	lp, exists := h.getSession(sid)
	if !exists {
		http.Error(w, "session gone", http.StatusGone)
		return
	}
	if lp.sess.AgentID != claims.AgentID || lp.sess.ProjectID != claims.ProjectID {
		http.Error(w, "session token mismatch", http.StatusUnauthorized)
		return
	}

	var req tunnelv1.LongPollSendReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	lp.sendMu.Lock()
	defer lp.sendMu.Unlock()
	var toProcess []*tunnelv1.Envelope
	lp.mu.Lock()
	lp.lastActive = time.Now()
	if lp.closed {
		lp.mu.Unlock()
		http.Error(w, "session closed", http.StatusGone)
		return
	}
	for _, item := range req.Items {
		// 严格按单调递增序号去重，已处理过的重发包直接跳过仅回写 ack。
		if item.Seq <= lp.inLastSeq {
			continue
		}
		if item.Seq != lp.inLastSeq+1 {
			break
		}
		// 坏帧不可能通过重传修复；拒绝这次发送并要求创建新会话，禁止确认未处理的数据。
		env, err := tunnelv1.UnmarshalEnvelope(item.Envelope)
		if err != nil || env.Type == tunnelv1.FrameType(0) {
			lp.mu.Unlock()
			h.processor.OnDisconnect(lp.sess)
			http.Error(w, "invalid envelope, reconnect", http.StatusGone)
			return
		}
		lp.inLastSeq = item.Seq
		toProcess = append(toProcess, env)
	}
	ack := lp.inLastSeq
	id := lp.identity
	lp.mu.Unlock()

	for _, env := range toProcess {
		h.processor.HandleFrame(r.Context(), lp.sess, id, env)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(tunnelv1.LongPollSendResp{Ack: ack})
}

func (h *Handler) getSession(sid string) (*lpSession, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	lp, ok := h.sessions[sid]
	return lp, ok
}

func (h *Handler) verifyBearerForSID(
	w http.ResponseWriter, r *http.Request, sid string,
) (auth.Claims, bool) {
	if sid == "" {
		http.Error(w, "missing sid", http.StatusBadRequest)
		return auth.Claims{}, false
	}
	authHeader := strings.TrimSpace(r.Header.Get(tunnelv1.HeaderAuthorization))
	if authHeader == "" {
		http.Error(w, "missing bearer token", http.StatusUnauthorized)
		return auth.Claims{}, false
	}
	claims, err := h.authenticator.VerifyBearer(r.Context(), authHeader)
	if err != nil {
		http.Error(w, "invalid bearer token", http.StatusUnauthorized)
		return auth.Claims{}, false
	}
	return claims, true
}

// maybeForwardToOwnerPod 解析 sid 前缀中的目标 podInstanceId；若不属于本副本且尚未转发过，
// 则查询目标副本地址并透明完成一跳 HTTP 代理转发；若目标副本已重启离线，直接返回 410 Gone 通知端侧重建会话。
func (h *Handler) maybeForwardToOwnerPod(
	w http.ResponseWriter, r *http.Request, sid string,
) bool {
	dotIdx := strings.IndexByte(sid, '.')
	if dotIdx <= 0 {
		return false
	}
	ownerPodID := sid[:dotIdx]
	if ownerPodID == h.podID {
		return false
	}
	if r.Header.Get(headerForwardedOnce) != "" || h.routes == nil {
		http.Error(w, "session owner pod unavailable", http.StatusGone)
		return true
	}
	addr, alive, err := h.routes.GetPodAddr(r.Context(), ownerPodID)
	if err != nil || !alive || addr == "" {
		http.Error(w, "session owner pod gone", http.StatusGone)
		return true
	}

	var bodyBytes []byte
	if r.Body != nil {
		bodyBytes, _ = io.ReadAll(io.LimitReader(r.Body, 2<<20))
	}
	targetURL := strings.TrimRight(addr, "/") + r.URL.RequestURI()
	proxyReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(bodyBytes))
	if err != nil {
		http.Error(w, "forward build failed", http.StatusBadGateway)
		return true
	}
	proxyReq.Header = r.Header.Clone()
	proxyReq.Header.Set(headerForwardedOnce, "1")

	resp, err := h.httpClient.Do(proxyReq)
	if err != nil {
		http.Error(w, "forward owner pod failed", http.StatusGone)
		return true
	}
	defer resp.Body.Close()

	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
	return true
}
