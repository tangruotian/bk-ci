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

package events

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strconv"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/route"
)

// EventKind 定义网关向后台（environment）投递的异步生命周期与状态事件类型。
type EventKind string

const (
	EventAgentOffline EventKind = "AGENT_OFFLINE"
	EventAgentState   EventKind = "AGENT_STATE_REPORT"
	EventAgentMetrics EventKind = "AGENT_METRICS_REPORT"
)

// Message 为投递至 RabbitMQ 的统一 JSON 事件载体。
type Message struct {
	Kind          EventKind `json:"kind"`
	ProjectID     string    `json:"projectId"`
	AgentID       string    `json:"agentId"`
	SessionID     string    `json:"sessionId"`
	PodInstanceID string    `json:"podInstanceId"`

	TimestampMs int64           `json:"timestampMs"`
	Payload     json.RawMessage `json:"payload,omitempty"`
}

// Sink 抽象底层消息投递器（生产使用 AMQP RabbitMQ，单测使用内存捕获器）。
type Sink interface {
	PublishBatch(ctx context.Context, msgs []Message) error
	Close() error
}

// AMQPSink 为基于 RabbitMQ 的事件投递实现，支持断线自动重连。
type AMQPSink struct {
	mu         sync.Mutex
	url        string
	exchange   string
	routingKey string
	conn       *amqp.Connection
	ch         *amqp.Channel
	returned   <-chan amqp.Return
}

// NewAMQPSink 创建 RabbitMQ 投递器。
func NewAMQPSink(url, exchange, routingKey string) *AMQPSink {
	return &AMQPSink{
		url:        url,
		exchange:   exchange,
		routingKey: routingKey,
	}
}

// PublishBatch 将一批事件写入 RabbitMQ；连接异常时清空句柄以便下一轮重连。
func (s *AMQPSink) PublishBatch(ctx context.Context, msgs []Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(msgs) > publishBatchSize {
		return errors.New("batch too large")
	}
	if err := s.ensureChannel(); err != nil {
		return err
	}
	// 批量写完再等 broker 确认，避免串行等待每条消息的往返延迟。
	confirms := make([]*amqp.DeferredConfirmation, 0, len(msgs))
	for _, m := range msgs {
		expiration := m.expiration(time.Now())
		if expiration == "0" {
			continue
		}
		body, err := json.Marshal(m)
		if err != nil {
			s.resetLocked()
			return err
		}
		receipt, err := s.ch.PublishWithDeferredConfirmWithContext(ctx, s.exchange, s.routingKey+".environment", true, false,
			amqp.Publishing{
				ContentType:  "application/json",
				DeliveryMode: amqp.Persistent,
				Expiration:   expiration,
				Timestamp:    time.Now(),
				Body:         body,
			})
		if err != nil {
			s.resetLocked()
			return err
		}
		confirms = append(confirms, receipt)
	}
	for _, receipt := range confirms {
		ok, err := receipt.WaitContext(ctx)
		if err != nil || !ok {
			s.resetLocked()
			if err != nil {
				return err
			}
			return errors.New("rabbitmq rejected event batch")
		}
	}
	// mandatory 消息没有匹配队列时，RabbitMQ 在发布确认前发送 basic.return。
	// 即使收到发布确认，未匹配路由仍算本批投递失败。
	select {
	case <-s.returned:
		s.resetLocked()
		return errors.New("rabbitmq returned unroutable event")
	default:
		return nil
	}
}

func (s *AMQPSink) ensureChannel() error {
	if s.conn != nil && !s.conn.IsClosed() && s.ch != nil && !s.ch.IsClosed() {
		return nil
	}
	s.resetLocked()
	conn, err := amqp.Dial(s.url)
	if err != nil {
		return err
	}
	ch, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return err
	}
	if err = ch.ExchangeDeclare(s.exchange, "direct", true, false, false, false, nil); err == nil {
		err = ch.Confirm(false)
	}
	if err != nil {
		_ = ch.Close()
		_ = conn.Close()
		return err
	}
	s.conn = conn
	s.ch = ch
	s.returned = ch.NotifyReturn(make(chan amqp.Return, publishBatchSize))
	return nil
}

func (s *AMQPSink) resetLocked() {
	if s.ch != nil {
		_ = s.ch.Close()
		s.ch = nil
	}
	if s.conn != nil {
		_ = s.conn.Close()
		s.conn = nil
	}
}

// Close 关闭底层 AMQP 连接。
func (s *AMQPSink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resetLocked()
	return nil
}

// 两个路由键各保留一半的条数预算，并分别限制有效载荷总量。
const maxBacklogSize = 50000
const maxBacklogBytes = 32 << 20

type eventQueue struct {
	items   []Message
	bytes   int
	removed uint64
}

func (m Message) size() int {
	return len(m.Payload) + len(m.AgentID) + len(m.ProjectID) + len(m.SessionID) + len(m.PodInstanceID)
}

func (q *eventQueue) dropFirst() {
	q.bytes -= q.items[0].size()
	q.items[0] = Message{}
	q.items = q.items[1:]
	q.removed++
}

const publishBatchSize = 500

// 只限制快照的有效期，不修改已部署的 RabbitMQ 队列参数或其他状态事件。
const metricsLifetime = 5 * time.Minute

func (m Message) expiration(now time.Time) string {
	if m.Kind != EventAgentMetrics {
		return ""
	}
	remaining := m.TimestampMs + metricsLifetime.Milliseconds() - now.UnixMilli()
	return strconv.FormatInt(min(metricsLifetime.Milliseconds(), max(0, remaining)), 10)
}

type pendingOffline struct {
	projectID string
	agentID   string
	sessionID string
	podID     string
	dueAt     time.Time
}

// Publisher 管理网关事件积压队列（上限 5 万条）、5s 批量投递去抖以及 60s 断连宽限期防假离线校验。
// 并发归属：所有内部队列与待定离线字典受 mu 保护，由后台 loop 协程定期推进。
type Publisher struct {
	mu            sync.Mutex
	sink          Sink
	routes        route.Store
	gracePeriod   time.Duration
	flushInterval time.Duration
	nowFn         func() time.Time
	environment   eventQueue
	flushMu       sync.Mutex
	offlines      map[string]pendingOffline
	cancel        context.CancelFunc
	closeErr      error
	doneCh        chan struct{}
}

// NewPublisher 创建事件发布器。
func NewPublisher(
	sink Sink,
	routes route.Store,
	gracePeriod time.Duration,
	flushInterval time.Duration,
) *Publisher {
	if gracePeriod <= 0 {
		gracePeriod = 60 * time.Second
	}
	if flushInterval <= 0 {
		flushInterval = 5 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &Publisher{
		sink:          sink,
		routes:        routes,
		gracePeriod:   gracePeriod,
		flushInterval: flushInterval,
		nowFn:         time.Now,
		offlines:      make(map[string]pendingOffline),
		cancel:        cancel,
		doneCh:        make(chan struct{}),
	}
	go p.loop(ctx)
	return p
}

// CancelOffline 在重连注册成功时撤销本副本的待发离线事件。
func (p *Publisher) CancelOffline(agentID string) {
	p.mu.Lock()
	delete(p.offlines, agentID)
	p.mu.Unlock()
}

// ScheduleOffline 在连接断开时启动 60s 宽限期，不立即投递离线事件。
func (p *Publisher) ScheduleOffline(projectID, agentID, sessionID, podID string) {
	now := p.nowFn()
	p.mu.Lock()
	p.offlines[agentID] = pendingOffline{
		projectID: projectID,
		agentID:   agentID,
		sessionID: sessionID,
		podID:     podID,
		dueAt:     now.Add(p.gracePeriod),
	}
	p.mu.Unlock()
}

// EnqueueReport 入队端侧上报的状态或监控事件。
func (p *Publisher) EnqueueReport(
	kind EventKind, projectID, agentID, sessionID, podID string, payload []byte,
) {
	if len(payload) > 0 && !json.Valid(payload) {
		return
	}
	now := p.nowFn()
	p.mu.Lock()
	p.appendLocked(Message{
		Kind:          kind,
		ProjectID:     projectID,
		AgentID:       agentID,
		SessionID:     sessionID,
		PodInstanceID: podID,
		TimestampMs:   now.UnixMilli(),
		Payload:       payload,
	})
	p.mu.Unlock()
}

func (p *Publisher) appendLocked(msg Message) {
	q := &p.environment
	size := msg.size()
	if size > maxBacklogBytes {
		return
	}
	for len(q.items) >= maxBacklogSize || q.bytes+size > maxBacklogBytes {
		q.dropFirst()
	}
	q.items = append(q.items, msg)
	q.bytes += size
}

func (p *Publisher) loop(ctx context.Context) {
	defer close(p.doneCh)
	ticker := time.NewTicker(p.flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			final, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			p.FlushOnce(final)
			cancel()
			if p.sink != nil {
				p.closeErr = p.sink.Close()
			}
			return
		case <-ticker.C:
			p.FlushOnce(ctx)
		}
	}
}

// FlushOnce 先投递已排队事件，再限时批量复核离线，防止大规模掉线挡住其他机器。
func (p *Publisher) FlushOnce(ctx context.Context) {
	p.flushMu.Lock()
	defer p.flushMu.Unlock()
	if p.sink == nil || ctx.Err() != nil {
		return
	}
	p.flushQueue(ctx)
	if ctx.Err() != nil {
		return
	}
	now := p.nowFn()
	p.mu.Lock()
	due := make([]pendingOffline, 0, min(len(p.offlines), publishBatchSize))
	ids := make([]string, 0, cap(due))
	for id, item := range p.offlines {
		if !now.Before(item.dueAt) {
			due = append(due, item)
			ids = append(ids, id)
			if len(ids) == publishBatchSize {
				break
			}
		}
	}
	p.mu.Unlock()
	if len(due) == 0 {
		return
	}
	var results map[string]route.LookupResult
	if p.routes != nil {
		lookup, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		var err error
		results, err = p.routes.BatchGetRoutes(lookup, ids)
		if err != nil || lookup.Err() != nil {
			return
		}
	}
	p.mu.Lock()
	empty := len(p.environment.items) == 0
	for _, item := range due {
		// 查询时可能重连，也可能已为新会话安排离线，不能消费新记录。
		if p.offlines[item.agentID] != item {
			continue
		}
		state, known := results[item.agentID]
		if p.routes != nil && (!known || (state.Online && state.Record == nil)) {
			continue
		}
		delete(p.offlines, item.agentID)
		if state.Online && state.Record.SessionID != item.sessionID {
			continue
		}
		p.appendLocked(Message{
			Kind: EventAgentOffline, ProjectID: item.projectID, AgentID: item.agentID,
			SessionID: item.sessionID, PodInstanceID: item.podID, TimestampMs: now.UnixMilli(),
		})
	}
	p.mu.Unlock()
	// 本轮普通事件投递失败时保留到下一轮，不在同一轮重试。
	if empty {
		p.flushQueue(ctx)
	}
}

func (p *Publisher) flushQueue(ctx context.Context) {
	q := &p.environment
	for n := 0; n < maxBacklogSize/publishBatchSize && ctx.Err() == nil; n++ {
		p.mu.Lock()
		size := min(len(q.items), publishBatchSize)
		batch := append([]Message(nil), q.items[:size]...)
		end := q.removed + uint64(size)
		p.mu.Unlock()
		if size == 0 {
			return
		}
		pubCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := p.sink.PublishBatch(pubCtx, batch)
		cancel()
		if err != nil {
			log.Printf("[events] publish %s batch (%d) failed: %v", batch[0].Kind, size, err)
			return
		}
		// 发送时可能因达到上限淘汰队首，不能误删后续消息。
		p.mu.Lock()
		for q.removed < end {
			q.dropFirst()
		}
		p.mu.Unlock()
		if size < publishBatchSize {
			return
		}
	}
}

// Close 中断当前复查，为最后一次尽力投递保留有限时间。
func (p *Publisher) Close() error {
	p.cancel()
	select {
	case <-p.doneCh:
		return p.closeErr
	case <-time.After(5 * time.Second):
		return context.DeadlineExceeded
	}
}
