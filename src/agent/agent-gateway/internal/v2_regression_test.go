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

package internal_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/api"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/auth"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/config"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/conn"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/events"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/session"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 检查 Kotlin 调用端使用的请求头名称与绑定的身份。
func TestV2RegressionKotlinHeader(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	server, err := api.NewGatewayServer(&config.Config{
		CallerTokens:  map[string]string{"dispatch": "fixture"},
		ActiveKeyID:   "k1",
		ActivePrivKey: key,
	}, api.Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	r := httptest.NewRequest("POST", "/internal/v1/agents/online:batch", strings.NewReader(`{"agentIds":["test"]}`))
	r.Header.Set("X-DEVOPS-TOKEN", "fixture")
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Errorf("Kotlin service header with matching test token: %d %s", w.Code, w.Body.String())
	}
}

type messages []*tunnelv1.Envelope

func (m *messages) Enqueue(e *tunnelv1.Envelope) error { *m = append(*m, e); return nil }
func (m *messages) Close(string) error                 { return nil }
func (m *messages) TransportName() string              { return "ws" }

// 首次以密钥注册后，将令牌周期缩短至 300 毫秒以检查续签。
func TestV2RegressionRenewal(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := auth.NewTokenSigner("k1", key, "", nil, 300*time.Millisecond)
	verifier := auth.NewHandshakeAuthenticator(signer, nil, nil, "", 1, 1)
	proc := conn.NewFrameProcessor("pod", time.Hour, "", verifier, session.NewManager(), nil, nil, &mockConfigFetcher{}, nil, 0)
	msgs := messages{}
	s := session.NewSession("p", "a", &msgs)
	id := auth.AgentIdentity{ProjectID: "p", AgentID: "a"}
	proc.HandleFrame(context.Background(), s, id, &tunnelv1.Envelope{
		RequestId: "id",
		Type:      tunnelv1.FrameType_REQ,
		Method:    tunnelv1.MethodSysRegister,
	})
	s.RefreshAt.Store(time.Now().Add(-time.Millisecond).UnixMilli())
	proc.HandleFrame(context.Background(), s, id, &tunnelv1.Envelope{
		Type:   tunnelv1.FrameType_EVENT,
		Method: tunnelv1.MethodSysMetricsReport,
	})
	if len(msgs) != 2 {
		t.Errorf("expected register ack and token refresh, got %d messages", len(msgs))
	}
}

// 用内存事件接收器排除网络耗时，模拟每机每分钟一次指标与 12 次默认刷新机会。
func TestV2RegressionPublishCapacity(t *testing.T) {
	sink := &memSink{}
	pub := events.NewPublisher(sink, nil, time.Minute, time.Hour)
	defer pub.Close()
	for i := 0; i < 15000; i++ {
		pub.EnqueueReport(events.EventAgentMetrics, "p", strconv.Itoa(i), "s", "pod", nil)
	}
	for i := 0; i < 12; i++ {
		pub.FlushOnce(context.Background())
	}
	if n := len(sink.All()); n < 15000 {
		t.Errorf("accepted 15000 reports, after 12 flushes published=%d remaining=%d", n, 15000-n)
	}
}
