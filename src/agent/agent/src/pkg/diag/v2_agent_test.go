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

package diag_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/ci"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/diag"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/envs"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/kernel"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/localstate"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/transport"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

// TestRedactionCorpus 验证端侧脱敏器对当前机器 secretKey、Bearer 头、URL 密码、键值对密码及云厂商 AK 的屏蔽效果。
func TestRedactionCorpus(t *testing.T) {
	oldCfg := config.GAgentConfig
	t.Cleanup(func() { config.GAgentConfig = oldCfg })
	config.GAgentConfig = &config.AgentConfig{SecretKey: "my-ultra-secret-9988"}

	sample := strings.Join([]string{
		`agentKey=my-ultra-secret-9988`,
		`Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.secretpayload`,
		`git clone https://alice:s3cr3tPass!@git.example.com/repo.git`,
		`"password": "dockerRegistryPassword123"`,
		`devops.agent.secret.key = plainSecretInIni`,
		`cloudKey=AKID1234567890abcdefXYZ`,
	}, "\n")

	out := diag.RedactText(sample)
	for _, leaked := range []string{
		"my-ultra-secret-9988",
		"eyJhbGciOiJIUzI1NiJ9.secretpayload",
		"s3cr3tPass!",
		"dockerRegistryPassword123",
		"plainSecretInIni",
		"AKID1234567890abcdefXYZ",
	} {
		if strings.Contains(out, leaked) {
			t.Fatalf("redaction leaked sensitive token %q in output:\n%s", leaked, out)
		}
	}
}

// TestSymlinkEscapeAndFlightRecorderAndPagination 验证：
// 1. 软链接逃逸出工作目录时被 VerifyPathUnderRoot 拒绝（返回 1004）；
// 2. FlightRecorder 每分钟限频 3 次且快照文件权限严格为 0600；
// 3. diag.agent_logs 超出 32KB 输出预算时返回 CodeTruncated 与 nextCursor 供游标续读。
func TestSymlinkEscapeAndFlightRecorderAndPagination(t *testing.T) {
	workDir := t.TempDir()
	outsideDir := t.TempDir()
	outsideSecret := filepath.Join(outsideDir, "passwd")
	_ = os.WriteFile(outsideSecret, []byte("root:x:0:0"), 0600)

	if runtime.GOOS != "windows" {
		escapeLink := filepath.Join(workDir, "escape_link")
		if err := os.Symlink(outsideSecret, escapeLink); err == nil {
			if _, vErr := diag.VerifyPathUnderRoot(workDir, escapeLink); vErr == nil {
				t.Fatalf("expected symlink escaping workspace root to be rejected")
			}
		}
	}

	// 写入超过 32KB 的错误日志验证游标分页续读
	logsDir := filepath.Join(workDir, "logs")
	_ = os.MkdirAll(logsDir, 0755)
	var sb strings.Builder
	for i := 0; i < 450; i++ {
		sb.WriteString(fmt.Sprintf(
			"2026-12-12 01:00:00 ERROR [line-%03d] %s\n", i, strings.Repeat("x", 90),
		))
	}
	_ = os.WriteFile(filepath.Join(logsDir, "devopsAgent.log"), []byte(sb.String()), 0644)

	notifier := kernel.NewNotifier()
	recorder := diag.NewFlightRecorder(workDir, notifier)
	// 连续触发 5 次快照，验证每分钟只落盘 3 份且文件权限为 0600
	for i := 0; i < 5; i++ {
		_, _ = recorder.Capture(kernel.InfraEvent{
			Kind:      kernel.EventDockerStartFailed,
			BuildID:   "b-snap-1",
			ErrorCode: "DOCKER_NET_ERR",
			Message:   "bridge conflict secret=hidden123",
		})
	}
	snaps, err := recorder.List("b-snap-1", 10)
	if err != nil || len(snaps) != 3 {
		t.Fatalf("expected 3 rate-limited snapshots, got len=%d err=%v", len(snaps), err)
	}
	if strings.Contains(snaps[0].Message, "hidden123") {
		t.Fatalf("snapshot message not redacted: %s", snaps[0].Message)
	}
	if runtime.GOOS != "windows" {
		entries, _ := os.ReadDir(filepath.Join(workDir, "diag_snapshots"))
		info, _ := entries[0].Info()
		if info.Mode().Perm() != 0600 {
			t.Fatalf("expected snapshot permission 0600, got %o", info.Mode().Perm())
		}
	}

	reg := kernel.NewRegistry(runtime.GOOS)
	disp := kernel.NewDispatcher(reg, workDir)
	defer disp.Close()
	diag.RegisterAll(reg, workDir, recorder)

	res1, code1, _ := disp.DispatchLocal(
		context.Background(), tunnelv1.MethodDiagAgentLogs, []byte(`{"level":"error"}`),
	)
	if code1 != tunnelv1.CodeTruncated {
		t.Fatalf("expected CodeTruncated (1008) for >32KB log output, got code=%d", code1)
	}
	var page1 struct {
		Lines      []string `json:"lines"`
		NextCursor string   `json:"nextCursor"`
	}
	_ = json.Unmarshal(res1.Data, &page1)
	if page1.NextCursor == "" || len(page1.Lines) == 0 {
		t.Fatalf("expected non-empty lines and nextCursor on page1")
	}

	res2, code2, _ := disp.DispatchLocal(
		context.Background(),
		tunnelv1.MethodDiagAgentLogs,
		[]byte(fmt.Sprintf(`{"level":"error","cursor":%q}`, page1.NextCursor)),
	)
	if code2 != tunnelv1.CodeOK {
		t.Fatalf("expected final page CodeOK, got %d", code2)
	}
	var page2 struct {
		Lines      []string `json:"lines"`
		NextCursor string   `json:"nextCursor"`
	}
	_ = json.Unmarshal(res2.Data, &page2)
	if len(page1.Lines)+len(page2.Lines) != 450 || page2.NextCursor != "" {
		t.Fatalf("cursor pagination line total mismatch: %d + %d != 450", len(page1.Lines), len(page2.Lines))
	}
}

// TestLocalStateAndDualTransportFallback 验证：
// 1. localstate LKG 配置持久化与发件箱事件白名单补发；
// 2. 当代理对 /agent-v2/ws 返回 403 拦截 WebSocket 时，transport.Client 自动无缝降级至 HTTPS 长轮询完成注册并响应诊断调用。
func TestLocalStateAndDualTransportFallback(t *testing.T) {
	workDir := t.TempDir()
	oldCfg, oldEnvs := config.GAgentConfig, envs.GApiEnvVars
	t.Cleanup(func() {
		config.GAgentConfig = oldCfg
		envs.GApiEnvVars = oldEnvs
	})
	envs.Init()
	config.GAgentConfig = &config.AgentConfig{
		ProjectId:         "p-test",
		AgentId:           "ag-test",
		SecretKey:         "sec-test",
		ParallelTaskCount: 2,
	}

	store, err := localstate.Open(workDir)
	if err != nil {
		t.Fatalf("open localstate failed: %v", err)
	}
	defer store.Close()

	pCount := 8
	if err := store.SaveLKG(tunnelv1.ConfigUpdatePayload{ParallelTaskCount: &pCount}); err != nil {
		t.Fatalf("SaveLKG failed: %v", err)
	}
	loaded, ok, err := store.LoadLKG()
	if err != nil || !ok || *loaded.ParallelTaskCount != 8 {
		t.Fatalf("LoadLKG mismatch: ok=%v err=%v val=%+v", ok, err, loaded)
	}
	if err := store.EnqueueOutbox(tunnelv1.StateReportPayload{
		IdempotencyKey: "bad-type-1",
		EventType:      "non_whitelisted_event",
	}); err == nil {
		t.Fatalf("expected non-whitelisted outbox event type to be rejected")
	}
	if err := store.EnqueueOutbox(tunnelv1.StateReportPayload{
		IdempotencyKey: "exit-1",
		EventType:      localstate.OutboxExitError,
		Body:           json.RawMessage(`{"msg":"disk low"}`),
	}); err != nil {
		t.Fatalf("EnqueueOutbox failed: %v", err)
	}

	// 搭建模拟代理拦截 WS（返回 403）、仅放通 HTTP 长轮询的服务端
	var mu sync.Mutex
	var downQueue []tunnelv1.LongPollItem
	var nextSeq uint64
	outboxReceived := make(chan string, 1)
	diagRespReceived := make(chan string, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("/agent-v2/ws", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "ws upgrade blocked by corporate proxy", http.StatusForbidden)
	})
	mux.HandleFunc("/agent-v2/session", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(tunnelv1.LongPollSessionResp{
			SID:               "pod1.sid1",
			SessionToken:      "tok-lp-1",
			TokenExpireUnixMs: time.Now().Add(time.Hour).UnixMilli(),
		})
	})
	mux.HandleFunc("/agent-v2/send", func(w http.ResponseWriter, r *http.Request) {
		var batch tunnelv1.LongPollSendReq
		_ = json.NewDecoder(r.Body).Decode(&batch)
		var maxSeq uint64
		for _, it := range batch.Items {
			maxSeq = it.Seq
			env, _ := tunnelv1.UnmarshalEnvelope(it.Envelope)
			if env == nil {
				continue
			}
			switch env.Method {
			case tunnelv1.MethodSysRegister:
				ackBytes, _ := proto.Marshal(&tunnelv1.RegisterAck{
					SessionId:          "pod1.sid1",
					SessionToken:       "tok-lp-1",
					TokenExpireUnixMs:  time.Now().Add(time.Hour).UnixMilli(),
					MetricsIntervalSec: 60,
				})
				respEnv, _ := tunnelv1.MarshalEnvelope(&tunnelv1.Envelope{
					RequestId: env.RequestId,
					Type:      tunnelv1.FrameType_RESP,
					Method:    tunnelv1.MethodSysRegister,
					Payload:   ackBytes,
				})
				diagReqEnv, _ := tunnelv1.MarshalEnvelope(&tunnelv1.Envelope{
					RequestId:     "diag-req-1",
					Type:          tunnelv1.FrameType_REQ,
					Method:        tunnelv1.MethodDiagRunningBuilds,
					PayloadIsJson: true,
					Payload:       []byte(`{}`),
				})
				mu.Lock()
				nextSeq++
				downQueue = append(downQueue, tunnelv1.LongPollItem{Seq: nextSeq, Envelope: respEnv})
				nextSeq++
				downQueue = append(downQueue, tunnelv1.LongPollItem{Seq: nextSeq, Envelope: diagReqEnv})
				mu.Unlock()
			case tunnelv1.MethodSysStateReport:
				select {
				case outboxReceived <- string(env.Payload):
				default:
				}
			case tunnelv1.MethodDiagRunningBuilds:
				if env.Type == tunnelv1.FrameType_RESP {
					select {
					case diagRespReceived <- string(env.Payload):
					default:
					}
				}
			}
		}
		_ = json.NewEncoder(w).Encode(tunnelv1.LongPollSendResp{Ack: maxSeq})
	})
	mux.HandleFunc("/agent-v2/poll", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		items := make([]tunnelv1.LongPollItem, len(downQueue))
		copy(items, downQueue)
		downQueue = nil
		mu.Unlock()
		if len(items) == 0 {
			time.Sleep(50 * time.Millisecond)
		}
		_ = json.NewEncoder(w).Encode(tunnelv1.LongPollPollResp{Items: items})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	reg := kernel.NewRegistry(runtime.GOOS)
	disp := kernel.NewDispatcher(reg, workDir)
	defer disp.Close()
	ciAdapter := ci.NewAdapter(reg, store, nil)
	ciAdapter.RegisterAll()
	diag.RegisterAll(reg, workDir, diag.NewFlightRecorder(workDir, nil))

	client := transport.NewClient(transport.Options{
		WorkDir:         workDir,
		GatewayHTTPBase: srv.URL,
	}, reg, disp, store, ciAdapter)

	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = client.Serve(ctx)
	}()
	defer func() {
		cancel()
		<-serveDone
	}()

	select {
	case payload := <-outboxReceived:
		if !strings.Contains(payload, "exit-1") {
			t.Fatalf("unexpected outbox payload: %s", payload)
		}
	case <-time.After(4 * time.Second):
		t.Fatalf("timed out waiting for V2 client to fallback to longpoll and flush outbox")
	}

	select {
	case diagData := <-diagRespReceived:
		if !strings.Contains(diagData, "normalCount") {
			t.Fatalf("unexpected diag.running_builds response: %s", diagData)
		}
	case <-time.After(4 * time.Second):
		t.Fatalf("timed out waiting for diag.running_builds response over longpoll")
	}
}

var _ = websocket.BinaryMessage
