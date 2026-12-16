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

package kernel

import (
	"context"
	"testing"
	"time"

	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

func TestRelativeDeadlineWithSkew(t *testing.T) {
	server := time.Unix(1000, 0)
	for _, skew := range []time.Duration{time.Minute, -time.Minute} {
		start := server.Add(skew)
		env := &tunnelv1.Envelope{
			DeadlineUnixMs: server.Add(10 * time.Second).UnixMilli(),
			Meta:           map[string]string{tunnelv1.MetaKeyTimeoutMs: "8500"},
		}
		if got := requestDeadline(start, 20*time.Second, env).Sub(start); got != 8500*time.Millisecond {
			t.Fatal(got)
		}
		if got := requestDeadline(start, time.Second, env).Sub(start); got != time.Second {
			t.Fatal(got)
		}
		env.Meta = nil
		if got := requestDeadline(start, 20*time.Second, env); got.After(server.Add(10 * time.Second)) {
			t.Fatal(got)
		}
	}
}

func TestOutputBudgetStopsBeforeOversizedChunk(t *testing.T) {
	chunks := 0
	w := envelopeStreamWriter{budget: 3, sendFn: func(*tunnelv1.Envelope) error { chunks++; return nil }}
	if w.WriteChunk([]byte("ab")) != nil || w.WriteChunk([]byte("cd")) == nil || chunks != 1 || !w.truncated.Load() {
		t.Fatal("stream was silently truncated")
	}
}

func TestDispatchWithExpiredServerClock(t *testing.T) {
	registry := NewRegistry("linux")
	ran := false
	registry.Register(NewFuncHandler(CapabilityMeta{Name: "test.clock", MaxTimeout: 10 * time.Second},
		func(ctx context.Context, _ Request, _ StreamWriter) (Result, error) {
			ran = ctx.Err() == nil
			return Result{}, ctx.Err()
		}))
	dispatcher := NewDispatcher(registry, "")
	defer dispatcher.Close()
	env := &tunnelv1.Envelope{RequestId: "clock", Type: tunnelv1.FrameType_REQ, Method: "test.clock",
		DeadlineUnixMs: time.Now().Add(-time.Minute).UnixMilli(),
		Meta:           map[string]string{tunnelv1.MetaKeyTimeoutMs: "10000"}}
	var reply *tunnelv1.Envelope
	dispatcher.DispatchEnvelope(context.Background(), env, func(e *tunnelv1.Envelope) error { reply = e; return nil })
	if !ran || reply == nil || reply.Code != tunnelv1.CodeOK {
		t.Fatal("server clock skew blocked dispatch", reply)
	}
}

// 读循环必须在启动异步处理器前登记请求，跟随的 CANCEL 可以立即找到它。
func TestAsyncRequestCancellation(t *testing.T) {
	registry := NewRegistry("linux")
	registry.Register(NewFuncHandler(CapabilityMeta{Name: "test.cancel", MaxTimeout: time.Minute},
		func(ctx context.Context, _ Request, _ StreamWriter) (Result, error) {
			<-ctx.Done()
			return Result{}, ctx.Err()
		}))
	d := NewDispatcher(registry, "")
	defer d.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan int32, 1)
	send := func(frame *tunnelv1.Envelope) error { result <- frame.Code; return nil }
	d.DispatchAsync(ctx, &tunnelv1.Envelope{RequestId: "a", Type: tunnelv1.FrameType_REQ, Method: "test.cancel"}, send)
	if _, ok := d.inFlight.Load("a"); !ok {
		t.Fatal("读协程未登记")
	}
	d.DispatchAsync(ctx, &tunnelv1.Envelope{RequestId: "a", Type: tunnelv1.FrameType_CANCEL}, send)
	select {
	case code := <-result:
		if code == tunnelv1.CodeOK {
			t.Fatal("取消未生效")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("丢失 CANCEL")
	}
}

func TestBuildRequiresRequestAndID(t *testing.T) {
	registry := NewRegistry("linux")
	calls := 0
	registry.Register(NewFuncHandler(CapabilityMeta{Name: tunnelv1.MethodCIBuildStart, MaxTimeout: time.Minute},
		func(context.Context, Request, StreamWriter) (Result, error) { calls++; return Result{}, nil }))
	d := NewDispatcher(registry, "")
	defer d.Close()
	replies := 0
	send := func(*tunnelv1.Envelope) error { replies++; return nil }
	for _, typ := range []tunnelv1.FrameType{tunnelv1.FrameType_EVENT, tunnelv1.FrameType_RESP, tunnelv1.FrameType_STREAM_DATA} {
		d.DispatchEnvelope(t.Context(), &tunnelv1.Envelope{RequestId: "bad", Method: tunnelv1.MethodCIBuildStart, Type: typ}, send)
	}
	req, _ := tunnelv1.NewJSONReq("", "", tunnelv1.MethodCIBuildStart, nil, 0)
	d.DispatchEnvelope(t.Context(), req, send)
	if calls != 0 || replies != 0 {
		t.Fatalf("invalid frame ran handler %d or replied %d", calls, replies)
	}
	req.RequestId = "valid"
	d.DispatchEnvelope(t.Context(), req, send)
	if calls != 1 || replies != 1 {
		t.Fatalf("valid build calls=%d replies=%d", calls, replies)
	}
}
