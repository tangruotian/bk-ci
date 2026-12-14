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

package transport

import (
	"encoding/json"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/api"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/ci"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/envs"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/job"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/kernel"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

// 注册缺少有效并发配置时不能用默认值放行。应用后只在周期帧回传摘要。
func TestRegistrationAndMetrics(t *testing.T) {
	oldEnv := envs.GApiEnvVars
	defer func() { envs.GApiEnvVars = oldEnv }()
	envs.Init()
	old := config.GAgentConfig
	config.GAgentConfig = &config.AgentConfig{ParallelTaskCount: 2, DockerParallelTaskCount: 1}
	defer func() { config.GAgentConfig = old }()
	adapter := ci.NewAdapter(nil, nil)
	c := NewClient(Options{WorkDir: t.TempDir()}, kernel.NewRegistry(runtime.GOOS), nil, adapter)
	ack := func(cfg string) error {
		data, err := proto.Marshal(&tunnelv1.RegisterAck{InitialConfigJson: []byte(cfg)})
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.applyRegisterAck(&tunnelv1.Envelope{Payload: data})
		return err
	}
	for _, invalid := range []string{"", "null", "{}", "{", `{"parallelTaskCount":1}`} {
		if ack(invalid) == nil {
			t.Fatalf("accepted incomplete configuration %q", invalid)
		}
	}
	if err := ack(`{"parallelTaskCount":2,"dockerParallelTaskCount":1,"configHash":"latest"}`); err != nil {
		t.Fatal(err)
	}
	info := &api.ThirdPartyBuildInfo{ProjectId: "p", BuildId: "b", VmSeqId: "1"}
	job.GBuildManager.AddPreInstance(info)
	defer job.GBuildManager.DeletePreInstance(job.BuildKey(info))
	defer job.GBuildManager.DeleteBuild(456)
	for _, started := range []bool{false, true} {
		if started {
			job.GBuildManager.AddBuild(456, info)
		}
		var reg tunnelv1.RegisterRequest
		if err := proto.Unmarshal(c.buildRegisterEnvelope().Payload, &reg); err != nil {
			t.Fatal(err)
		}
		var tasks struct {
			Parallel       int                      `json:"parallelTaskCount"`
			DockerParallel int                      `json:"dockerParallelTaskCount"`
			Normal         []api.ThirdPartyTaskInfo `json:"normalTasks"`
		}
		if err := json.Unmarshal(reg.RunningBuildsJson, &tasks); err != nil || tasks.Parallel != 2 || tasks.DockerParallel != 1 || len(tasks.Normal) != 1 || tasks.Normal[0].BuildId != "b" || reg.Transport != "ws" {
			t.Fatalf("registration snapshot: %s", reg.RunningBuildsJson)
		}
		var metrics tunnelv1.MetricsReportPayload
		c.setActiveSender(func(env *tunnelv1.Envelope) error { return json.Unmarshal(env.Payload, &metrics) })
		c.reportMetricsOnce()
		if metrics.AppliedConfigHash != "latest" || len(metrics.NormalTasks) == 0 || job.GBuildManager.OccupiedCount() != 1 {
			t.Fatalf("metrics: %+v", metrics)
		}
	}
	job.GBuildManager.DeleteBuild(456)
	if job.GBuildManager.OccupiedCount() != 0 {
		t.Fatal("leaked occupied slot")
	}
}

func TestTokenKeepsProjectRoutingWithoutSecret(t *testing.T) {
	old := config.GAgentConfig
	defer func() { config.GAgentConfig = old }()
	config.GAgentConfig = &config.AgentConfig{ProjectId: "project", SecretKey: "test-secret"}
	c := &Client{}
	c.setToken("test-token", 0)
	headers := c.buildAuthHeaders(false)
	if headers.Get(tunnelv1.HeaderProjectID) != "project" || headers.Get(tunnelv1.HeaderAgentSecret) != "" || headers.Get(tunnelv1.HeaderAuthorization) != "Bearer test-token" {
		t.Fatal("token routing headers incorrect")
	}
}

// 任务明细超过帧预算时，注册和周期上报仍保留两类完整计数。
func TestLargeTaskSnapshot(t *testing.T) {
	for _, path := range []string{strings.Repeat("w", 4096), strings.Repeat("目录\\\"", 4096)} {
		normal := make([]api.ThirdPartyTaskInfo, 256)
		for i := range normal {
			normal[i] = api.ThirdPartyTaskInfo{BuildId: "b", Workspace: path}
		}
		docker := make([]api.ThirdPartyDockerTaskInfo, 10000)
		report := taskSnapshot(normal, docker)
		var tasks []api.ThirdPartyTaskInfo
		if json.Unmarshal(report.normal, &tasks) != nil || len(tasks) != 256 || tasks[0].Workspace != "" ||
			normal[0].Workspace != path || !report.truncated || report.normalCount != 256 || report.dockerCount != len(docker) ||
			len(report.normal)+len(report.docker) > tunnelv1.MaxEnvelopeBytes/2 {
			t.Fatal("任务明细超限或计数错误")
		}
	}
}

// 覆盖注册和 metrics 的真实帧编码，不能让大工作目录阻塞重连及保活。
func TestLargeSnapshotFitsBothEnvelopes(t *testing.T) {
	old := config.GAgentConfig
	config.GAgentConfig = &config.AgentConfig{}
	defer func() { config.GAgentConfig = old }()
	c := NewClient(Options{WorkDir: t.TempDir()}, kernel.NewRegistry(runtime.GOOS), nil, ci.NewAdapter(nil, nil))
	path := strings.Repeat("x", 4096)
	for i := 0; i < 256; i++ {
		info := &api.ThirdPartyBuildInfo{ProjectId: "p", BuildId: "build-" + strconv.Itoa(i), VmSeqId: "1", Workspace: path}
		job.GBuildManager.AddPreInstance(info)
		defer job.GBuildManager.DeletePreInstance(job.BuildKey(info))
	}
	env := c.buildRegisterEnvelope()
	if _, err := tunnelv1.MarshalEnvelope(env); err != nil {
		t.Fatal(err)
	}
	var reg tunnelv1.RegisterRequest
	var snapshot tunnelv1.MetricsReportPayload
	if proto.Unmarshal(env.Payload, &reg) != nil || json.Unmarshal(reg.RunningBuildsJson, &snapshot) != nil ||
		snapshot.NormalTaskCount != 256 || !snapshot.TasksTruncated {
		t.Fatal("注册快照缺少全量计数")
	}
	var metrics tunnelv1.MetricsReportPayload
	c.setActiveSender(func(env *tunnelv1.Envelope) error {
		if _, err := tunnelv1.MarshalEnvelope(env); err != nil {
			t.Fatal(err)
		}
		return json.Unmarshal(env.Payload, &metrics)
	})
	c.reportMetricsOnce()
	if metrics.NormalTaskCount != 256 || !metrics.TasksTruncated {
		t.Fatal("周期帧缺少全量计数")
	}
}

// 首次 503 快速重试，连续失败时限制请求频率，较长的 Retry-After 仍是下限。
func TestRetryAfterBackoff(t *testing.T) {
	c := &Client{}
	for _, tc := range []struct{ attempt, delay, low, high int }{
		{0, 3, 3, 5}, {3, 3, 8, 16}, {80, 3, 15, 30}, {80, 60, 60, 75},
	} {
		err := retryAfterError{delay: time.Duration(tc.delay) * time.Second}
		got := c.computeBackoffDelay(tc.attempt, err)
		if got < time.Duration(tc.low)*time.Second || got >= time.Duration(tc.high)*time.Second {
			t.Errorf("attempt %d, Retry-After %d: %v", tc.attempt, tc.delay, got)
		}
	}
}

func TestBuildWait(t *testing.T) {
	old := config.GAgentConfig
	config.GAgentConfig = &config.AgentConfig{ParallelTaskCount: 1, DockerParallelTaskCount: 0}
	defer func() { config.GAgentConfig = old }()
	var sent []*tunnelv1.Envelope
	w := &buildWait{retry: time.NewTimer(time.Hour), send: func(e *tunnelv1.Envelope) error {
		sent = append(sent, e)
		return nil
	}}
	defer w.retry.Stop()
	w.refresh()
	w.refresh()
	if len(sent) != 1 || sent[0].Method != tunnelv1.MethodCIBuildWait {
		t.Fatal("unexpected idle wait")
	}
	w.sendLocked()
	if sent[1].RequestId != sent[0].RequestId {
		t.Fatal("retry changed id")
	}
	info := &api.ThirdPartyBuildInfo{ProjectId: "p", BuildId: "wait", VmSeqId: "1"}
	job.GBuildManager.AddPreInstance(info)
	defer job.GBuildManager.DeletePreInstance(job.BuildKey(info))
	w.refresh()
	w.ack(sent[0].RequestId)
	if w.pending == nil || w.last.Normal || !w.last.Docker {
		t.Fatal("pre-reservation or stale ack")
	}
	w.ack(w.pending.RequestId)
	w.sendLocked()
	if w.pending != nil || len(sent) != 3 {
		t.Fatal("acked wait retried")
	}
	job.GBuildManager.DeletePreInstance(job.BuildKey(info))
	w.refresh()
	if len(sent) != 4 || !w.last.Normal {
		t.Fatal("release did not renew wait")
	}
}
