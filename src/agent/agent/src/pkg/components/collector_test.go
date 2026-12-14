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

package components

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/component"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/envs"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/util/httputil"
)

func initHeartbeatEnv(t *testing.T) {
	t.Helper()
	previous := envs.GApiEnvVars
	envs.Init()
	t.Cleanup(func() { envs.GApiEnvVars = previous })
}

// 存量机器没有本地采集器时，先启动监管，随后使用注册下发的清单补装。
func TestStartWaitsForManifestWithoutCollectorSwitch(t *testing.T) {
	initHeartbeatEnv(t)
	previous := config.GAgentConfig
	defer func() { config.GAgentConfig = previous }()
	config.GAgentConfig = &config.AgentConfig{Gateway: "gateway"}
	requested := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
		requested <- struct{}{}
	}))
	defer srv.Close()
	c := Start(t.TempDir())
	if c == nil {
		t.Fatal("collector supervisor did not start")
	}
	defer c.Stop()
	c.Heartbeat("gateway", &srv.URL)
	select {
	case <-requested:
	case <-c.done:
		t.Fatal("collector stopped before requesting the manifest")
	case <-time.After(5 * time.Second):
		t.Fatal("missing collector did not request the registration manifest")
	}
}

func TestHeartbeatSwitchesGatewayWithoutReinstall(t *testing.T) {
	initHeartbeatEnv(t)
	c := &Collector{
		payload: map[string]any{"gateway": "old"}, changed: make(chan struct{}, 1),
		proxy:     httputil.ProxyEnvs(),
		manifests: make(chan string, 1),
	}
	old, _ := c.bootstrap()
	first, second := "manifest-1", "manifest-2"
	c.Heartbeat("new", &first)
	c.Heartbeat("latest", &second)
	if len(c.changed) != 1 || old.(map[string]any)["gateway"] != "old" {
		t.Fatal("gateway change did not queue a restart with an independent snapshot")
	}
	payload, _ := c.bootstrap()
	if got := payload.(map[string]any)["gateway"]; got != "latest" {
		t.Fatalf("restart used gateway %v", got)
	}
	c.Heartbeat("latest", nil)
	if len(c.changed) != 0 || <-c.manifests != second {
		t.Fatal("unchanged heartbeat restarted the collector or discarded the latest manifest")
	}
	empty := ""
	c.Heartbeat("latest", &empty)
	if len(c.changed) != 0 || <-c.manifests != "" {
		t.Fatal("clearing the manifest should only affect installation")
	}
}

func TestHeartbeatRestartsCollectorWithEffectiveProxy(t *testing.T) {
	initHeartbeatEnv(t)
	for _, key := range []string{config.KeyHTTPProxy, config.KeyHTTPSProxy, config.KeyNOProxy} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "from-host")
			c := &Collector{
				payload: map[string]any{"gateway": "gw"}, changed: make(chan struct{}, 1),
				proxy: httputil.ProxyEnvs(),
			}
			for _, next := range []string{"first", "second", ""} {
				vars := map[string]string{}
				want := "from-host"
				if next != "" {
					vars[key] = next
					want = next
				}
				envs.GApiEnvVars.SetEnvs(vars)
				c.Heartbeat("gw", nil)
				if len(c.changed) != 1 {
					t.Fatalf("changing %s to %q did not queue a restart", key, next)
				}
				_, env := c.bootstrap()
				if !slices.Contains(env, key+"="+want) {
					t.Fatalf("expected %s=%s in the new process environment", key, want)
				}
				c.Heartbeat("gw", nil)
				if len(c.changed) != 0 {
					t.Fatalf("unchanged %s queued another restart", key)
				}
			}
		})
	}
}

func TestStoreDownloadsManifestAndArtifactThroughAgentProxy(t *testing.T) {
	paths := make(chan string, 3)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "collector.invalid" {
			t.Errorf("unexpected proxy destination %s", r.URL)
		}
		paths <- r.URL.Path
		switch r.URL.Path {
		case "/manifest.json":
			_ = json.NewEncoder(w).Encode(component.Manifest{Version: "v1", Artifacts: map[string]component.Artifact{
				runtime.GOOS + "/" + runtime.GOARCH: {URL: "/artifact"},
			}})
		case "/artifact":
			_, _ = w.Write([]byte("collector"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer proxy.Close()
	initHeartbeatEnv(t)
	envs.GApiEnvVars.SetEnvs(map[string]string{config.KeyHTTPProxy: proxy.URL, config.KeyNOProxy: "localhost"})
	s := store(t.TempDir())
	defer s.Client.CloseIdleConnections()
	if _, err := s.Download(t.Context(), "http://collector.invalid/manifest.json"); err != nil {
		t.Fatal(err)
	}
	if len(paths) != 2 || <-paths != "/manifest.json" || <-paths != "/artifact" {
		t.Fatal("proxy did not receive both the manifest and the artifact request in order")
	}
}
