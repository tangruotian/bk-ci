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

package session

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

// 会话发送与 RPC 调用常见错误。
var (
	ErrNotSent       = errors.New("agent request not enqueued")
	ErrUnconfirmed   = errors.New("agent disconnected before response")
	ErrSessionClosed = errors.New("agent session closed")
	ErrQueueFull     = errors.New("agent session outbound queue full")
)

// Sender 为 WebSocket 单写协程提供帧投递接口。
type Sender interface {
	Enqueue(env *tunnelv1.Envelope) error
	Close(reason string) error
	TransportName() string
}

type pendingCall struct {
	isStream bool
	respCh   chan *tunnelv1.Envelope
	streamCh chan *tunnelv1.Envelope
}

// Session 表示单台在线 V2 Agent 在本网关副本上的统一运行期会话。
type Session struct {
	lanes       [2]buildLane
	SessionID   string
	ProjectID   string
	AgentID     string
	ConnectedAt int64

	sender     Sender
	closed     atomic.Bool
	registered atomic.Bool
	// RefreshAt 由注册或成功续签后设置，不能复用握手时的过期判定。
	RefreshAt    atomic.Int64
	RouteCheckAt atomic.Int64

	mu           sync.RWMutex
	fingerprint  string
	registryHash string
	capRefs      []*tunnelv1.CapabilityRef
	capSchemaRaw []byte
	pending      map[string]*pendingCall
}

// NewSession 创建新的端侧会话包装实例。
func NewSession(projectID, agentID string, sender Sender) *Session {
	return &Session{
		SessionID:   uuid.NewString(),
		ProjectID:   projectID,
		AgentID:     agentID,
		ConnectedAt: time.Now().UnixMilli(),
		sender:      sender,
		pending:     make(map[string]*pendingCall),
	}
}

// Transport 返回会话的传输标识。
func (s *Session) Transport() string {
	return s.sender.TransportName()
}

// MarkRegistered 保存建连首帧 sys.register 上报的指纹与能力摘要，并标记会话进入可接收业务推送态。
func (s *Session) MarkRegistered(req *tunnelv1.RegisterRequest) {
	s.mu.Lock()
	if req != nil {
		s.fingerprint = req.HostFingerprint
		s.registryHash = req.RegistryHash
		s.capRefs = req.Capabilities
		s.capSchemaRaw = nil
	}
	s.mu.Unlock()
	s.registered.Store(true)
}

// SendRegisterAck 在 ACK 对客户端可见前发布注册状态。入队失败时撤销就绪标记。
func (s *Session) SendRegisterAck(req *tunnelv1.RegisterRequest, ack *tunnelv1.Envelope) error {
	s.MarkRegistered(req)
	if err := s.SendFrame(ack); err != nil {
		s.registered.Store(false)
		return err
	}
	return nil
}

// IsRegistered 判断会话是否已完成首帧注册。
func (s *Session) IsRegistered() bool {
	return s.registered.Load()
}

// Fingerprint 返回会话上报的机器指纹。
func (s *Session) Fingerprint() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.fingerprint
}

// RegistryHashAndCachedSchema 返回当前能力集合哈希及本副本已缓存的完整 JSON Schema。
func (s *Session) RegistryHashAndCachedSchema() (string, []byte) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.registryHash, s.capSchemaRaw
}

// CacheCapabilitiesSchema 缓存按 registry_hash 拉取到的完整能力自描述 JSON。
func (s *Session) CacheCapabilitiesSchema(hash string, raw []byte) {
	s.mu.Lock()
	if s.registryHash == hash {
		cp := make([]byte, len(raw))
		copy(cp, raw)
		s.capSchemaRaw = cp
	}
	s.mu.Unlock()
}

// SendFrame 向端侧异步投递单条信封。
func (s *Session) SendFrame(env *tunnelv1.Envelope) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	return s.sender.Enqueue(env)
}

// PushEvent 向端侧异步推送单向事件帧（如 sys.config_update / ci.upgrade.start / sys.uninstall）。
func (s *Session) PushEvent(traceID, method string, params json.RawMessage) error {
	env := &tunnelv1.Envelope{
		RequestId:     uuid.NewString(),
		TraceId:       traceID,
		Type:          tunnelv1.FrameType_EVENT,
		Method:        method,
		PayloadIsJson: len(params) > 0,
		Payload:       params,
	}
	return s.SendFrame(env)
}

// Invoke 向端侧发起同步请求并等待 RESP；若调用方上下文超时或取消，自动向端侧发送 CANCEL 帧释放资源。
func (s *Session) Invoke(
	ctx context.Context,
	method string,
	params json.RawMessage,
	traceID, caller, operator string,
	deadline time.Time,
) (*tunnelv1.Envelope, error) {
	if s.closed.Load() {
		return nil, ErrSessionClosed
	}
	reqID := uuid.NewString()
	call := &pendingCall{
		isStream: false,
		respCh:   make(chan *tunnelv1.Envelope, 1),
	}

	s.mu.Lock()
	if s.closed.Load() {
		s.mu.Unlock()
		return nil, ErrSessionClosed
	}
	s.pending[reqID] = call
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.pending, reqID)
		s.mu.Unlock()
	}()

	meta := map[string]string{
		tunnelv1.MetaKeyCaller: caller,
		tunnelv1.MetaKeyTimeoutMs: strconv.FormatInt(time.Until(deadline).Milliseconds(),
			10),
	}
	if operator != "" {
		meta[tunnelv1.MetaKeyOperator] = operator
	}
	reqEnv := &tunnelv1.Envelope{
		RequestId:      reqID,
		TraceId:        traceID,
		Type:           tunnelv1.FrameType_REQ,
		Method:         method,
		PayloadIsJson:  len(params) > 0,
		Payload:        params,
		DeadlineUnixMs: deadline.UnixMilli(),
		Meta:           meta,
	}
	if err := s.SendFrame(reqEnv); err != nil {
		return nil, errors.Join(ErrNotSent, err)
	}

	select {
	case resp, ok := <-call.respCh:
		if !ok || resp == nil {
			return nil, ErrUnconfirmed
		}
		return resp, nil
	case <-ctx.Done():
		_ = s.SendFrame(&tunnelv1.Envelope{
			RequestId: reqID,
			TraceId:   traceID,
			Type:      tunnelv1.FrameType_CANCEL,
			Method:    method,
		})
		return nil, ctx.Err()
	}
}

// InvokeStream 向端侧发起流式请求（如实时日志流），返回的通道持续产出 STREAM_DATA 直至收到 STREAM_END 或 RESP。
// 当 ctx 结束时自动向端侧补发 CANCEL 帧。
func (s *Session) InvokeStream(
	ctx context.Context,
	method string,
	params json.RawMessage,
	traceID, caller, operator string,
	deadline time.Time,
) (<-chan *tunnelv1.Envelope, error) {
	if s.closed.Load() {
		return nil, ErrSessionClosed
	}
	reqID := uuid.NewString()
	ch := make(chan *tunnelv1.Envelope, 64)
	call := &pendingCall{
		isStream: true,
		streamCh: ch,
	}

	s.mu.Lock()
	if s.closed.Load() {
		s.mu.Unlock()
		return nil, ErrSessionClosed
	}
	s.pending[reqID] = call
	s.mu.Unlock()

	meta := map[string]string{
		tunnelv1.MetaKeyCaller: caller,
		tunnelv1.MetaKeyTimeoutMs: strconv.FormatInt(time.Until(deadline).Milliseconds(),
			10),
	}
	if operator != "" {
		meta[tunnelv1.MetaKeyOperator] = operator
	}
	reqEnv := &tunnelv1.Envelope{
		RequestId:      reqID,
		TraceId:        traceID,
		Type:           tunnelv1.FrameType_REQ,
		Method:         method,
		PayloadIsJson:  len(params) > 0,
		Payload:        params,
		DeadlineUnixMs: deadline.UnixMilli(),
		Meta:           meta,
	}
	if err := s.SendFrame(reqEnv); err != nil {
		s.mu.Lock()
		delete(s.pending, reqID)
		s.mu.Unlock()
		return nil, err
	}

	go func() {
		<-ctx.Done()
		s.mu.Lock()
		_, stillPending := s.pending[reqID]
		delete(s.pending, reqID)
		s.mu.Unlock()
		if stillPending {
			close(ch)
			_ = s.SendFrame(&tunnelv1.Envelope{
				RequestId: reqID,
				TraceId:   traceID,
				Type:      tunnelv1.FrameType_CANCEL,
				Method:    method,
			})
		}
	}()
	return ch, nil
}

// DeliverIncoming 由底层读协程调用，将端侧发回的 RESP / STREAM_DATA / STREAM_END 路由到对应的等待调用方。
// 返回 true 表示该帧已被挂起的 RPC 消费，false 表示属于端侧主动发起的上行请求或事件。
func (s *Session) DeliverIncoming(env *tunnelv1.Envelope) bool {
	if env == nil || env.RequestId == "" {
		return false
	}
	switch env.Type {
	case tunnelv1.FrameType_RESP, tunnelv1.FrameType_STREAM_DATA, tunnelv1.FrameType_STREAM_END:
	default:
		return false
	}

	s.mu.Lock()
	call, ok := s.pending[env.RequestId]
	if !ok {
		s.mu.Unlock()
		return true
	}
	// 投递和摘除必须同在会话锁内，Close 只会取得仍挂起的调用。非阻塞发送不占用读协程。
	defer s.mu.Unlock()
	terminal := env.Type == tunnelv1.FrameType_RESP || env.Type == tunnelv1.FrameType_STREAM_END
	if !call.isStream {
		if terminal {
			delete(s.pending, env.RequestId)
			call.respCh <- env
		}
		return true
	}
	// 始终预留终帧位置。慢消费者收到明确截断信号，不会拿到看似成功但缺块的结果。
	if !terminal && len(call.streamCh) >= cap(call.streamCh)-1 {
		env = &tunnelv1.Envelope{RequestId: env.RequestId, Type: tunnelv1.FrameType_STREAM_END,
			Code: tunnelv1.CodeTruncated, ErrorMsg: "stream consumer too slow", Seq: env.Seq}
		terminal = true
	}
	call.streamCh <- env
	if terminal {
		delete(s.pending, env.RequestId)
		close(call.streamCh)
	}
	return true
}

// SendGoAway 向端侧下发摘流指令，提示其在随机延迟窗口内主动重连到新副本。
func (s *Session) SendGoAway(reason string, minDelayMs, maxDelayMs int32) error {
	payload := &tunnelv1.GoAway{
		Reason:              reason,
		ReconnectMinDelayMs: minDelayMs,
		ReconnectMaxDelayMs: maxDelayMs,
	}
	env, err := tunnelv1.NewProtoResp(&tunnelv1.Envelope{
		RequestId: uuid.NewString(),
		Method:    tunnelv1.MethodSysGoAway,
	}, tunnelv1.CodeOK, "", payload)
	if err != nil {
		return err
	}
	env.Type = tunnelv1.FrameType_GOAWAY
	return s.SendFrame(env)
}

// Close 幂等关闭会话并唤醒所有挂起中的同步与流式 RPC。
func (s *Session) Close(reason string) {
	if !s.closed.CompareAndSwap(false, true) {
		return
	}
	s.mu.Lock()
	pending := s.pending
	s.pending = make(map[string]*pendingCall)
	s.mu.Unlock()

	for id, c := range pending {
		if c.isStream {
			c.streamCh <- &tunnelv1.Envelope{
				RequestId: id,
				Type:      tunnelv1.FrameType_STREAM_END,
				Code:      tunnelv1.CodeDependencyUnavailable,
				ErrorMsg:  "session disconnected",
			}
			close(c.streamCh)
		} else {
			close(c.respCh)
		}
	}
	_ = s.sender.Close(reason)
}
