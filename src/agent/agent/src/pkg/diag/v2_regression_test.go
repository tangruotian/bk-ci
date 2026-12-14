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
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/diag"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/kernel"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// 用单行超长日志验证预算截断后仍能按 JSON 解码。
func TestV2RegressionLongLine(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(dir, "logs", "devopsAgent.log"),
		[]byte("ERROR "+strings.Repeat("a", 300<<10)), 0600,
	); err != nil {
		t.Fatal(err)
	}
	reg := kernel.NewRegistry(runtime.GOOS)
	diag.RegisterAll(reg, dir, nil)
	disp := kernel.NewDispatcher(reg, "")
	defer disp.Close()
	res, code, msg := disp.DispatchLocal(context.Background(), tunnelv1.MethodDiagAgentLogs, []byte(`{"level":"all"}`))
	if !json.Valid(res.Data) {
		t.Errorf("invalid JSON, code=%d size=%d message=%s", code, len(res.Data), msg)
	}
}

func TestScopedBuildLogs(t *testing.T) {
	dir := t.TempDir()
	logs := filepath.Join(dir, "logs")
	if err := os.MkdirAll(logs, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"b-123_1_agent.log", "b-1234_1_agent.log", "b-123_2_agent.log", "other-b-123.log"} {
		if err := os.WriteFile(filepath.Join(logs, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	reg := kernel.NewRegistry(runtime.GOOS)
	diag.RegisterAll(reg, dir, nil)
	disp := kernel.NewDispatcher(reg, "")
	defer disp.Close()
	res, code, msg := disp.DispatchLocal(context.Background(), tunnelv1.MethodDiagBuildLogs, []byte(`{"build_id":"b-123","vm_seq_id":"1"}`))
	var data struct {
		Files []string `json:"logFiles"`
	}
	if json.Unmarshal(res.Data, &data) != nil || len(data.Files) != 1 || filepath.Base(data.Files[0]) != "b-123_1_agent.log" {
		t.Fatalf("unexpected build match %d %s %s", code, msg, res.Data)
	}
}

func TestOversizedSnapshotIsReadable(t *testing.T) {
	rec := diag.NewFlightRecorder(t.TempDir())
	if _, err := rec.Capture(diag.InfraEvent{Kind: diag.EventExitError, Message: strings.Repeat("x", 200<<10)}); err != nil {
		t.Fatal(err)
	}
	if result, err := rec.List("", 1); err != nil || len(result) != 1 || result[0].Message == "" {
		t.Fatal("unreadable snapshot", err)
	}
}

// 旧版快照读取时按当前规则再脱敏，合法但超出写入预算的 JSON 也不能读入结果。
func TestHistoricalSnapshotBounds(t *testing.T) {
	dir := t.TempDir()
	folder := filepath.Join(dir, "diag_snapshots")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	for fileName, msg := range map[string]string{"a.json": "token=OLD_SAMPLE", "b.json": strings.Repeat("x", 110<<10)} {
		raw, _ := json.Marshal(diag.Snapshot{Message: msg, CapturedUnix: time.Now().UnixMilli()})
		if err := os.WriteFile(filepath.Join(folder, fileName), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	result, err := diag.NewFlightRecorder(dir).List("", 5)
	if err != nil || len(result) != 1 || strings.Contains(result[0].Message, "OLD_SAMPLE") {
		t.Fatal("快照未限长或未脱敏", err)
	}
}
