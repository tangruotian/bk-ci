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
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/route"
)

// EventKind 定义网关向后台（environment / dispatch）投递的异步生命周期与状态事件类型。
type EventKind string

const (
	EventAgentOnline  EventKind = "AGENT_ONLINE"
	EventAgentOffline EventKind = "AGENT_OFFLINE"
	EventAgentState   EventKind = "AGENT_STATE_REPORT"
	EventAgentMetrics EventKind = "AGENT_METRICS_REPORT"
)

// Message 为投递至 RabbitMQ 的统一 JSON 事件载体。
type Message struct {
	Kind          EventKind       `json:"kind"`
	ProjectID     string          `json:"projectId"`
	AgentID       string          `json:"agentId"`
	SessionID     string          `json:"sessionId"`
	PodInstanceID string          `json:"podInstanceId"`
	Transport     string          `json:"transport,omitempty"`
	TimestampMs   int64           `json:"timestampMs"`
	Payload       json.RawMessage `json:"payload,omitempty"`
	onConfirmed   func()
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
		body, err := json.Marshal(m)
		if err != nil {
			s.resetLocked()
			return err
		}
		receipt, err := s.ch.PublishWithDeferredConfirmWithContext(ctx, s.exchange, s.routingKey, true, false,
			amqp.Publishing{
				ContentType:  "application/json",
				DeliveryMode: amqp.Persistent,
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
	// 即使收到了发布确认，也不能删除 Agent 端的发件箱记录。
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

const maxBacklogSize = 100000
const publishBatchSize = 500

type pendingOffline struct {
	projectID string
	agentID   string
	sessionID string
	podID     string
	dueAt     time.Time
}

// Publisher 管理网关事件积压队列（上限 10 万条）、5s 批量投递去抖以及 60s 断连宽限期防假离线校验。
// 并发归属：所有内部队列与待定离线字典受 mu 保护，由后台 loop 协程定期推进。
type Publisher struct {
	mu            sync.Mutex
	sink          Sink
	routes        route.Store
	gracePeriod   time.Duration
	flushInterval time.Duration
	nowFn         func() time.Time
	backlog       []Message
	offlines      map[string]pendingOffline
	stopCh        chan struct{}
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
	p := &Publisher{
		sink:          sink,
		routes:        routes,
		gracePeriod:   gracePeriod,
		flushInterval: flushInterval,
		nowFn:         time.Now,
		offlines:      make(map[string]pendingOffline),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
	go p.loop()
	return p
}

// EnqueueOnline 记录节点上线事件，并立即取消本副本上同一 agentId 尚未到期的断连宽限期任务。
func (p *Publisher) EnqueueOnline(
	projectID, agentID, sessionID, podID, transport string, registerPayload []byte,
) {
	now := p.nowFn()
	p.mu.Lock()
	delete(p.offlines, agentID)
	p.appendLocked(Message{
		Kind:          EventAgentOnline,
		ProjectID:     projectID,
		AgentID:       agentID,
		SessionID:     sessionID,
		PodInstanceID: podID,
		Transport:     transport,
		TimestampMs:   now.UnixMilli(),
		Payload:       registerPayload,
	})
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
	kind EventKind, projectID, agentID, sessionID, podID string, payload []byte, confirmed ...func(),
) {
	var done func()
	if len(confirmed) > 0 {
		done = confirmed[0]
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
		onConfirmed:   done,
	})
	p.mu.Unlock()
}

func (p *Publisher) appendLocked(msg Message) {
	if len(p.backlog) >= maxBacklogSize {
		// 达到 10 万条上限时丢弃最旧一条并告警，防止 MQ 长时间宕机撑爆网关内存。
		log.Printf("[events] backlog reached %d, dropping oldest message", maxBacklogSize)
		p.backlog = p.backlog[1:]
	}
	p.backlog = append(p.backlog, msg)
}

func (p *Publisher) loop() {
	defer close(p.doneCh)
	ticker := time.NewTicker(p.flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.stopCh:
			p.FlushOnce(context.Background())
			return
		case <-ticker.C:
			p.FlushOnce(context.Background())
		}
	}
}

// FlushOnce 检查到期的离线宽限期（二次读 Redis 防跨 Pod 假离线）并批量投递积压事件。
// 暴露为导出方法便于单测注入虚拟时间确定性推进，无需真实 sleep。
func (p *Publisher) FlushOnce(ctx context.Context) {
	now := p.nowFn()
	var dueList []pendingOffline

	p.mu.Lock()
	for agentID, item := range p.offlines {
		if !now.Before(item.dueAt) {
			dueList = append(dueList, item)
			delete(p.offlines, agentID)
		}
	}
	p.mu.Unlock()

	for _, item := range dueList {
		if p.shouldEmitOffline(ctx, item) {
			p.mu.Lock()
			p.appendLocked(Message{
				Kind:          EventAgentOffline,
				ProjectID:     item.projectID,
				AgentID:       item.agentID,
				SessionID:     item.sessionID,
				PodInstanceID: item.podID,
				TimestampMs:   now.UnixMilli(),
			})
			p.mu.Unlock()
		}
	}

	if p.sink == nil {
		return
	}
	// 单次刷新持续排空已累积的批次，限定轮数避免持续流量饿死停机与离线检查。
	for n := 0; n < maxBacklogSize/publishBatchSize && ctx.Err() == nil; n++ {
		p.mu.Lock()
		if len(p.backlog) == 0 {
			p.mu.Unlock()
			return
		}
		batchSize := len(p.backlog)
		if batchSize > publishBatchSize {
			batchSize = publishBatchSize
		}
		batch := make([]Message, batchSize)
		copy(batch, p.backlog[:batchSize])
		p.backlog = p.backlog[batchSize:]
		p.mu.Unlock()

		pubCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := p.sink.PublishBatch(pubCtx, batch)
		cancel()
		if err != nil {
			log.Printf("[events] publish batch (%d) failed, requeueing: %v", len(batch), err)
			p.mu.Lock()
			combined := make([]Message, 0, len(batch)+len(p.backlog))
			combined = append(combined, batch...)
			combined = append(combined, p.backlog...)
			if len(combined) > maxBacklogSize {
				combined = combined[len(combined)-maxBacklogSize:]
			}
			p.backlog = combined
			p.mu.Unlock()
			return
		}
		for _, msg := range batch {
			if msg.onConfirmed != nil {
				msg.onConfirmed()
			}
		}
		if batchSize < publishBatchSize {
			return
		}
	}
}

// shouldEmitOffline 实现 RFC §4.3 关键防假离线二次校验：
// 1. 若路由存储不可达（Redis 故障），延后重新排入宽限期，绝不盲发离线；
// 2. 若 Redis 中已存在新的活跃 sessionId（说明已在其他副本重连成功），直接丢弃本次离线事件。
func (p *Publisher) shouldEmitOffline(ctx context.Context, item pendingOffline) bool {
	if p.routes == nil {
		return true
	}
	rec, _, online, err := p.routes.GetRoute(ctx, item.agentID)
	if err != nil {
		// Redis 暂不可用时推迟 15s 再做校验，避免误判离线。
		p.mu.Lock()
		if _, exists := p.offlines[item.agentID]; !exists {
			item.dueAt = p.nowFn().Add(15 * time.Second)
			p.offlines[item.agentID] = item
		}
		p.mu.Unlock()
		return false
	}
	if online && rec != nil && rec.SessionID != item.sessionID {
		return false
	}
	return true
}

// Close 停止后台刷新协程并关闭底层 Sink。
func (p *Publisher) Close() error {
	close(p.stopCh)
	<-p.doneCh
	if p.sink != nil {
		return p.sink.Close()
	}
	return nil
}
