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
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/ci"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/constant"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/envs"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

// 新地址立即用于采集器，写盘失败时保留待重试标记，不能提前确认摘要。
func TestServerConfigRetriesCollectorManifestAfterSaveFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		next string
	}{
		{name: "replace", next: "https://repo.test/inner/manifest.json"},
		{name: "clear", next: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldConfig, oldEnvs := config.GAgentConfig, envs.GApiEnvVars
			t.Cleanup(func() { config.GAgentConfig = oldConfig; envs.GApiEnvVars = oldEnvs })
			t.Chdir(t.TempDir())
			envs.Init()
			t.Setenv(constant.DevopsAgentEnableMCP, "false")
			const previous = "https://local.test/manifest.json"
			config.GAgentConfig = &config.AgentConfig{
				ProjectId: "fixture", AgentId: "fixture-agent", SecretKey: "fixture-key", Gateway: "https://gateway.test",
				CollectorManifestURL: previous,
				CollectorConfigFile:  "my/local.conf", CollectorCgroupParent: "/delegated/local",
			}
			if err := config.GAgentConfig.SaveConfig(); err != nil {
				t.Fatal(err)
			}
			const properties = ".agent.properties"
			const saved = ".agent.properties.saved"
			before, err := os.ReadFile(properties)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(properties, saved); err != nil {
				t.Fatal(err)
			}
			// A nonempty directory makes atomic replacement fail on every platform,
			// including Windows and privileged test accounts where chmod is unreliable.
			if err := os.Mkdir(properties, 0700); err != nil {
				t.Fatal(err)
			}
			blocker := filepath.Join(properties, "write-blocker")
			if err := os.WriteFile(blocker, []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			adapter := ci.NewAdapter(nil, nil)
			response := tunnelv1.ConfigUpdatePayload{CollectorManifestURL: &tc.next, ConfigHash: "revision"}
			for attempt := 0; attempt < 2; attempt++ {
				adapter.ApplyServerConfig(response)
				if config.GAgentConfig.CollectorManifestURL != tc.next || adapter.AppliedConfigHash() != "" {
					t.Fatal("failed write reverted the runtime URL or confirmed the pending revision")
				}
			}
			unchanged, err := os.ReadFile(saved)
			if err != nil || !bytes.Equal(unchanged, before) {
				t.Fatalf("failed write changed the saved original: %v", err)
			}
			if err := os.Remove(blocker); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(properties); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(saved, properties); err != nil {
				t.Fatal(err)
			}

			adapter.ApplyServerConfig(response)
			if config.GAgentConfig.CollectorManifestURL != tc.next || adapter.AppliedConfigHash() != "revision" {
				t.Fatal("same config was not applied after storage recovered")
			}
			data, err := os.ReadFile(properties)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range []string{
				"devops.agent.collector.manifest.url=" + tc.next + "\n",
				"devops.agent.collector.config=my/local.conf\n",
				"devops.agent.collector.cgroup.parent=/delegated/local\n",
			} {
				if !strings.Contains(string(data), line) {
					t.Errorf("missing persisted setting %q", line)
				}
			}
		})
	}
}
