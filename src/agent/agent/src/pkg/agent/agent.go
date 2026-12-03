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
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/localstate"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/mcp"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/transport"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/util/systemutil"
	"github.com/TencentBlueKing/bk-ci/agent/src/third_components"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

// ProbeUpgrade 初始化与正式启动一致的能力，不打开在线进程的状态库，也不发注册帧。
func ProbeUpgrade(workDir string) error {
	registry := kernel.NewRegistry(runtime.GOOS)
	dispatcher := kernel.NewDispatcher(registry, "")
	defer dispatcher.Close()
	adapter := ci.NewAdapter(registry, nil, nil)
	adapter.RegisterAll()
	diag.RegisterAll(registry, workDir, diag.NewFlightRecorder(workDir, kernel.GlobalNotifier))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return transport.NewClient(transport.Options{WorkDir: workDir}, registry, dispatcher, nil, adapter).Probe(ctx)
}

// Run 为 V2 Agent 主入口（彻底移除 5s HTTP doAsk 轮询与启动循环阻塞）。
// 启动顺序遵循静态稳定性原则（RFC §7.1）：
// 1. 初始化本地配置、JDK/Worker 组件与国际化，并立即从 bbolt 恢复最后一次正确配置（LKG），不等待后台在线；
// 2. 构建微内核 Registry 与 Dispatcher，注册全部 ci.* 直接派发适配器与 6 个 diag.* 只读诊断工具；
// 3. 绑定基础设施失败事件钩子（exiterror / 构建启动失败），驱动 FlightRecorder 快照与本地发件箱；
// 4. 由 suture 监管树持续运行 WSS/长轮询双传输客户端与 FlightRecorder。
func Run(isDebug bool) {
	config.Init(isDebug)
	if err := third_components.Init(); err != nil {
		logs.WithError(err).Error("init third_components error")
		systemutil.ExitProcess(1)
	}
	i18n.InitAgentI18n()
	imagedebug.Init()

	workDir := systemutil.GetWorkDir()
	stateStore, err := localstate.Open(workDir)
	if err != nil {
		logs.WithError(err).Warn("open localstate bbolt failed, continuing without disk outbox")
	} else {
		defer func() { _ = stateStore.Close() }()
	}

	collector := components.Start(workDir)
	systemutil.RegisterExitHook(collector.Stop)
	defer collector.Stop()

	go cron.CleanJob()
	go cron.CleanDebugContainer()

	registry := kernel.NewRegistry(runtime.GOOS)
	dispatcher := kernel.NewDispatcher(registry, workDir)
	defer func() { _ = dispatcher.Close() }()

	ciAdapter := ci.NewAdapter(registry, stateStore, collector)
	ciAdapter.RegisterAll()

	recorder := diag.NewFlightRecorder(workDir, kernel.GlobalNotifier)
	diag.RegisterAll(registry, workDir, recorder)

	mcp.BindKernel(registry, dispatcher)
	// 恢复配置可能立即启动 MCP，必须先完整注册工具并绑定内核。
	if stateStore != nil {
		if lkg, ok, err := stateStore.LoadLKG(); err == nil && ok {
			ciAdapter.ApplyServerConfig(lkg, false)
			logs.Info("restored last-known-good (LKG) config from localstate")
		}
	}
	mcp.SyncState()

	trClient := transport.NewClient(transport.Options{
		WorkDir: workDir,
	}, registry, dispatcher, stateStore, ciAdapter)

	wireInfraHooks(stateStore, trClient)
	ciAdapter.RecoverBuilds()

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

func wireInfraHooks(stateStore *localstate.Store, trClient *transport.Client) {
	if stateStore != nil {
		job.SetWorkerStartedHook(stateStore.BindWorker)
	}
	// 只持久化完工必需字段，避免把镜像凭据和工作目录落入发件箱。
	job.SetFinishRetryHook(func(info *api.ThirdPartyBuildWithStatus) {
		if stateStore == nil {
			return
		}
		safe := *info
		safe.DockerBuildInfo = nil
		safe.Workspace = ""
		body, err := json.Marshal(safe)
		if err == nil {
			err = stateStore.EnqueueOutbox(tunnelv1.StateReportPayload{
				IdempotencyKey: "finish-" + job.BuildKey(&info.ThirdPartyBuildInfo),
				EventType:      localstate.OutboxFinishRetry, Body: body,
			})
		}
		if err != nil {
			logs.Errorf("persist finish retry: %v", err)
		}
	})
	job.SetBuildCountHook(func() {
		trClient.TriggerMetricsReport()
	})

	job.SetInfraFailureHook(func(isDocker bool, info *api.ThirdPartyBuildWithStatus) {
		if info == nil {
			return
		}
		kind := kernel.EventWorkerStartFailed
		if isDocker {
			kind = kernel.EventDockerStartFailed
		}
		errCode := ""
		errMsg := info.Message
		if info.Error != nil {
			errCode = strconv.Itoa(int(info.Error.ErrorCode))
			if info.Error.ErrorMessage != "" {
				errMsg = info.Error.ErrorMessage
			}
		}
		kernel.GlobalNotifier.Publish(kernel.InfraEvent{
			Kind:      kind,
			BuildID:   info.BuildId,
			VmSeqID:   info.VmSeqId,
			ErrorCode: errCode,
			Message:   errMsg,
		})
		if stateStore != nil {
			body, _ := json.Marshal(map[string]any{
				"buildId":   info.BuildId,
				"vmSeqId":   info.VmSeqId,
				"isDocker":  isDocker,
				"errorCode": errCode,
				"message":   diag.RedactText(errMsg),
			})
			_ = stateStore.EnqueueOutbox(tunnelv1.StateReportPayload{
				IdempotencyKey: fmt.Sprintf("bfail-%s-%s-%d", info.BuildId, info.VmSeqId, time.Now().Unix()),
				EventType:      localstate.OutboxBuildStartFailed,
				AgentVersion:   config.AgentVersion,
				Body:           body,
			})
		}
	})

	var exitOnce sync.Once
	exitcode.SetExitErrorHook(func(enum exitcode.ExitErrorEnum, msg string) {
		kernel.GlobalNotifier.Publish(kernel.InfraEvent{
			Kind:      kernel.EventExitError,
			ErrorCode: string(enum),
			Message:   msg,
		})
		if stateStore != nil {
			body, _ := json.Marshal(map[string]any{
				"errorEnum": enum,
				"message":   diag.RedactText(msg),
			})
			_ = stateStore.EnqueueOutbox(tunnelv1.StateReportPayload{
				IdempotencyKey: fmt.Sprintf("exit-%s-%d", enum, time.Now().Unix()),
				EventType:      localstate.OutboxExitError,
				AgentVersion:   config.AgentVersion,
				Body:           body,
			})
		}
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
