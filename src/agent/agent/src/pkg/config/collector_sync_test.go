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

package config

import (
	"encoding/json"
	"testing"
)

func TestCollectorManifestHeartbeatCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name, payload, want string
		changed             bool
	}{
		{"old server", `{}`, "https://local.test/manifest.json", false},
		{"gateway not configured", `{"collectorManifestUrl":null}`, "https://local.test/manifest.json", false},
		{
			"gateway value",
			`{"collectorManifestUrl":"https://remote.test/manifest.json"}`,
			"https://remote.test/manifest.json", true,
		},
		{"stored without validation", `{"collectorManifestUrl":"remote.test/manifest"}`, "remote.test/manifest", true},
		{"empty value", `{"collectorManifestUrl":""}`, "", true},
		{
			"unchanged",
			`{"collectorManifestUrl":"https://local.test/manifest.json"}`,
			"https://local.test/manifest.json", false,
		},
		{
			"line breaks removed",
			`{"collectorManifestUrl":"https://repo.test/x\ndevops.agent.collectorOn=false"}`,
			"https://repo.test/xdevops.agent.collectorOn=false", true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reply struct {
				URL *string `json:"collectorManifestUrl"`
			}
			if err := json.Unmarshal([]byte(tc.payload), &reply); err != nil {
				t.Fatal(err)
			}
			cfg := AgentConfig{CollectorManifestURL: "https://local.test/manifest.json", CollectorOn: false,
				CollectorConfigFile: "local.conf", CollectorCgroupParent: "/local/cgroup"}
			changed := cfg.SyncCollectorManifestURL(reply.URL)
			if changed != tc.changed || cfg.CollectorManifestURL != tc.want {
				t.Fatalf("changed=%v url=%q", changed, cfg.CollectorManifestURL)
			}
			if cfg.CollectorOn || cfg.CollectorConfigFile != "local.conf" || cfg.CollectorCgroupParent != "/local/cgroup" {
				t.Fatal("heartbeat changed local collection settings")
			}
		})
	}
}
