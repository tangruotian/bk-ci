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

package ci

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/api"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/envs"
	exitcode "github.com/TencentBlueKing/bk-ci/agent/src/pkg/exiterror"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/i18n"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/job"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/kernel"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

func dispatchBuild(t *testing.T, a *Adapter, id string, docker bool) *tunnelv1.BuildStartAck {
	t.Helper()
	payload := map[string]any{"buildId": id, "vmSeqId": "1", "executeCount": 1}
	if docker {
		payload["dockerBuildInfo"] = map[string]any{}
	}
	return sendBuild(t, a, payload)
}

// sendBuild 通过实际接单入口发送完整载荷，校验协议层返回的接单结果。
func sendBuild(t *testing.T, a *Adapter, payload map[string]any) *tunnelv1.BuildStartAck {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	result, err := a.handleBuildStart(context.Background(), kernel.Request{Params: data}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ack := new(tunnelv1.BuildStartAck)
	if err = proto.Unmarshal(result.Data, ack); err != nil {
		t.Fatal(err)
	}
	return ack
}

// 凭据错误发生在启动容器之前。完工接口返回 503 后，同一执行键应能在去重窗口内重新接单。
func TestRetryBeforeContainerStartAfterLostFinish(t *testing.T) {
	t.Chdir(t.TempDir())
	oldCfg, oldEnv := config.GAgentConfig, envs.GApiEnvVars
	defer func() { config.GAgentConfig, envs.GApiEnvVars = oldCfg, oldEnv }()
	envs.Init()
	i18n.InitAgentI18n()
	if err := os.WriteFile(config.GetDockerInitFilePath(), []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	a := NewAdapter(nil, nil)
	payload := map[string]any{
		"buildId": "retry", "vmSeqId": "1", "executeCount": 1,
		"dockerBuildInfo": map[string]any{"credential": map[string]string{"errMsg": "fixture"}},
	}
	var reports atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var info api.ThirdPartyBuildWithStatus
		if err := json.NewDecoder(r.Body).Decode(&info); err != nil ||
			info.Error == nil || info.Error.ErrorCode != api.DockerCredGetErrorEnum.Code {
			t.Error("expected a credential failure before docker start", err, info.Error)
		}
		reports.Add(1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	config.GAgentConfig = &config.AgentConfig{Gateway: srv.URL, TimeoutSec: 2, EnableDockerBuild: true}
	for attempt := int32(1); attempt <= 2; attempt++ {
		ack := sendBuild(t, a, payload)
		deadline := time.Now().Add(5 * time.Second)
		for job.CheckRunningJob() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if job.CheckRunningJob() || ack.Decision != tunnelv1.BuildStartAck_ACCEPTED || ack.Reason != "" ||
			ack.RunningDocker != 1 || reports.Load() != attempt {
			t.Fatalf("attempt %d: ack=%v reports=%d", attempt, ack, reports.Load())
		}
	}
}

func TestExitPendingDefersOnlyNewBuilds(t *testing.T) {
	adapter := NewAdapter(nil, nil)
	job.GBuildManager.AddPreInstance(&api.ThirdPartyBuildInfo{BuildId: "prior", VmSeqId: "1"})
	defer job.GBuildManager.DeletePreInstance("prior:1:1")
	exitcode.AddExitError(exitcode.ExitLeftDevice, "test")
	defer exitcode.GetAndResetExitError()
	for _, docker := range []bool{false, true} {
		for i := 0; i < 2; i++ {
			ack := dispatchBuild(t, adapter, "new", docker)
			if ack.Decision != tunnelv1.BuildStartAck_RETRY_LATER || ack.Reason != "agent_exiting" ||
				ack.RunningNormal != 1 || ack.RunningDocker != 0 {
				t.Fatal(ack)
			}
		}
		if job.HasBuild("new:1:1") || adapter.idem["new:1:1"].running {
			t.Fatal("retry left a reservation")
		}
	}
	if ack := dispatchBuild(t, adapter, "prior", false); ack.Decision != tunnelv1.BuildStartAck_ACCEPTED ||
		ack.Reason != "idempotent_already_accepted" {
		t.Fatal(ack)
	}
	if exitcode.PeekExitError() == nil {
		t.Fatal("dispatch consumed exit error")
	}
}

// 断线复用现有适配器，进程重启没有上个进程的任务记录。
func TestInProcessIdempotency(t *testing.T) {
	now := time.Now()
	a := NewAdapter(nil, nil)
	a.nowFn = func() time.Time { return now }
	for _, key := range []string{"b:1:1", "b:1:2", "pipeline-x"} {
		if a.checkOrMarkIdempotent(key) {
			t.Fatal("unexpected duplicate", key)
		}
		now = now.Add(3 * time.Hour)
		if !a.checkOrMarkIdempotent(key) {
			t.Fatal("running task expired", key)
		}
		a.markIdempotentFinished(key)
		now = now.Add(14 * time.Minute)
		if !a.checkOrMarkIdempotent(key) || NewAdapter(nil, nil).checkOrMarkIdempotent(key) {
			t.Fatal("wrong duplicate scope", key)
		}
		now = now.Add(2 * time.Minute)
		if a.checkOrMarkIdempotent(key) {
			t.Fatal("finished record retained", key)
		}
	}
}

// RPC 已返回但命令未结束时仍占名额，重复请求不能重复执行或多占槽位。
func TestPipelineExecutionLimit(t *testing.T) {
	a := NewAdapter(nil, nil)
	for _, id := range []string{"a", "b"} {
		if dup, err := a.reservePipeline(id); dup || err != nil {
			t.Fatal(id, dup, err)
		}
	}
	if dup, err := a.reservePipeline("a"); !dup || err != nil {
		t.Fatal(dup, err)
	}
	if _, err := a.reservePipeline("c"); err == nil {
		t.Fatal("突破并发限制")
	}
	a.finishPipeline("a")
	if dup, err := a.reservePipeline("c"); dup || err != nil {
		t.Fatal(dup, err)
	}
}

// 本地未启用 Docker 时直接拒绝调试，避免进入镜像拉取和启动路径。
func TestDockerDebugRespectsLocalSwitch(t *testing.T) {
	old := config.GAgentConfig
	t.Cleanup(func() { config.GAgentConfig = old })
	config.GAgentConfig = &config.AgentConfig{}
	_, err := (&Adapter{}).handleDockerDebugStart(t.Context(), kernel.Request{}, nil)
	if coded, ok := err.(*kernel.CodedError); !ok || coded.Code != tunnelv1.CodeForbidden {
		t.Fatalf("expected local debug rejection, got %v", err)
	}
}
