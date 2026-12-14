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
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/thejerf/suture/v4"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/api"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/ci"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/common/logs"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/components"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/cron"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/diag"
	exitcode "github.com/TencentBlueKing/bk-ci/agent/src/pkg/exiterror"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/i18n"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/imagedebug"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/job"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/kernel"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/mcp"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/transport"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/util/systemutil"
	"github.com/TencentBlueKing/bk-ci/agent/src/third_components"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

// ProbeUpgrade 初始化与正式启动一致的能力，仅验证 WS 鉴权，不发注册帧。
func ProbeUpgrade(workDir string) error {
	registry := kernel.NewRegistry(runtime.GOOS)
	dispatcher := kernel.NewDispatcher(registry, "")
	defer dispatcher.Close()
	adapter := ci.NewAdapter(registry, nil)
	adapter.RegisterAll()
	diag.RegisterAll(registry, workDir, diag.NewFlightRecorder(workDir))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return transport.NewClient(transport.Options{WorkDir: workDir}, registry, dispatcher, adapter).Probe(ctx)
}

// Run 为 V2 Agent 主入口（彻底移除 5s HTTP doAsk 轮询与启动循环阻塞）。
// 每次进程启动使用本地基础配置，连上网关后获取当前配置。仅重连保留进程内任务。
func Run(isDebug bool) {
	config.Init(isDebug)
	if err := third_components.Init(); err != nil {
		logs.WithError(err).Error("init third_components error")
		systemutil.ExitProcess(1)
	}
	i18n.InitAgentI18n()
	imagedebug.Init()

	workDir := systemutil.GetWorkDir()
	collector := components.Start(workDir)
	systemutil.RegisterExitHook(collector.Stop)
	defer collector.Stop()

	go cron.CleanJob()
	go cron.CleanDebugContainer()

	registry := kernel.NewRegistry(runtime.GOOS)
	dispatcher := kernel.NewDispatcher(registry, workDir)
	defer func() { _ = dispatcher.Close() }()

	ciAdapter := ci.NewAdapter(registry, collector)
	ciAdapter.RegisterAll()

	recorder := diag.NewFlightRecorder(workDir)
	diag.RegisterAll(registry, workDir, recorder)

	mcp.BindKernel(registry, dispatcher)
	mcp.SyncState()

	trClient := transport.NewClient(transport.Options{
		WorkDir: workDir,
	}, registry, dispatcher, ciAdapter)

	wireInfraHooks(trClient, recorder)
	ciAdapter.OnUpgradeFinished = trClient.TriggerMetricsReport

	sup := suture.New("bk-ci-agent-v2", suture.Spec{
		EventHook: func(ev suture.Event) {
			logs.Infof("[supervisor] %s", ev.String())
		},
	})
	sup.Add(recorder)
	sup.Add(trClient)
	sup.Add(&ipRefreshService{interval: 30 * time.Second})

	if err := sup.Serve(context.Background()); err != nil {
		logs.WithError(err).Warn("agent v2 supervisor exited")
	}
}

// wireInfraHooks 将当前 Agent 的构建和退出故障交给同一个快照服务。
func wireInfraHooks(trClient *transport.Client, recorder *diag.FlightRecorder) {
	job.SetBuildCountHook(func() {
		trClient.TriggerMetricsReport()
	})

	job.SetInfraFailureHook(func(isDocker bool, info *api.ThirdPartyBuildWithStatus) {
		if info == nil {
			return
		}
		kind := diag.EventWorkerStartFailed
		if isDocker {
			kind = diag.EventDockerStartFailed
		}
		errCode := ""
		errMsg := info.Message
		if info.Error != nil {
			errCode = strconv.Itoa(int(info.Error.ErrorCode))
			if info.Error.ErrorMessage != "" {
				errMsg = info.Error.ErrorMessage
			}
		}
		recorder.Record(diag.InfraEvent{
			Kind:      kind,
			BuildID:   info.BuildId,
			VmSeqID:   info.VmSeqId,
			ErrorCode: errCode,
			Message:   errMsg,
		})
		body, _ := json.Marshal(map[string]any{
			"buildId":   info.BuildId,
			"vmSeqId":   info.VmSeqId,
			"isDocker":  isDocker,
			"errorCode": errCode,
			"message":   diag.StateReportMessage(errMsg),
		})
		_ = trClient.SendEvent(tunnelv1.MethodSysStateReport, tunnelv1.StateReportPayload{
			OccurredUnixMs: time.Now().UnixMilli(),
			IdempotencyKey: fmt.Sprintf("bfail-%s-%s-%d", info.BuildId, info.VmSeqId, time.Now().Unix()),
			EventType:      "build_start_failed",
			AgentVersion:   config.AgentVersion,
			Body:           body,
		})
	})

	var exitOnce sync.Once
	exitcode.SetExitErrorHook(func(enum exitcode.ExitErrorEnum, msg string) {
		recorder.Record(diag.InfraEvent{
			Kind:      diag.EventExitError,
			ErrorCode: string(enum),
			Message:   msg,
		})
		body, _ := json.Marshal(map[string]any{
			"errorEnum": enum,
			"message":   diag.StateReportMessage(msg),
		})
		_ = trClient.SendEvent(tunnelv1.MethodSysStateReport, tunnelv1.StateReportPayload{
			OccurredUnixMs: time.Now().UnixMilli(),
			IdempotencyKey: fmt.Sprintf("exit-%s-%d", enum, time.Now().Unix()),
			EventType:      "exit_error",
			AgentVersion:   config.AgentVersion,
			Body:           body,
		})
		// 仅响应原有本地故障和显式配置的 HTTP 超时阈值。隧道断线只进行重连。
		exitOnce.Do(func() {
			go func() {
				for {
					time.Sleep(time.Second)
					job.BuildTotalManager.Lock.Lock()
					if !job.CheckRunningJob() && !job.BuildTotalManager.Upgrading.Load() {
						exitcode.Exit(exitcode.PeekExitError())
					}
					job.BuildTotalManager.Lock.Unlock()
				}
			}()
		})
	})
}

type ipRefreshService struct {
	interval time.Duration
}

func (s *ipRefreshService) Serve(ctx context.Context) error {
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			config.LoadAgentIp()
		}
	}
}
