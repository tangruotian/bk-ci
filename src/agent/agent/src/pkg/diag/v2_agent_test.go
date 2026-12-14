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
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"unicode/utf8"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/diag"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/kernel"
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

	sample += "\n" + `{"token":"SAMPLE1","Authorization":"Bearer SAMPLE2","password":"two SAMPLE3"}` +
		"\nAuthorization: Basic\nSAMPLE4\npassword='abc\nSAMPLE5'"
	// 事件摘要在密钥中间达到上限时也必须先脱敏，且保留完整 UTF-8 字符。
	for _, raw := range []string{strings.Repeat("a", 1015) + "my-ultra-secret-9988", strings.Repeat("错", 500)} {
		if msg := diag.StateReportMessage(raw); strings.Contains(msg, "my-ultra") || len(msg) > 1024 || !utf8.ValidString(msg) {
			t.Fatal("invalid or unredacted state report message")
		}
	}
	out := diag.RedactText(sample)
	raw, _ := json.Marshal(map[string]any{"output": sample, "access_token": "SAMPLE6"})
	safe := diag.RedactBytes(raw)
	if !json.Valid(safe) || strings.Contains(string(safe), "SAMPLE") || strings.Contains(out, "SAMPLE") {
		t.Fatalf("结构化或多行脱敏失败: %s, %s", out, safe)
	}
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

	recorder := diag.NewFlightRecorder(workDir)
	// 连续触发 5 次快照，验证每分钟只落盘 3 份且文件权限为 0600
	for i := 0; i < 5; i++ {
		_, _ = recorder.Capture(diag.InfraEvent{
			Kind:      diag.EventDockerStartFailed,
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

// 同一份日志经本机 MCP 调度入口和远程流式读取，均需在拆行之前完整脱敏。
func TestCredentialsOnDiagnosticPaths(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "logs"), 0700); err != nil {
		t.Fatal(err)
	}
	sample := `ERROR {"token":"SAMPLE1","Authorization":"Bearer SAMPLE2"}
ERROR password="part one
SAMPLE3"
ERROR after`
	if err := os.WriteFile(filepath.Join(dir, "logs", "devopsAgent.log"), []byte(sample), 0600); err != nil {
		t.Fatal(err)
	}
	reg := kernel.NewRegistry(runtime.GOOS)
	d := kernel.NewDispatcher(reg, dir)
	defer d.Close()
	diag.RegisterAll(reg, dir, diag.NewFlightRecorder(dir))
	got, code, _ := d.DispatchLocal(t.Context(), tunnelv1.MethodDiagAgentLogs, []byte(`{"level":"all"}`))
	check := func(data string) {
		if strings.Contains(data, "SAMPLE") || !strings.Contains(data, "after") || !strings.Contains(data, "REDACTED") {
			t.Fatalf("日志内容丢失或包含明文凭据: %q", data)
		}
	}
	if code != 0 || !json.Valid(got.Data) {
		t.Fatal(code)
	}
	check(string(got.Data))
	var streamed strings.Builder
	d.DispatchEnvelope(t.Context(), &tunnelv1.Envelope{RequestId: "read", Type: tunnelv1.FrameType_REQ, Method: tunnelv1.MethodDiagAgentLogs,
		Payload: []byte(`{"level":"all","stream":true}`)}, func(env *tunnelv1.Envelope) error {
		if env.Type == tunnelv1.FrameType_STREAM_DATA {
			streamed.Write(env.Payload)
		}
		return nil
	})
	check(streamed.String())
}

// 监管器重启消费协程时，停机窗口的故障仍由同一实例消费，队列满时上报不能阻塞。
func TestFlightRecorderRestartAndOverflow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := diag.NewFlightRecorder(t.TempDir())
		for _, id := range []string{"before", "after"} {
			rec.Record(diag.InfraEvent{Kind: diag.EventWorkerStartFailed, BuildID: id})
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- rec.Serve(ctx) }()
			synctest.Wait()
			cancel()
			if err := <-done; err != context.Canceled {
				t.Fatalf("快照协程退出异常: %v", err)
			}
			if snaps, err := rec.List(id, 5); err != nil || len(snaps) != 1 {
				t.Fatalf("快照 %s 应只采集一次，实际 %d，错误 %v", id, len(snaps), err)
			}
		}
		// 此时没有消费者，若队列满时等待写入，synctest 会报告死锁。
		for i := 0; i < 64; i++ {
			rec.Record(diag.InfraEvent{Kind: diag.EventExitError})
		}
	})
}
