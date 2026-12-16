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
	"errors"
	"strconv"
	"testing"

	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/route"
	"time"
)

type recoveringSink struct{ attempts int }

func (s *recoveringSink) PublishBatch(_ context.Context, batch []Message) error {
	s.attempts++
	if s.attempts == 1 {
		return errors.New("broker unavailable")
	}
	return nil
}
func (s *recoveringSink) Close() error { return nil }

// 消息发送失败时保留现有有限重试，端侧不维护确认队列。
func TestEventDelivery(t *testing.T) {
	s := &recoveringSink{}
	p := NewPublisher(s, nil, time.Minute, time.Hour)
	defer p.Close()
	p.EnqueueReport(EventAgentState, "p", "a", "s", "owner", []byte("{}"))
	for i, want := range []int{1, 2, 2} {
		p.FlushOnce(context.Background())
		if s.attempts != want {
			t.Fatalf("flush %d: attempts=%d", i, s.attempts)
		}
	}
}

// 上线消息单独投递，普通状态和离线消息仍使用 Environment 的路由键。
type batchProbe struct {
	route.Store
	lookup func(context.Context, []string) (map[string]route.LookupResult, error)
}

func (b batchProbe) BatchGetRoutes(ctx context.Context, ids []string) (map[string]route.LookupResult, error) {
	return b.lookup(ctx, ids)
}

// 先投递已有指标，再按批复核。查路由时重新上线或状态未知的机器均不能发离线。
func TestOfflineBatchAndMetricsExpiry(t *testing.T) {
	now := time.Now()
	if (Message{Kind: EventAgentMetrics, TimestampMs: now.Add(-time.Minute).UnixMilli()}).expiration(now) != "240000" ||
		(Message{Kind: EventAgentMetrics, TimestampMs: now.Add(-metricsLifetime).UnixMilli()}).expiration(now) != "0" ||
		(Message{Kind: EventAgentState}).expiration(now) != "" {
		t.Fatal("错误的指标过期时间")
	}
	sink := &recoveringSink{attempts: 1}
	var p *Publisher
	calls := 0
	probe := batchProbe{lookup: func(ctx context.Context, ids []string) (map[string]route.LookupResult, error) {
		calls++
		if _, ok := ctx.Deadline(); !ok || len(ids) != publishBatchSize || sink.attempts != 2 {
			t.Error("没有先投递指标或离线批次超限")
		}
		p.CancelOffline(ids[0])
		return map[string]route.LookupResult{ids[0]: {}}, nil
	}}
	p = NewPublisher(sink, probe, time.Millisecond, time.Hour)
	p.nowFn = func() time.Time { return now }
	for i := 0; i <= publishBatchSize; i++ {
		p.ScheduleOffline("p", strconv.Itoa(i), "old", "pod")
	}
	p.EnqueueReport(EventAgentMetrics, "p", "other", "s", "pod", nil)
	now = now.Add(time.Second)
	p.FlushOnce(context.Background())
	if calls != 1 || len(p.offlines) != publishBatchSize || sink.attempts != 2 {
		t.Error("旧离线事件覆盖新会话或未知状态")
	}
	p.mu.Lock()
	clear(p.offlines)
	p.mu.Unlock()
	_ = p.Close()
}
