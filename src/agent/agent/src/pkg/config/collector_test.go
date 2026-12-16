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
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/util/systemutil"
)

func TestCollectorPropertiesRoundTrip(t *testing.T) {
	oldCfg, oldGateway := GAgentConfig, systemutil.GetDevopsGateway()
	t.Cleanup(func() { GAgentConfig = oldCfg; systemutil.SetDevopsGateway(oldGateway) })
	dir := t.TempDir()
	t.Chdir(dir)
	content := `devops.project.id=fixture
 devops.agent.id=fixture-agent
 devops.agent.secret.key=fixture-secret
 landun.gateway=http://127.0.0.1
 landun.env=test
 devops.parallel.task.count=1
 devops.agent.collectorOn=false
 devops.agent.collector.manifest.url=https://repo.example.test/inner/manifest.json
 devops.agent.collector.config=conf/custom-collector.conf
 devops.agent.collector.cgroup.parent=/sys/fs/cgroup/bkci-delegated
 `
	// 模拟旧版生成的宽权限主配置和备份，升级保存时应同时收紧。
	for _, name := range []string{".agent.properties", ".agent.properties.bak"} {
		if err := os.WriteFile(name, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(name, 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := LoadAgentConfig(); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		for _, name := range []string{".agent.properties", ".agent.properties.bak"} {
			if info, err := os.Stat(name); err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("expected private %s, stat=%v err=%v", name, info, err)
			}
		}
	}
	if GAgentConfig.CollectorManifestURL != "https://repo.example.test/inner/manifest.json" ||
		GAgentConfig.CollectorConfigFile != "conf/custom-collector.conf" ||
		GAgentConfig.CollectorCgroupParent != "/sys/fs/cgroup/bkci-delegated" {
		t.Fatal("collector properties lost during load")
	}
	saved, err := os.ReadFile(filepath.Join(dir, ".agent.properties"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "devops.agent.collectorOn=") {
		t.Fatal("obsolete collector switch persisted after upgrade")
	}
	for _, expected := range []string{
		KeyCollectorManifestURL + "=https://repo.example.test/inner/manifest.json",
		KeyCollectorConfigFile + "=conf/custom-collector.conf", KeyCollectorCgroupParent + "=/sys/fs/cgroup/bkci-delegated",
	} {
		if !strings.Contains(string(saved), expected) {
			t.Errorf("property not persisted: %s", expected)
		}
	}
}

// IP 刷新可与多个上报者并发，循环写入不触发外部订阅的回环地址，供 -race 检查。
func TestConcurrentAgentIP(t *testing.T) {
	env := &AgentEnv{}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Go(func() {
			for j := 0; j < 1000; j++ {
				if i == 0 {
					env.SetAgentIp("127.0.0.1")
				} else {
					_ = env.GetAgentIp()
				}
			}
		})
	}
	wg.Wait()
	if env.GetAgentIp() != "127.0.0.1" {
		t.Fatal("IP not updated")
	}
}
