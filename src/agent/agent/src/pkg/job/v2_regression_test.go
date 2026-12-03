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

package job

import (
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"testing"
	"time"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/api"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/envs"
	exitcode "github.com/TencentBlueKing/bk-ci/agent/src/pkg/exiterror"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/i18n"
)

// 模拟完工时上游返回纯文本错误，普通与 Docker 两条路径均不应 panic。
func TestV2RegressionFinishOffline(t *testing.T) {
	t.Chdir(t.TempDir())
	oldEnv := envs.GApiEnvVars
	defer func() { envs.GApiEnvVars = oldEnv }()
	envs.Init()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream unavailable", 503)
	}))
	defer s.Close()
	original := config.GAgentConfig
	defer func() { config.GAgentConfig = original }()
	config.GAgentConfig = &config.AgentConfig{Gateway: s.URL, TimeoutSec: 2}
	for name, f := range map[string]func(*api.ThirdPartyBuildWithStatus){
		"normal": workerBuildFinish,
		"docker": dockerBuildFinish,
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if err := recover(); err != nil {
					t.Errorf("panic=%v\n%s", err, debug.Stack())
				}
			}()
			f(&api.ThirdPartyBuildWithStatus{})
		})
	}
}

// 同一构建不同 VM 各占一槽，释放第一个不应移除第二个。
func TestV2RegressionSlotKey(t *testing.T) {
	m := new(buildDockerManager)
	for _, vm := range []string{"1", "2"} {
		m.AddBuild(
			BuildKey(&api.ThirdPartyBuildInfo{BuildId: "B", VmSeqId: vm}),
			&api.ThirdPartyDockerTaskInfo{VmSeqId: vm, BuildId: "B"},
		)
	}
	if n := m.GetInstanceCount(); n != 2 {
		t.Errorf("2 distinct VM jobs, %d slots", n)
	}
	m.RemoveBuild(BuildKey(&api.ThirdPartyBuildInfo{BuildId: "B", VmSeqId: "1"}))
	if n := m.GetInstanceCount(); n != 1 {
		t.Errorf("1 remaining job, %d slots", n)
	}
}

func TestV2ExitWaitsForCompletionAfterSlotRelease(t *testing.T) {
	t.Chdir(t.TempDir())
	oldCfg, oldEnv := config.GAgentConfig, envs.GApiEnvVars
	defer func() { config.GAgentConfig = oldCfg; envs.GApiEnvVars = oldEnv; exitcode.GetAndResetExitError() }()
	envs.Init()
	i18n.InitAgentI18n()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":0,"data":true}`))
	}))
	defer srv.Close()
	config.GAgentConfig = &config.AgentConfig{Gateway: srv.URL, TimeoutSec: 2, ParallelTaskCount: 1}
	// 临时目录中没有 worker-agent.jar，走真实的启动失败、退出与完工回调。
	done := make(chan bool, 1)
	decision, _, _ := ReserveAndStartBuildV2(&api.ThirdPartyBuildInfo{
		BuildId: "no-worker",
		VmSeqId: "1",
	}, func() error { return nil }, func() {
		normal, docker := RunningCounts()
		done <- normal == 0 && docker == 0 && CheckRunningJob() && exitcode.PeekExitError() != nil
	})
	if decision != V2ReserveAccepted {
		t.Fatal(decision)
	}
	select {
	case guarded := <-done:
		if !guarded {
			t.Fatal("pending exit could interrupt the completion callback")
		}
	case <-time.After(6 * time.Second):
		t.Fatal("completion callback timeout")
	}
	deadline := time.Now().Add(2 * time.Second)
	for CheckRunningJob() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if CheckRunningJob() {
		t.Fatal("exit blocked after completion")
	}
}
