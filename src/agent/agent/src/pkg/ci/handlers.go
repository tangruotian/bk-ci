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

package ci

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/api"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/common/logs"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/components"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/constant"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/create"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/envs"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/imagedebug"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/job"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/kernel"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/mcp"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/pipeline"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/upgrade"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/util"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/util/systemutil"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

const buildIdempotencyTTL = 15 * time.Minute

// seqId 将用于临时文件名，只接受后台的短 ID。
var pipelineSeqID = regexp.MustCompile("^[a-zA-Z0-9_-]{1,128}$")

type buildIdemEntry struct {
	running    bool
	finishedAt time.Time
}

// Adapter 将现有构建、升级、镜像调试、Pipeline 与动态配置模块包装为注册到微内核的 V2 能力处理器。
// 按执行键在进程内去重。预占至完工上报期间不超时，可能已运行的任务结束后再保留 15 分钟。
type Adapter struct {
	registry          *kernel.Registry
	appliedConfigHash string
	OnUpgradeFinished func()
	collector         *components.Collector

	reserveMu       sync.Mutex
	pipelineRunning int // 由 reserveMu 保护，覆盖真实命令生命周期
	cfgMu           sync.Mutex
	savePending     bool
	idemMu          sync.Mutex
	idem            map[string]buildIdemEntry
	nowFn           func() time.Time
}

// NewAdapter 创建业务执行层适配器。
func NewAdapter(
	registry *kernel.Registry,
	collector *components.Collector,
) *Adapter {
	return &Adapter{
		registry:  registry,
		collector: collector,
		idem:      make(map[string]buildIdemEntry),
		nowFn:     time.Now,
	}
}

// RegisterAll 将系统控制指令与四大 CI 直接派发处理器注册进微内核 Registry。
func (a *Adapter) RegisterAll() {
	a.registry.Register(kernel.NewFuncHandler(kernel.CapabilityMeta{
		Name:       tunnelv1.MethodSysDescribe,
		Version:    "1.0.0",
		ReadOnly:   true,
		MaxTimeout: 5 * time.Second,
		MaxConc:    8,
	}, a.handleSysDescribe))

	a.registry.Register(kernel.NewFuncHandler(kernel.CapabilityMeta{
		Name:       tunnelv1.MethodSysConfigUpdate,
		Version:    "1.0.0",
		ReadOnly:   false,
		MaxTimeout: 10 * time.Second,
		MaxConc:    2,
	}, a.handleSysConfigUpdate))

	a.registry.Register(kernel.NewFuncHandler(kernel.CapabilityMeta{
		Name:       tunnelv1.MethodSysUninstall,
		Version:    "1.0.0",
		ReadOnly:   false,
		MaxTimeout: 15 * time.Second,
		MaxConc:    1,
	}, a.handleSysUninstall))

	a.registry.Register(kernel.NewFuncHandler(kernel.CapabilityMeta{
		Name:        tunnelv1.MethodCIBuildStart,
		Version:     "1.0.0",
		Description: "接收后台直接派发的普通或 Docker 构建任务并原子校验并发槽位",
		ReadOnly:    false,
		MaxTimeout:  10 * time.Second,
		MaxConc:     16,
	}, a.handleBuildStart))

	a.registry.Register(kernel.NewFuncHandler(kernel.CapabilityMeta{
		Name:        tunnelv1.MethodCIUpgradeStart,
		Version:     "1.0.0",
		Description: "接收后台控速推送的 Agent / Worker / JDK 升级指令",
		ReadOnly:    false,
		MaxTimeout:  15 * time.Second,
		MaxConc:     1,
	}, a.handleUpgradeStart))

	a.registry.Register(kernel.NewFuncHandler(kernel.CapabilityMeta{
		Name:        tunnelv1.MethodCIDockerDebugStart,
		Version:     "1.0.0",
		Description: "直接启动容器镜像登录调试并返回 WebSocket 终端地址",
		ReadOnly:    false,
		MaxTimeout:  28 * time.Second,
		MaxConc:     4,
	}, a.handleDockerDebugStart))

	if !pipeline.Available {
		return
	}
	a.registry.Register(kernel.NewFuncHandler(kernel.CapabilityMeta{
		Name:        tunnelv1.MethodCIPipelineExec,
		Version:     "1.0.0",
		Description: "直接执行节点命令或文件管理管道任务",
		ReadOnly:    false,
		MaxTimeout:  30 * time.Second,
		MaxConc:     pipelineLimit,
	}, a.handlePipelineExec))
}

func (a *Adapter) handleSysDescribe(
	_ context.Context, req kernel.Request, _ kernel.StreamWriter,
) (kernel.Result, error) {
	var parsed tunnelv1.DescribeCapabilitiesReq
	if len(req.Params) > 0 {
		_ = json.Unmarshal(req.Params, &parsed)
	}
	desc := a.registry.Describe(parsed.Names)
	raw, err := json.Marshal(desc)
	if err != nil {
		return kernel.Result{}, err
	}
	return kernel.Result{Data: raw, IsJSON: true}, nil
}

func (a *Adapter) handleSysConfigUpdate(
	_ context.Context, req kernel.Request, _ kernel.StreamWriter,
) (kernel.Result, error) {
	if len(req.Params) == 0 {
		return kernel.Result{}, nil
	}
	var cfg tunnelv1.ConfigUpdatePayload
	if err := json.Unmarshal(req.Params, &cfg); err != nil {
		return kernel.Result{}, err
	}
	a.ApplyServerConfig(cfg)
	raw, _ := json.Marshal(map[string]any{"applied": true})
	return kernel.Result{Data: raw, IsJSON: true}, nil
}

// 异步任务已离开内核处理器调用栈，需在本协程恢复异常。
func recoverTask(name string) {
	if r := recover(); r != nil {
		logs.Errorf("%s task panic: %v", name, r)
	}
}

func (a *Adapter) handleSysUninstall(
	ctx context.Context, _ kernel.Request, _ kernel.StreamWriter,
) (kernel.Result, error) {
	logs.Warn("received sys.uninstall push from server, starting agent uninstall")
	if err := ctx.Err(); err != nil {
		return kernel.Result{}, err
	}
	go func() { defer recoverTask("uninstall"); upgrade.UninstallAgent() }()
	raw, _ := json.Marshal(map[string]any{"uninstalling": true})
	return kernel.Result{Data: raw, IsJSON: true}, nil
}

func (a *Adapter) handleBuildStart(
	ctx context.Context, req kernel.Request, _ kernel.StreamWriter,
) (kernel.Result, error) {
	var buildInfo api.ThirdPartyBuildInfo
	if err := json.Unmarshal(req.Params, &buildInfo); err != nil {
		return kernel.Result{}, fmt.Errorf("invalid ThirdPartyBuildInfo json: %w", err)
	}
	if buildInfo.BuildId == "" || buildInfo.VmSeqId == "" {
		return kernel.Result{}, fmt.Errorf("missing buildId or vmSeqId")
	}
	idemKey := job.BuildKey(&buildInfo)
	// 串行化相同任务的检查、预占与回退。任务本身在异步协程运行。
	a.reserveMu.Lock()
	defer a.reserveMu.Unlock()
	if err := ctx.Err(); err != nil {
		return kernel.Result{}, err
	}

	// 同一执行正在处理或可能已运行过时，重复应答不再启动 Worker。
	if job.HasBuild(idemKey) || a.checkOrMarkIdempotent(idemKey) {
		return currentBuildAck(tunnelv1.BuildStartAck_ACCEPTED, "idempotent_already_accepted")
	}

	// 2. 在锁内原子检查退出、升级状态并尝试占用槽位
	decision, normal, docker := job.ReserveAndStartBuildV2(&buildInfo, func(mayHaveStarted bool) {
		if mayHaveStarted {
			a.markIdempotentFinished(idemKey)
		} else {
			// 完工上报已结束。若失败回执丢失，允许后台按原启动超时回队后再派。
			a.unmarkIdempotent(idemKey)
		}
	})

	if decision == job.V2ReserveAccepted {
		return buildAck(tunnelv1.BuildStartAck_ACCEPTED, "", normal, docker)
	}
	a.unmarkIdempotent(idemKey)
	switch decision {
	case job.V2ReserveBusy:
		return buildAck(tunnelv1.BuildStartAck_BUSY, "agent_parallel_slot_full", normal, docker)
	case job.V2ReserveExiting:
		return buildAck(tunnelv1.BuildStartAck_RETRY_LATER, "agent_exiting", normal, docker)
	default:
		return buildAck(tunnelv1.BuildStartAck_RETRY_LATER, "agent_upgrading_in_progress", normal, docker)
	}
}

func currentBuildAck(decision tunnelv1.BuildStartAck_Decision, reason string) (kernel.Result, error) {
	normal, docker := job.RunningCounts()
	return buildAck(decision, reason, normal, docker)
}

func buildAck(protoDecision tunnelv1.BuildStartAck_Decision, reason string, normal, docker int) (kernel.Result, error) {
	ackBytes, err := proto.Marshal(&tunnelv1.BuildStartAck{
		Decision:      protoDecision,
		Reason:        reason,
		RunningNormal: int32(normal),
		RunningDocker: int32(docker),
	})
	if err != nil {
		return kernel.Result{}, err
	}
	return kernel.Result{Data: ackBytes, IsJSON: false}, nil
}

func (a *Adapter) handleUpgradeStart(
	ctx context.Context, req kernel.Request, _ kernel.StreamWriter,
) (kernel.Result, error) {
	var reqItem struct {
		api.UpgradeItem
		Expected *api.UpgradeInfo `json:"expected"`
	}
	if err := json.Unmarshal(req.Params, &reqItem); err != nil {
		return kernel.Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return kernel.Result{}, err
	}
	status := upgrade.TryStartUpgrade(reqItem.UpgradeItem, reqItem.Expected, a.OnUpgradeFinished)
	raw, _ := json.Marshal(map[string]string{"status": status})
	return kernel.Result{Data: raw, IsJSON: true}, nil
}

func (a *Adapter) handleDockerDebugStart(
	ctx context.Context, req kernel.Request, _ kernel.StreamWriter,
) (kernel.Result, error) {
	// 与 V1 的 checkDockerDebug 一致，仅限制镜像调试。普通 Docker 首单仍可自动初始化。
	if !config.Snapshot().EnableDockerBuild {
		return kernel.Result{}, kernel.NewCodedError(tunnelv1.CodeForbidden, "docker debug disabled by local config")
	}
	var debugInfo api.ImageDebug
	if err := json.Unmarshal(req.Params, &debugInfo); err != nil {
		return kernel.Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return kernel.Result{}, err
	}
	debugURL, ok, reason := imagedebug.StartImageDebugDirect(ctx, &debugInfo)
	raw, _ := json.Marshal(map[string]any{
		"success":  ok,
		"debugUrl": debugURL,
		"message":  reason,
	})
	return kernel.Result{Data: raw, IsJSON: true}, nil
}

const pipelineLimit = 2

// 接单函数异步返回，必须让执行中的命令继续占用名额。拒绝时不能留下幂等记录。
func (a *Adapter) reservePipeline(key string) (duplicate bool, err error) {
	a.reserveMu.Lock()
	defer a.reserveMu.Unlock()
	if a.checkOrMarkIdempotent(key) {
		return true, nil
	}
	if a.pipelineRunning >= pipelineLimit {
		a.unmarkIdempotent(key)
		return false, kernel.NewCodedError(tunnelv1.CodeSlotBusy, "pipeline concurrency limit reached")
	}
	a.pipelineRunning++
	return false, nil
}

func (a *Adapter) finishPipeline(key string) {
	a.reserveMu.Lock()
	defer a.reserveMu.Unlock()
	a.markIdempotentFinished(key)
	a.pipelineRunning--
}

func (a *Adapter) handlePipelineExec(
	ctx context.Context, req kernel.Request, _ kernel.StreamWriter,
) (kernel.Result, error) {
	if !config.Snapshot().EnablePipeline || !pipeline.Available {
		return kernel.Result{}, kernel.NewCodedError(
			tunnelv1.CodeForbidden, "agent pipeline capability disabled by local config",
		)
	}
	var pipeData map[string]any
	if err := json.Unmarshal(req.Params, &pipeData); err != nil {
		return kernel.Result{}, err
	}
	seqID, _ := pipeData["seqId"].(string)
	if !pipelineSeqID.MatchString(seqID) || pipeData["type"] != pipeline.COMMAND {
		return kernel.Result{}, kernel.NewCodedError(tunnelv1.CodeMethodNotFound, "unsupported pipeline")
	}
	if cmd, ok := pipeData["command"].(string); !ok || strings.TrimSpace(cmd) == "" {
		return kernel.Result{}, fmt.Errorf("empty pipeline command")
	}
	if err := ctx.Err(); err != nil {
		return kernel.Result{}, err
	}
	key := "pipeline-" + seqID
	duplicate, err := a.reservePipeline(key)
	if err != nil {
		return kernel.Result{}, err
	}
	if duplicate {
		return kernel.Result{Data: []byte(`{"accepted":true}`), IsJSON: true}, nil
	}
	go func() {
		defer recoverTask("pipeline")
		defer a.finishPipeline(key)
		pipeline.RunPipelineWithReporter(pipeData, a.reportPipelineStatus)
	}()
	raw, _ := json.Marshal(map[string]any{"accepted": true})
	return kernel.Result{Data: raw, IsJSON: true}, nil
}

// Pipeline 结果沿用原接口，不将命令输出广播给其他服务。
func (a *Adapter) reportPipelineStatus(resp *api.PipelineResponse) {
	// RESPONSE 为 MySQL TEXT。按字节限制，避免非法 UTF-8 或超长输出使整个完工请求失败。
	if len(resp.Response) > 60000 {
		resp.Response = strings.ToValidUTF8(resp.Response[:60000], "") + "\n[truncated]"
	}
	res, err := api.UpdatePipelineStatus(resp)
	if resp.Status == pipeline.StatusExecuting || (err == nil && res != nil && res.IsOk() && res.Data == true) {
		return
	}
	logs.Errorf("pipeline status update failed seqId=%s error=%v", resp.SeqId, err)
}

var checkCreateProcess sync.Once

// ApplyServerConfig 首次注册和在线更新走同一入口，完成应用后再上报摘要。
func (a *Adapter) ApplyServerConfig(cfg tunnelv1.ConfigUpdatePayload) {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if cfg.CreateMod != nil {
		create.UpdateCreateModFlag(*cfg.CreateMod)
		if runtime.GOOS == "windows" && *cfg.CreateMod {
			checkCreateProcess.Do(func() {
				if !create.CheckOnlyProcess(create.AgentProcess) {
					systemutil.ExitProcess(constant.DaemonExitCode)
				}
			})
		}
	}

	if config.GAgentConfig == nil {
		return
	}
	config.RuntimeMu.Lock()
	changed := false
	if cfg.ParallelTaskCount != nil && config.GAgentConfig.ParallelTaskCount != *cfg.ParallelTaskCount {
		config.GAgentConfig.ParallelTaskCount = *cfg.ParallelTaskCount
		changed = true
	}
	if cfg.DockerParallelTaskCount != nil &&
		config.GAgentConfig.DockerParallelTaskCount != *cfg.DockerParallelTaskCount {
		config.GAgentConfig.DockerParallelTaskCount = *cfg.DockerParallelTaskCount
		changed = true
	}
	if cfg.Gateway != "" && cfg.Gateway != config.GAgentConfig.Gateway {
		config.GAgentConfig.Gateway = cfg.Gateway
		systemutil.SetDevopsGateway(cfg.Gateway)
		changed = true
	}
	if cfg.FileGateway != "" && cfg.FileGateway != config.GAgentConfig.FileGateway {
		config.GAgentConfig.FileGateway = cfg.FileGateway
		changed = true
	}
	if cfg.KeepLogsHours != nil && *cfg.KeepLogsHours > 0 &&
		config.GAgentConfig.LogsKeepHours != *cfg.KeepLogsHours {
		config.GAgentConfig.LogsKeepHours = *cfg.KeepLogsHours
		changed = true
	}
	if cfg.IgnoreLocalIPs != nil &&
		config.GAgentConfig.IgnoreLocalIps != *cfg.IgnoreLocalIPs {
		config.GAgentConfig.IgnoreLocalIps = *cfg.IgnoreLocalIPs
		changed = true
	}
	if cfg.Language != "" && config.GAgentConfig.Language != cfg.Language {
		config.GAgentConfig.Language = cfg.Language
		changed = true
	}
	if cfg.EnablePipeline != nil && config.GAgentConfig.EnablePipeline != *cfg.EnablePipeline {
		config.GAgentConfig.EnablePipeline = *cfg.EnablePipeline
		changed = true
	}
	if cfg.CollectorManifestURL != nil {
		if config.GAgentConfig.SyncCollectorManifestURL(cfg.CollectorManifestURL) {
			changed = true
		}
	}
	if cfg.Envs != nil {
		envs.GApiEnvVars.SetEnvs(cfg.Envs)
		if config.GAgentConfig.SyncPersistedProxyEnvs(cfg.Envs) {
			changed = true
		}
	}

	gateway := config.GAgentConfig.Gateway
	manifest := config.GAgentConfig.CollectorManifestURL
	config.RuntimeMu.Unlock()
	if a.collector != nil {
		// 已合并过增量字段。显式清空时必须把空值传给等待首次安装的采集器。
		a.collector.Heartbeat(gateway, &manifest)
	}
	if changed || a.savePending {
		if err := config.GAgentConfig.SaveConfig(); err != nil {
			logs.Warnf("save updated agent config failed: %v", err)
			a.savePending = true
		} else {
			a.savePending = false
		}
	}
	mcp.SyncState()

	if len(config.GAgentConfig.IgnoreLocalIps) > 0 && config.GAgentEnv != nil {
		splitIPs := util.SplitAndTrimSpace(config.GAgentConfig.IgnoreLocalIps, ",")
		if util.Contains(splitIPs, config.GAgentEnv.GetAgentIp()) {
			config.GAgentEnv.SetAgentIp(systemutil.GetAgentIp(splitIPs))
		}
	}
	if a.savePending {
		// 即使重复推送与内存一致，落盘成功前也不能确认摘要。
		a.appliedConfigHash = ""
		return
	}
	a.appliedConfigHash = cfg.ConfigHash
}

// AppliedConfigHash 仅标识本进程已应用的配置，重启后重新注册获取。
func (a *Adapter) AppliedConfigHash() string {
	if a == nil {
		return ""
	}
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	return a.appliedConfigHash
}

func (a *Adapter) checkOrMarkIdempotent(key string) bool {
	now := a.nowFn()
	a.idemMu.Lock()
	defer a.idemMu.Unlock()

	for k, v := range a.idem {
		if !v.running && now.Sub(v.finishedAt) > buildIdempotencyTTL {
			delete(a.idem, k)
		}
	}
	if existing, ok := a.idem[key]; ok {
		if existing.running || now.Sub(existing.finishedAt) <= buildIdempotencyTTL {
			return true
		}
	}
	a.idem[key] = buildIdemEntry{running: true}
	return false
}

func (a *Adapter) markIdempotentFinished(key string) {
	a.idemMu.Lock()
	a.idem[key] = buildIdemEntry{running: false, finishedAt: a.nowFn()}
	a.idemMu.Unlock()
}

func (a *Adapter) unmarkIdempotent(key string) {
	a.idemMu.Lock()
	delete(a.idem, key)
	a.idemMu.Unlock()
}
