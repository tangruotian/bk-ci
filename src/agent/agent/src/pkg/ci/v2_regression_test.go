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

package ci_test

import (
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/ci"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/envs"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/job"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
	"os"
	"sync"
	"testing"
)

// 在独立临时目录模拟设置并发上限的同时派发检查槽位，用 -race 检查。
func TestV2RegressionConfigRace(t *testing.T) {
	t.Chdir(t.TempDir())
	oldCfg, oldEnv := config.GAgentConfig, envs.GApiEnvVars
	defer func() { config.GAgentConfig = oldCfg; envs.GApiEnvVars = oldEnv }()
	envs.Init()
	config.GAgentConfig = &config.AgentConfig{
		ProjectId:         "p",
		AgentId:           "a",
		SecretKey:         "fixture",
		Gateway:           "127.0.0.1",
		ParallelTaskCount: 2,
	}
	a := ci.NewAdapter(nil, nil)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			job.CheckParallelTaskCount()
		}
	}()
	count := 4
	a.ApplyServerConfig(tunnelv1.ConfigUpdatePayload{ParallelTaskCount: &count})
	wg.Wait()
}

func TestRetryConfigAfterWriteError(t *testing.T) {
	t.Chdir(t.TempDir())
	oldCfg, oldEnv := config.GAgentConfig, envs.GApiEnvVars
	defer func() { config.GAgentConfig = oldCfg; envs.GApiEnvVars = oldEnv }()
	envs.Init()
	config.GAgentConfig = &config.AgentConfig{ProjectId: "project", AgentId: "agent", SecretKey: "fixture", Gateway: "127.0.0.1", ParallelTaskCount: 1}
	if err := os.Mkdir(".agent.properties", 0700); err != nil {
		t.Fatal(err)
	}
	adapter := ci.NewAdapter(nil, nil)
	n := 3
	cfg := tunnelv1.ConfigUpdatePayload{ParallelTaskCount: &n, ConfigHash: "applied"}
	adapter.ApplyServerConfig(cfg)
	if adapter.AppliedConfigHash() != "" {
		t.Fatal("confirmed before persisting")
	}
	if err := os.Remove(".agent.properties"); err != nil {
		t.Fatal(err)
	}
	adapter.ApplyServerConfig(cfg)
	if _, err := os.Stat(".agent.properties"); err != nil || adapter.AppliedConfigHash() != "applied" {
		t.Fatal("unchanged retry did not persist", err)
	}
}
