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

package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/api"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/constant"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/envs"
)

func TestHeartbeatPersistsOnlyCollectorManifestURL(t *testing.T) {
	oldConfig, oldEnvs := config.GAgentConfig, envs.GApiEnvVars
	t.Cleanup(func() { config.GAgentConfig = oldConfig; envs.GApiEnvVars = oldEnvs })
	t.Chdir(t.TempDir())
	envs.Init()
	t.Setenv(constant.DevopsAgentEnableMCP, "false")
	config.GAgentConfig = &config.AgentConfig{
		ProjectId: "fixture", AgentId: "fixture-agent", SecretKey: "fixture-key", Gateway: "https://gateway.test",
		CollectorOn: false, CollectorManifestURL: "https://local.test/manifest.json",
		CollectorConfigFile: "my/local.conf", CollectorCgroupParent: "/delegated/local",
	}
	if err := config.GAgentConfig.SaveConfig(); err != nil {
		t.Fatal(err)
	}
	apply := func(payload string) {
		t.Helper()
		var response api.AgentHeartbeatResponse
		if err := json.Unmarshal([]byte(payload), &response); err != nil {
			t.Fatal(err)
		}
		agentHeartbeat(&response, nil)
	}
	apply(`{"collectorManifestUrl":"https://repo.test/inner/manifest.json"}`)
	data, err := os.ReadFile(".agent.properties")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"devops.agent.collector.manifest.url=https://repo.test/inner/manifest.json",
		"devops.agent.collectorOn=false", "devops.agent.collector.config=my/local.conf",
		"devops.agent.collector.cgroup.parent=/delegated/local",
	} {
		if !strings.Contains(string(data), line) {
			t.Errorf("missing %s", line)
		}
	}
	before, _ := os.Stat(".agent.properties")
	apply(`{"collectorManifestUrl":"https://repo.test/inner/manifest.json"}`)
	after, _ := os.Stat(".agent.properties")
	if !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("unchanged heartbeat rewrote properties")
	}
	apply(`{}`)
	if config.GAgentConfig.CollectorManifestURL != "https://repo.test/inner/manifest.json" {
		t.Fatal("legacy heartbeat cleared URL")
	}
	apply(`{"collectorManifestUrl":""}`)
	data, err = os.ReadFile(filepath.Join(".", ".agent.properties"))
	if err != nil || !strings.Contains(string(data), "devops.agent.collector.manifest.url=\n") {
		t.Fatalf("explicit clear not persisted: %v", err)
	}
}
