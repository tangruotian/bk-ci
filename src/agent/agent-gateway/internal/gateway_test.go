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
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/api"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/audit"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/auth"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/config"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/drain"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/events"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/route"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/session"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

type mockVerifier struct {
	down        atomic.Bool
	verifyCalls atomic.Int32
	validSecret map[string]string
}

func (m *mockVerifier) VerifySecret(
	_ context.Context, projectID, agentID, secretKey string,
) (auth.AgentIdentity, bool, error) {
	m.verifyCalls.Add(1)
	if m.down.Load() {
		return auth.AgentIdentity{}, false, auth.ErrVerifyDegraded
	}
	expected, ok := m.validSecret[agentID]
	if !ok || expected != secretKey {
		return auth.AgentIdentity{}, true, auth.ErrUnauthorized
	}
	return auth.AgentIdentity{
		ProjectID: projectID,
		AgentID:   agentID,
		Status:    "IMPORT_OK",
	}, false, nil
}

type mockConfigFetcher struct {
	down atomic.Bool
}

func (f *mockConfigFetcher) FetchInitialConfig(
	_ context.Context, projectID, agentID string, _ *tunnelv1.RegisterRequest,
) ([]byte, error) {
	if f.down.Load() {
		return nil, auth.ErrVerifyDegraded
	}
	return json.Marshal(map[string]any{
		"projectId":               projectID,
		"agentId":                 agentID,
		"parallelTaskCount":       4,
		"dockerParallelTaskCount": 2,
	})
}

type memSink struct {
	mu   sync.Mutex
	msgs []events.Message
}

func (s *memSink) PublishBatch(_ context.Context, batch []events.Message) error {
	s.mu.Lock()
	s.msgs = append(s.msgs, batch...)
	s.mu.Unlock()
	return nil
}

func (s *memSink) Close() error { return nil }

func (s *memSink) All() []events.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]events.Message, len(s.msgs))
	copy(cp, s.msgs)
	return cp
}

type gatewayNode struct {
	cfg *config.Config
	srv *api.GatewayServer
	ts  *httptest.Server
}

func newTestCluster(
	t *testing.T,
	sharedStore *route.MemoryStore,
	verifier *mockVerifier,
	fetcher *mockConfigFetcher,
	sink *memSink,
) (*gatewayNode, *gatewayNode) {
	t.Helper()
	_, sharedPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key failed: %v", err)
	}

	makeNode := func(podID string) *gatewayNode {
		cfg := &config.Config{
			PodInstanceID: podID,
			ActiveKeyID:   "k1",
			ActivePrivKey: sharedPriv,
			TokenTTL:      72 * time.Hour,
			HashSalt:      "unit-test-salt",
			ServiceToken:  "svc-secret",
			CallerTokens: map[string]string{
				"dispatch":    "dispatch-test",
				"environment": "environment-test",
				"admin":       "admin-test",
				"diag":        "diag-test",
				"ai-bridge":   "ai-bridge-test",
				"peer":        "peer-test",
			},
			HandshakeRatePS:    1000,
			VerifyMaxConc:      64,
			PingInterval:       20 * time.Second,
			ReadIdleTimeout:    60 * time.Second,
			OfflineGracePeriod: 150 * time.Millisecond,
			EventFlushInterval: 10 * time.Second,
			PodLeaseTTL:        15 * time.Second,
			PodRenewInterval:   5 * time.Second,
			RouteFallbackTTL:   24 * time.Hour,
		}
		gw, gwErr := api.NewGatewayServer(cfg, api.Dependencies{
			Routes:        sharedStore,
			Verifier:      verifier,
			ConfigFetcher: fetcher,
			EventSink:     sink,
			Auditor:       audit.NewLogger(io.Discard),
		})
		if gwErr != nil {
			t.Fatalf("NewGatewayServer failed: %v", gwErr)
		}
		ts := httptest.NewServer(gw.Handler())
		cfg.AdvertiseAddr = ts.URL
		_ = sharedStore.RegisterPodLease(context.Background(), podID, ts.URL, time.Minute)
		t.Cleanup(func() {
			ts.Close()
			_ = gw.Close()
		})
		return &gatewayNode{cfg: cfg, srv: gw, ts: ts}
	}

	return makeNode("pod-uuid-1"), makeNode("pod-uuid-2")
}

// 跨副本重连可以复用令牌，但仍需成功注册，后台不可用时不接管旧连接。
func TestMultiPodWSRegistrationAndCrossPodInvoke(t *testing.T) {
	store := route.NewMemoryStore()
	verifier := &mockVerifier{validSecret: map[string]string{"ag-1": "sec-123"}}
	fetcher := &mockConfigFetcher{}
	sink := &memSink{}
	pod1, pod2 := newTestCluster(t, store, verifier, fetcher, sink)

	// 1. 首次握手连接到 Pod-1，使用 secret 头
	wsURL1 := "ws" + strings.TrimPrefix(pod1.ts.URL, "http") + "/agent-v2/ws"
	hdr := http.Header{}
	hdr.Set(tunnelv1.HeaderProjectID, "p1")
	hdr.Set(tunnelv1.HeaderAgentID, "ag-1")
	hdr.Set(tunnelv1.HeaderAgentSecret, "sec-123")

	conn1, _, err := websocket.DefaultDialer.Dial(wsURL1, hdr)
	if err != nil {
		t.Fatalf("first ws dial failed: %v", err)
	}
	defer conn1.Close()

	ack1 := sendWSRegister(t, conn1, "fp-host-a")
	if ack1.SessionToken == "" || len(ack1.InitialConfigJson) == 0 {
		t.Fatalf("expected non-empty token and initial config, got %+v", ack1)
	}
	if verifier.verifyCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 upstream verify call, got %d", verifier.verifyCalls.Load())
	}

	pod1.srv.Sessions().ApplySnapshot(&session.QueueSnapshot{Version: 1, Targets: map[string]uint8{"ag-1": 1}})
	wait, _ := tunnelv1.NewJSONReq("wait-1", "", tunnelv1.MethodCIBuildWait, tunnelv1.BuildWait{Normal: true}, 0)
	raw, _ := tunnelv1.MarshalEnvelope(wait)
	if err := conn1.WriteMessage(websocket.BinaryMessage, raw); err != nil {
		t.Fatal(err)
	}
	_, raw, err = conn1.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	reply, err := tunnelv1.UnmarshalEnvelope(raw)
	if err != nil || reply.RequestId != "wait-1" || reply.Code != 0 {
		t.Fatalf("wait ack: %v %v", reply, err)
	}
	var claim *tunnelv1.BuildClaim
	select {
	case claim = <-pod1.srv.Sessions().Claims():
	case <-time.After(time.Second):
		t.Fatal("missing build claim")
	}

	// 启动模拟端侧处理协程：响应 ci.build.start 与流式 diag.agent_logs
	cancelSeen := make(chan struct{}, 1)
	go serveMockAgent(conn1, cancelSeen)

	// 2. 后台通过 Pod-2 调用连在 Pod-1 上的 ag-1（验证跨副本一跳转发 + 调用方白名单）
	// 先验证 ai-bridge 越权调用 ci.build.start 被网关策略直接拦截（返回 1004）
	forbidResp := postInvoke(t, pod2.ts.URL, "p1", "ag-1", tunnelv1.InternalInvokeReq{
		Method: tunnelv1.MethodCIBuildStart,
		Caller: "ai-bridge",
	})
	if forbidResp.Code != tunnelv1.CodeForbidden {
		t.Fatalf("expected forbidden 1004 for ai-bridge calling ci.build.start, got %+v", forbidResp)
	}

	// dispatch 合法调用 ci.build.start
	buildResp := postInvoke(t, pod2.ts.URL, "p1", "ag-1", tunnelv1.InternalInvokeReq{
		Method:    tunnelv1.MethodCIBuildStart,
		Caller:    "dispatch",
		TraceID:   "tr-build-1",
		Claim:     claim,
		TimeoutMs: 5000,
		Params:    json.RawMessage(`{"buildId":"b-1"}`),
	})
	if buildResp.Code != tunnelv1.CodeOK || !strings.Contains(string(buildResp.Data), "ACCEPTED") {
		t.Fatalf("cross-pod ci.build.start failed: %+v", buildResp)
	}

	again := postInvoke(t, pod2.ts.URL, "p1", "ag-1", tunnelv1.InternalInvokeReq{
		Caller: "dispatch", Method: tunnelv1.MethodCIBuildStart, Claim: claim,
	})
	if !again.NotSent {
		t.Fatalf("reused claim: %+v", again)
	}
	// 3. 验证跨副本 SSE 流式调用与客户端断开后的 CANCEL 帧自动透传
	sseCtx, sseCancel := context.WithCancel(context.Background())
	sseBody, _ := json.Marshal(tunnelv1.InternalInvokeReq{
		Method:    tunnelv1.MethodDiagAgentLogs,
		Caller:    "diag",
		TimeoutMs: 5000,
	})
	sseReq, _ := http.NewRequestWithContext(
		sseCtx, http.MethodPost, pod2.ts.URL+"/internal/v1/agents/p1/ag-1/invoke:stream", bytes.NewReader(sseBody),
	)
	sseReq.Header.Set(tunnelv1.HeaderServiceToken, "diag-test")
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("sse invoke failed: %v", err)
	}
	reader := bufio.NewReader(sseResp.Body)
	firstLine, err := reader.ReadString('\n')
	if err != nil || !strings.HasPrefix(firstLine, "data:") {
		t.Fatalf("expected sse data line, got %q err=%v", firstLine, err)
	}
	sseCancel()
	_ = sseResp.Body.Close()
	select {
	case <-cancelSeen:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected CANCEL frame propagated to agent when SSE client disconnected")
	}

	// 4. 模拟 environment 彻底宕机：验证 Bearer Token 跨副本重连到 Pod-2 完全不回源，且旧 Pod-1 宽限期到期不发假离线
	verifier.down.Store(true)
	fetcher.down.Store(true)

	wsURL2 := "ws" + strings.TrimPrefix(pod2.ts.URL, "http") + "/agent-v2/ws"
	tokenHdr := http.Header{}
	tokenHdr.Set(tunnelv1.HeaderAuthorization, "Bearer "+ack1.SessionToken)
	conn2, _, err := websocket.DefaultDialer.Dial(wsURL2, tokenHdr)
	if err != nil {
		t.Fatalf("token reconnect to pod2 while env down failed: %v", err)
	}
	defer conn2.Close()

	if verifier.verifyCalls.Load() != 1 {
		t.Fatalf("token reconnect must NOT call upstream verify, got %d", verifier.verifyCalls.Load())
	}
	if got := sendWSRegisterRaw(t, conn2, "fp-host-a"); got.Code != tunnelv1.CodeDependencyUnavailable {
		t.Fatalf("registration unexpectedly accepted: %v", got.Code)
	}
	if rec, _, ok, _ := store.GetRoute(context.Background(), "ag-1"); !ok || rec.SessionID != ack1.SessionId {
		t.Fatal("failed register replaced original route")
	}
	_ = conn2.Close()
	fetcher.down.Store(false)
	conn2, _, err = websocket.DefaultDialer.Dial(wsURL2, tokenHdr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	sendWSRegister(t, conn2, "fp-host-a")

	// 关闭旧 conn1，等待超过 150ms 宽限期后冲刷 Pod-1 事件，确认绝未产生假离线事件
	_ = conn1.Close()
	time.Sleep(220 * time.Millisecond)
	pod1.srv.Publisher().FlushOnce(context.Background())
	pod2.srv.Publisher().FlushOnce(context.Background())
	for _, ev := range sink.All() {
		if ev.Kind == events.EventAgentOffline && ev.AgentID == "ag-1" {
			t.Fatalf("false AGENT_OFFLINE emitted after cross-pod migration: %+v", ev)
		}
	}

	// 进程重启后不使用历史凭据缓存放行。
	if c, resp, err := websocket.DefaultDialer.Dial(wsURL2, hdr); err == nil {
		_ = c.Close()
		t.Fatal("cold start accepted during verify outage")
	} else if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("verify failure: %v", err)
	}

	// 6. 模拟 Redis 不可用：验证 online:batch 返回 unknown + degraded=true
	store.SetDown(true)
	onlineBody, _ := json.Marshal(tunnelv1.InternalOnlineBatchReq{AgentIDs: []string{"ag-1", "ag-other"}})
	onlineReq, _ := http.NewRequest(
		http.MethodPost, pod1.ts.URL+"/internal/v1/agents/online:batch", bytes.NewReader(onlineBody),
	)
	onlineReq.Header.Set(tunnelv1.HeaderServiceToken, "diag-test")
	onlineHTTPResp, err := http.DefaultClient.Do(onlineReq)
	if err != nil {
		t.Fatalf("online:batch failed: %v", err)
	}
	defer onlineHTTPResp.Body.Close()
	var onlineParsed tunnelv1.InternalOnlineBatchResp
	_ = json.NewDecoder(onlineHTTPResp.Body).Decode(&onlineParsed)
	if !onlineParsed.Degraded || onlineParsed.States["ag-other"].State != tunnelv1.OnlineStateUnknown {
		t.Fatalf("expected degraded=true and unknown state on Redis outage, got %+v", onlineParsed)
	}
	store.SetDown(false)
}

// 同一副本内重复安装保护仍保留。
func TestFingerprintConflict(t *testing.T) {
	store := route.NewMemoryStore()
	verifier := &mockVerifier{validSecret: map[string]string{"ag-lp": "sec-lp"}}
	fetcher := &mockConfigFetcher{}
	sink := &memSink{}
	pod1, _ := newTestCluster(t, store, verifier, fetcher, sink)
	wsURL1 := "ws" + strings.TrimPrefix(pod1.ts.URL, "http") + "/agent-v2/ws"
	hdr := http.Header{}
	hdr.Set(tunnelv1.HeaderProjectID, "p1")
	hdr.Set(tunnelv1.HeaderAgentID, "ag-lp")
	hdr.Set(tunnelv1.HeaderAgentSecret, "sec-lp")
	fingerprints := []string{"fp-A", "fp-B", "fp-A", "fp-B", "fp-A"}
	var gotConflict bool
	for _, fp := range fingerprints {
		c, _, dialErr := websocket.DefaultDialer.Dial(wsURL1, hdr)
		if dialErr != nil {
			t.Fatalf("ws dial failed: %v", dialErr)
		}
		respEnv := sendWSRegisterRaw(t, c, fp)
		_ = c.Close()
		if respEnv.Code == tunnelv1.CodeFingerprintConflict {
			gotConflict = true
			break
		}
	}
	if !gotConflict {
		t.Fatalf("expected CodeFingerprintConflict (1012) after >3 alternating host fingerprints")
	}
}

func sendWSRegister(t *testing.T, c *websocket.Conn, fp string) *tunnelv1.RegisterAck {
	t.Helper()
	respEnv := sendWSRegisterRaw(t, c, fp)
	if respEnv.Code != tunnelv1.CodeOK {
		t.Fatalf("register failed: code=%d msg=%s", respEnv.Code, respEnv.ErrorMsg)
	}
	ack := &tunnelv1.RegisterAck{}
	if err := proto.Unmarshal(respEnv.Payload, ack); err != nil {
		t.Fatalf("unmarshal RegisterAck failed: %v", err)
	}
	return ack
}

func sendWSRegisterRaw(t *testing.T, c *websocket.Conn, fp string) *tunnelv1.Envelope {
	t.Helper()
	regBytes, _ := proto.Marshal(&tunnelv1.RegisterRequest{
		AgentVersion:    "v2.0.0",
		WorkerVersion:   "v2.0.0",
		Os:              "linux",
		Arch:            "amd64",
		Hostname:        "host-1",
		HostFingerprint: fp,
		Transport:       tunnelv1.TransportModeWS,
	})
	raw, _ := tunnelv1.MarshalEnvelope(&tunnelv1.Envelope{
		RequestId: "reg-1",
		Type:      tunnelv1.FrameType_REQ,
		Method:    tunnelv1.MethodSysRegister,
		Payload:   regBytes,
	})
	if err := c.WriteMessage(websocket.BinaryMessage, raw); err != nil {
		t.Fatalf("write register failed: %v", err)
	}
	_, respBytes, err := c.ReadMessage()
	if err != nil {
		t.Fatalf("read register ack failed: %v", err)
	}
	respEnv, err := tunnelv1.UnmarshalEnvelope(respBytes)
	if err != nil {
		t.Fatalf("unmarshal register ack envelope failed: %v", err)
	}
	return respEnv
}

func serveMockAgent(c *websocket.Conn, cancelSeen chan<- struct{}) {
	for {
		_, msg, err := c.ReadMessage()
		if err != nil {
			return
		}
		env, err := tunnelv1.UnmarshalEnvelope(msg)
		if err != nil {
			continue
		}
		if env.Type == tunnelv1.FrameType_CANCEL {
			select {
			case cancelSeen <- struct{}{}:
			default:
			}
			continue
		}
		if env.Type != tunnelv1.FrameType_REQ {
			continue
		}
		switch env.Method {
		case tunnelv1.MethodCIBuildStart:
			resp, _ := tunnelv1.NewProtoResp(env, tunnelv1.CodeOK, "", &tunnelv1.BuildStartAck{
				Decision:      tunnelv1.BuildStartAck_ACCEPTED,
				RunningNormal: 1,
			})
			out, _ := tunnelv1.MarshalEnvelope(resp)
			_ = c.WriteMessage(websocket.BinaryMessage, out)
		case tunnelv1.MethodDiagAgentLogs:
			chunk, _ := tunnelv1.MarshalEnvelope(&tunnelv1.Envelope{
				RequestId: env.RequestId,
				Type:      tunnelv1.FrameType_STREAM_DATA,
				Seq:       1,
				Payload:   []byte("ERROR mock agent log line 1"),
			})
			_ = c.WriteMessage(websocket.BinaryMessage, chunk)
		}
	}
}

func postInvoke(
	t *testing.T, baseURL, projectID, agentID string, req tunnelv1.InternalInvokeReq,
) tunnelv1.InternalInvokeResp {
	t.Helper()
	raw, _ := json.Marshal(req)
	httpReq, _ := http.NewRequest(
		http.MethodPost,
		baseURL+"/internal/v1/agents/"+projectID+"/"+agentID+"/invoke",
		bytes.NewReader(raw),
	)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(tunnelv1.HeaderServiceToken, req.Caller+"-test")
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatalf("post invoke failed: %v", err)
	}
	defer resp.Body.Close()
	var parsed tunnelv1.InternalInvokeResp
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		t.Fatalf("decode invoke resp failed: %v", err)
	}
	return parsed
}

func TestReadinessRequiresConfiguredDependenciesAndLease(t *testing.T) {
	store := route.NewMemoryStore()
	pod, _ := newTestCluster(t, store, &mockVerifier{}, &mockConfigFetcher{}, &memSink{})
	check := func(path string, want int) {
		resp, err := http.Get(pod.ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s: %d, want %d", path, resp.StatusCode, want)
		}
	}
	check("/healthz", 200)
	check("/readyz", 503)
	pod.cfg.EnvironmentBaseURL = "http://environment"
	pod.cfg.RedisAddr = "redis:6379"
	pod.cfg.AMQPURL = "amqp://broker"
	check("/readyz", 200)
	store.SetDown(true)
	check("/readyz", 503)
}

// Consul 应摘除存活但已经无法接单的副本。
func TestConsulRegistersReadinessCheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reg struct{ Check struct{ HTTP string } }
		if err := json.NewDecoder(r.Body).Decode(&reg); err != nil || reg.Check.HTTP != "http://127.0.0.1:8080/readyz" {
			t.Errorf("unexpected Consul check %q: %v", reg.Check.HTTP, err)
		}
	}))
	defer srv.Close()
	d := drain.NewDrainer(nil, srv.URL, "replica")
	if err := d.RegisterConsul(context.Background(), "gateway", "test", "127.0.0.1", 8080); err != nil {
		t.Fatal(err)
	}
}

func TestQueueProbeAndBatchMethodGate(t *testing.T) {
	store := route.NewMemoryStore()
	p1, p2 := newTestCluster(t, store, &mockVerifier{validSecret: map[string]string{"ag-1": "sec-123"}}, &mockConfigFetcher{}, &memSink{})
	probe := func(node *gatewayNode, token string, want int) session.QueueStatus {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/internal/v1/admin/queue", nil)
		req.Header.Set(tunnelv1.HeaderServiceToken, token)
		w := httptest.NewRecorder()
		node.srv.Handler().ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("probe %d %s", w.Code, w.Body)
		}
		var status session.QueueStatus
		if want != http.StatusForbidden {
			if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
				t.Fatal(err)
			}
		}
		return status
	}
	post := httptest.NewRequest(http.MethodPost, "/internal/v1/admin/queue", nil)
	post.Header.Set(tunnelv1.HeaderServiceToken, "admin-test")
	rec := httptest.NewRecorder()
	p1.srv.Handler().ServeHTTP(rec, post)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("unexpected POST status %d", rec.Code)
	}
	probe(p1, "dispatch-test", 403)
	probe(p1, "admin-test", 503)
	m := p1.srv.Sessions()
	m.ApplySnapshot(&session.QueueSnapshot{Version: 10, Targets: map[string]uint8{}})
	m.RecordClaimPublishError()
	if q := probe(p1, "admin-test", 200); !q.Fresh || q.Version != 10 || q.ClaimPublishErrors != 1 {
		t.Fatal(q)
	}
	probe(p2, "admin-test", 503)

	hdr := http.Header{}
	hdr.Set(tunnelv1.HeaderProjectID, "p1")
	hdr.Set(tunnelv1.HeaderAgentID, "ag-1")
	hdr.Set(tunnelv1.HeaderAgentSecret, "sec-123")
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(p1.ts.URL, "http")+"/agent-v2/ws", hdr)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	sendWSRegister(t, ws, "fp")
	// WAIT 确认表明注册和路由写入已经完成。
	wait, _ := tunnelv1.NewJSONReq("wait", "", tunnelv1.MethodCIBuildWait, tunnelv1.BuildWait{}, 0)
	raw, _ := tunnelv1.MarshalEnvelope(wait)
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	if err = ws.WriteMessage(websocket.BinaryMessage, raw); err != nil {
		t.Fatal(err)
	}
	if _, _, err = ws.ReadMessage(); err != nil {
		t.Fatal(err)
	}
	for _, node := range []*gatewayNode{p1, p2} {
		for _, tc := range []struct{ caller, method, want string }{
			{"dispatch", tunnelv1.MethodCIBuildStart, "forbidden"},
			{"environment", tunnelv1.MethodSysConfigUpdate, "delivered"},
		} {
			body, _ := json.Marshal(tunnelv1.InternalPushBatchReq{Caller: tc.caller, Items: []tunnelv1.InternalPushItem{
				{ProjectID: "p1", AgentID: "ag-1", Method: tc.method, Params: json.RawMessage(`{}`)},
			}})
			req := httptest.NewRequest(http.MethodPost, "/internal/v1/agents/push:batch", bytes.NewReader(body))
			req.Header.Set(tunnelv1.HeaderServiceToken, tc.caller+"-test")
			w := httptest.NewRecorder()
			node.srv.Handler().ServeHTTP(w, req)
			var out tunnelv1.InternalPushBatchResp
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || len(out.Results) != 1 || out.Results[0].Status != tc.want {
				t.Fatalf("%s: %s", tc.method, w.Body)
			}
		}
		_, frame, err := ws.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		env, err := tunnelv1.UnmarshalEnvelope(frame)
		if err != nil || env.Method != tunnelv1.MethodSysConfigUpdate {
			t.Fatalf("unexpected event %v %v", env, err)
		}
	}
}
