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
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/api"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/constant"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/envs"
	exitcode "github.com/TencentBlueKing/bk-ci/agent/src/pkg/exiterror"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/i18n"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/job"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/kernel"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/localstate"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

func dispatchBuild(t *testing.T, a *Adapter, id string, docker bool) *tunnelv1.BuildStartAck {
	t.Helper()
	payload := map[string]any{"buildId": id, "vmSeqId": "1", "executeCount": 1}
	if docker {
		payload["dockerBuildInfo"] = map[string]any{}
	}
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

func TestExitPendingDefersOnlyNewBuilds(t *testing.T) {
	state, err := localstate.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	adapter := NewAdapter(nil, state, nil)
	job.GBuildManager.AddPreInstance("prior:1:1")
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
		if ok, err := state.Accepted("new:1:1"); ok || err != nil || job.HasBuild("new:1:1") {
			t.Fatal("retry left a reservation", err)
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

func TestRestartVerifiesPreviousWorker(t *testing.T) {
	dir := t.TempDir()
	st, err := localstate.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"orphan", "survived", "gone", "container", "unknown"} {
		if err := st.RememberRunning(id + ":1:1"); err != nil {
			t.Fatal(err)
		}
	}
	if err = st.BindWorker(
		"survived:1:1",
		&api.ThirdPartyBuildInfo{BuildId: "survived", VmSeqId: "1"}, os.Getpid(), "",
	); err != nil {
		t.Fatal(err)
	}
	child := exec.Command(os.Args[0], "-test.run=^$")
	if err = child.Start(); err != nil {
		t.Fatal(err)
	}
	bindErr := st.BindWorker("gone:1:1", &api.ThirdPartyBuildInfo{BuildId: "gone", VmSeqId: "1"}, child.Process.Pid, "")
	if err = child.Wait(); err != nil {
		t.Fatal(err)
	}
	if bindErr != nil {
		t.Fatal(bindErr)
	}
	if err = st.BindWorker(
		"unknown:1:1",
		&api.ThirdPartyBuildInfo{BuildId: "unknown", VmSeqId: "1"}, 0, "container-id",
	); err != nil {
		t.Fatal(err)
	}
	if err = st.RememberAccepted("finished:1:1", 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	fresh, err := localstate.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	adapter := NewAdapter(nil, fresh, nil)
	old := config.GAgentConfig
	defer func() { config.GAgentConfig = old }()
	config.GAgentConfig = &config.AgentConfig{ParallelTaskCount: 1, DockerParallelTaskCount: 1}
	// 占满槽位：失效的旧记录必须真正走到槽位检查，不能应答已受理。
	job.GBuildManager.AddPreInstance("busy:1:1")
	defer job.GBuildManager.DeletePreInstance("busy:1:1")
	job.GBuildDockerManager.AddBuild("container:1:1", &api.ThirdPartyDockerTaskInfo{})
	defer job.GBuildDockerManager.RemoveBuild("container:1:1")
	for _, id := range []string{"orphan", "gone"} {
		if ack := dispatchBuild(t, adapter, id, false); ack.Decision != tunnelv1.BuildStartAck_BUSY {
			t.Fatal(id, ack)
		}
	}
	for _, id := range []string{"finished", "container"} {
		if ack := dispatchBuild(t, adapter, id, id == "container"); ack.Reason != "idempotent_already_accepted" {
			t.Fatal(id, ack)
		}
	}
	_, worker, err := fresh.BuildAcceptance("survived:1:1")
	if err != nil || worker == nil {
		t.Fatal(err)
	}
	if alive, err := workerAlive(context.Background(), *worker); err != nil || !alive {
		t.Fatal("live process not detected", err)
	}
	worker.CreatedAt++
	if alive, err := workerAlive(context.Background(), *worker); err != nil || alive {
		t.Fatal("reused PID matched", err)
	}
	t.Setenv(constant.DevopsAgentContainerRuntime, dir+"/missing-runtime")
	if ack := dispatchBuild(t, adapter, "unknown", true); ack.Decision != tunnelv1.BuildStartAck_RETRY_LATER ||
		ack.Reason != "worker_state_unknown" {
		t.Fatal(ack)
	}
}

func TestRestartReattachesAndFinishesOnce(t *testing.T) {
	// 子进程在父进程关闭 stdin 前保持存活，避免用固定睡眠猜测进程状态。
	if os.Getenv("BKCI_TEST_HELD_WORKER") == "1" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	dir := t.TempDir()
	t.Chdir(dir)
	child := exec.Command(os.Args[0], "-test.run=^TestRestartReattachesAndFinishesOnce$")
	child.Env = append(os.Environ(), "BKCI_TEST_HELD_WORKER=1")
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if child.ProcessState == nil {
			_ = stdin.Close()
			_ = child.Wait()
		}
	}()
	old, err := localstate.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	info := &api.ThirdPartyBuildInfo{ProjectId: "p", BuildId: "reattach", VmSeqId: "1"}
	key := job.BuildKey(info)
	if err = old.RememberRunning(key); err != nil {
		t.Fatal(err)
	}
	if err = old.BindWorker(key, info, child.Process.Pid, ""); err != nil {
		t.Fatal(err)
	}
	if err = old.Close(); err != nil {
		t.Fatal(err)
	}
	fresh, err := localstate.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()

	// 遗留错误文件表示 Worker 失败，接管者应向 Dispatch 上报一次失败。
	if err = os.MkdirAll("build_tmp", 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile("build_tmp/reattach_1_build_msg.log", []byte("worker failed"), 0600); err != nil {
		t.Fatal(err)
	}
	reports := make(chan api.ThirdPartyBuildWithStatus, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var info api.ThirdPartyBuildWithStatus
		if err := json.NewDecoder(r.Body).Decode(&info); err != nil {
			t.Error(err)
		}
		reports <- info
		_, _ = io.WriteString(w, `{"status":0,"data":true}`)
	}))
	defer srv.Close()
	oldCfg, oldEnv := config.GAgentConfig, envs.GApiEnvVars
	defer func() { config.GAgentConfig = oldCfg; envs.GApiEnvVars = oldEnv }()
	envs.Init()
	i18n.InitAgentI18n()
	config.GAgentConfig = &config.AgentConfig{Gateway: srv.URL, TimeoutSec: 2, ParallelTaskCount: 1}
	adapter := NewAdapter(nil, fresh, nil)
	adapter.RecoverBuilds()
	adapter.RecoverBuilds()
	if !job.HasBuild(key) {
		t.Fatal("live Worker not reattached")
	}
	if ack := dispatchBuild(t, adapter, info.BuildId, false); ack.Reason != "idempotent_already_accepted" ||
		ack.RunningNormal != 1 {
		t.Fatal(ack)
	}
	if err = stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err = child.Wait(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for job.CheckRunningJob() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if job.CheckRunningJob() || len(reports) != 1 {
		t.Fatal("expected one finish and no running builds", len(reports))
	}
	if got := <-reports; got.BuildId != "reattach" ||
		got.ProjectId != "p" || got.Success || got.Message != "worker failed" {
		t.Fatal(got)
	}
	if ok, err := fresh.Accepted(key); err != nil || !ok {
		t.Fatal("completion not persisted", err)
	}
}
