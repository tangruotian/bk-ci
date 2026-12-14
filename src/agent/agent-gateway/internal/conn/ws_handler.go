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
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/auth"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/session"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

const (
	highPrioQueueCap = 128
	lowPrioQueueCap  = 256
	wsWriteTimeout   = 10 * time.Second
)

// sharedWriteBufferPool 按 RFC §3.1 显式启用连接间共享写缓冲池，写时借用、写完归还，
// 将单副本 1.5~2 万空闲长连接下的缓冲内存开销压到最低。
var sharedWriteBufferPool = &sync.Pool{}

// WSHandler 处理 /agent-v2/ws 的 WebSocket 握手升级、双优先级单写协程、服务端 30s Ping 与上行读循环。
type WSHandler struct {
	authenticator   *auth.HandshakeAuthenticator
	processor       *FrameProcessor
	upgrader        websocket.Upgrader
	pingInterval    time.Duration
	readIdleTimeout time.Duration
}

// NewWSHandler 创建 WebSocket 接入处理器。
func NewWSHandler(
	authenticator *auth.HandshakeAuthenticator,
	processor *FrameProcessor,
	pingInterval time.Duration,
	readIdleTimeout time.Duration,
) *WSHandler {
	if pingInterval <= 0 {
		pingInterval = 30 * time.Second
	}
	if readIdleTimeout <= 0 {
		readIdleTimeout = 90 * time.Second
	}
	return &WSHandler{
		authenticator: authenticator,
		processor:     processor,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  2048,
			WriteBufferSize: 2048,
			WriteBufferPool: sharedWriteBufferPool,
			CheckOrigin:     func(_ *http.Request) bool { return true },
		},
		pingInterval:    pingInterval,
		readIdleTimeout: readIdleTimeout,
	}
}

// ServeHTTP 先完成握手鉴权与限速检查（限速返回 503 + Retry-After），再升级为 WebSocket 长连接。
func (h *WSHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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

	wsConn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	wsConn.SetReadLimit(tunnelv1.MaxEnvelopeBytes + 4096)
	_ = wsConn.SetReadDeadline(time.Now().Add(h.readIdleTimeout))
	wsConn.SetPongHandler(func(_ string) error {
		return wsConn.SetReadDeadline(time.Now().Add(h.readIdleTimeout))
	})

	sender := newWSSender(wsConn, h.pingInterval)
	sess := session.NewSession(identity.ProjectID, identity.AgentID, sender)
	defer h.processor.OnDisconnect(sess)
	// 仅靠读超时无法回收一直发送心跳但未注册的连接。
	watchdog := time.AfterFunc(30*time.Second, func() {
		if !sess.IsRegistered() {
			sess.Close("registration timeout")
		}
	})
	defer watchdog.Stop()

	go sender.writeLoop()
	h.readLoop(r.Context(), wsConn, sess, identity)
}

func (h *WSHandler) readLoop(
	ctx context.Context, wsConn *websocket.Conn, sess *session.Session, id auth.AgentIdentity,
) {
	for {
		msgType, raw, err := wsConn.ReadMessage()
		if err != nil {
			return
		}
		_ = wsConn.SetReadDeadline(time.Now().Add(h.readIdleTimeout))
		if msgType != websocket.BinaryMessage {
			continue
		}
		env, err := tunnelv1.UnmarshalEnvelope(raw)
		if err != nil {
			continue
		}
		h.processor.HandleFrame(ctx, sess, id, env)
	}
}

// wsSender 实现单写协程 + 双优先级发送队列，避免 gorilla/websocket 并发写 panic 并防止大流分片阻塞控制指令。
type wsSender struct {
	conn         *websocket.Conn
	highCh       chan queuedFrame
	lowCh        chan queuedFrame
	closeCh      chan struct{}
	closeOnce    sync.Once
	pingInterval time.Duration
}

func newWSSender(conn *websocket.Conn, pingInterval time.Duration) *wsSender {
	return &wsSender{
		conn:         conn,
		highCh:       make(chan queuedFrame, highPrioQueueCap),
		lowCh:        make(chan queuedFrame, lowPrioQueueCap),
		closeCh:      make(chan struct{}),
		pingInterval: pingInterval,
	}
}

func (s *wsSender) TransportName() string {
	return tunnelv1.TransportModeWS
}

// Enqueue 按帧优先级投递；当队列满时触发背压（单向 EVENT 可丢弃，请求/响应返回队列满错误 1005）。
func (s *wsSender) Enqueue(env *tunnelv1.Envelope) error {
	raw, err := tunnelv1.MarshalEnvelope(env)
	if err != nil {
		return err
	}
	select {
	case <-s.closeCh:
		return session.ErrSessionClosed
	default:
	}

	target := s.lowCh
	if tunnelv1.IsHighPriorityFrame(env) {
		target = s.highCh
	}
	select {
	case target <- queuedFrame{raw: raw, deadline: env.DeadlineUnixMs}:
		return nil
	default:
		return session.ErrQueueFull
	}
}

func (s *wsSender) writeLoop() {
	ticker := time.NewTicker(s.pingInterval)
	defer func() {
		ticker.Stop()
		_ = s.conn.Close()
	}()

	for {
		// 严格优先排空高优先级队列，确保构建派发、RPC 响应和 CANCEL 不被流式日志阻塞。
		select {
		case <-s.closeCh:
			return
		case raw := <-s.highCh:
			if !s.writeBinary(raw) {
				return
			}
			continue
		default:
		}

		select {
		case <-s.closeCh:
			return
		case raw := <-s.highCh:
			if !s.writeBinary(raw) {
				return
			}
		case raw := <-s.lowCh:
			if !s.writeBinary(raw) {
				return
			}
		case <-ticker.C:
			_ = s.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
			if err := s.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

type queuedFrame struct {
	raw      []byte
	deadline int64
}

// 绝对时间由本机 Gateway 生成，在真正写 WS 前扣除排队耗时；Agent 仍只按相对预算计时。
func (f queuedFrame) forWrite(now time.Time) []byte {
	if f.deadline <= 0 {
		return f.raw
	}
	remaining := f.deadline - now.UnixMilli()
	if remaining <= 0 {
		return nil
	}
	env, err := tunnelv1.UnmarshalEnvelope(f.raw)
	if err != nil {
		return nil
	}
	if _, ok := env.Meta[tunnelv1.MetaKeyTimeoutMs]; !ok {
		return f.raw
	}
	env.Meta[tunnelv1.MetaKeyTimeoutMs] = strconv.FormatInt(remaining, 10)
	raw, err := tunnelv1.MarshalEnvelope(env)
	if err != nil {
		return nil
	}
	return raw
}

func (s *wsSender) writeBinary(frame queuedFrame) bool {
	raw := frame.forWrite(time.Now())
	if raw == nil {
		return true
	}
	_ = s.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	return s.conn.WriteMessage(websocket.BinaryMessage, raw) == nil
}

func (s *wsSender) Close(_ string) error {
	s.closeOnce.Do(func() {
		close(s.closeCh)
		_ = s.conn.Close()
	})
	return nil
}
