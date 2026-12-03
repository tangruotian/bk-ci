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

package transport

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/kernel"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/localstate"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

// 连续三轮注册成功后立即断连，检查真实会话是否能触发降级。
func TestV2RegressionQuickDrop(t *testing.T) {
	before := config.GAgentConfig
	defer func() { config.GAgentConfig = before }()
	config.GAgentConfig = &config.AgentConfig{}
	u := websocket.Upgrader{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := u.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		env, _ := tunnelv1.UnmarshalEnvelope(raw)
		resp, _ := tunnelv1.NewProtoResp(env, 0, "", &tunnelv1.RegisterAck{MetricsIntervalSec: 60, SessionId: "test"})
		data, _ := tunnelv1.MarshalEnvelope(resp)
		conn.WriteMessage(websocket.BinaryMessage, data)
		time.Sleep(100 * time.Millisecond)
	}))
	defer s.Close()
	reg := kernel.NewRegistry(runtime.GOOS)
	disp := kernel.NewDispatcher(reg, "")
	defer disp.Close()
	c := NewClient(Options{GatewayHTTPBase: s.URL}, reg, disp, nil, nil)
	for i := 0; i < 3; i++ {
		start := time.Now()
		err := c.runWSSession(context.Background())
		if c.evaluateWSFailure(err, time.Since(start)) {
			return
		}
		t.Logf("drop #%d counter=%d, err=%v", i+1, c.quickDropCounter, err)
	}
	t.Errorf("3 quick drops but no fallback")
}

// 仅放入内存队列，没有写出与对端确认，事件应当仍在持久化发件箱。
func TestV2RegressionOutboxUnsent(t *testing.T) {
	st, err := localstate.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.EnqueueOutbox(tunnelv1.StateReportPayload{
		IdempotencyKey: "k",
		EventType:      localstate.OutboxBuildStartFailed,
	}); err != nil {
		t.Fatal(err)
	}
	c := NewClient(Options{}, nil, nil, st, nil)
	queue := make(chan *tunnelv1.Envelope, 1)
	c.setActiveSender(func(env *tunnelv1.Envelope) error { queue <- env; return nil })
	c.flushOutbox()
	pending, err := st.ListPendingOutbox(2)
	if err != nil || len(pending) != 1 {
		t.Errorf("queued=%d sent=0 pending=%d err=%v", len(queue), len(pending), err)
	}
}

func TestPendingHTTPRetriesCannotBlockTunnel(t *testing.T) {
	st, err := localstate.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	c := NewClient(Options{}, nil, nil, st, nil)
	for i := 0; i < 55; i++ {
		key := fmt.Sprint(i)
		c.retrying.Store(key, true)
		if err := st.EnqueueOutbox(tunnelv1.StateReportPayload{
			IdempotencyKey: key,
			EventType:      localstate.OutboxFinishRetry,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.EnqueueOutbox(tunnelv1.StateReportPayload{
		IdempotencyKey: "event",
		EventType:      localstate.OutboxBuildStartFailed,
	}); err != nil {
		t.Fatal(err)
	}
	n := 0
	c.setActiveSender(func(*tunnelv1.Envelope) error { n++; return nil })
	c.flushOutbox()
	if n != 1 {
		t.Fatal("tunnel event blocked", n)
	}
}
