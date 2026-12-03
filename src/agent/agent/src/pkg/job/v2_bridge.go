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

package job

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/api"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/common/logs"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	exitcode "github.com/TencentBlueKing/bk-ci/agent/src/pkg/exiterror"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/i18n"
)

// V2BuildReservation 表示端侧在锁内原子检查槽位与升级态后的决策结果。
type V2BuildReservation int

const (
	V2ReserveAccepted V2BuildReservation = iota
	V2ReserveBusy
	V2ReserveUpgrading
	V2ReserveExiting
	V2ReserveStorageError
)

var (
	// 普通槽位会在完工上报前释放。退出和升级必须等到回执已发送或进入持久化重试队列。
	v2InFlight        atomic.Int64
	workerStartedHook atomic.Value // func(key string, info *api.ThirdPartyBuildInfo, pid int, containerID string) error
	infraFailureHook  atomic.Value // func(isDocker bool, info *api.ThirdPartyBuildWithStatus)
	buildCountHook    atomic.Value // func()
)

// SetWorkerStartedHook 在 Worker 拉起后或容器启动前补充可用于重启核验的身份。
func SetWorkerStartedHook(fn func(key string, info *api.ThirdPartyBuildInfo, pid int, containerID string) error) {
	workerStartedHook.Store(fn)
}

func recordWorker(info *api.ThirdPartyBuildInfo, pid int, containerID string) error {
	if fn, ok := workerStartedHook.Load().(func(string, *api.ThirdPartyBuildInfo, int, string) error); ok && fn != nil {
		return fn(BuildKey(info), info, pid, containerID)
	}
	return nil
}

// HasBuild 按完整构建键检查预占、普通 Worker 和容器，不能仅按 buildId 判断。
func HasBuild(key string) bool {
	if _, ok := GBuildManager.preInstances.Load(key); ok {
		return true
	}
	if _, ok := GBuildDockerManager.instances.Load(key); ok {
		return true
	}
	found := false
	GBuildManager.instances.Range(func(_, v any) bool {
		found = BuildKey(v.(*api.ThirdPartyBuildInfo)) == key
		return !found
	})
	return found
}

// SetInfraFailureHook 注册构建启动阶段基础设施错误回调（worker 或 docker 拉起失败时触发快照与发件箱记录）。
func SetInfraFailureHook(fn func(isDocker bool, info *api.ThirdPartyBuildWithStatus)) {
	if fn != nil {
		infraFailureHook.Store(fn)
	}
}

// SetBuildCountHook 注册运行中构建数量变化回调，驱动 V2 控制连接即时上报最新负载。
func SetBuildCountHook(fn func()) {
	if fn != nil {
		buildCountHook.Store(fn)
	}
}

func notifyInfraFailure(isDocker bool, info *api.ThirdPartyBuildWithStatus) {
	if v := infraFailureHook.Load(); v != nil {
		if fn, ok := v.(func(bool, *api.ThirdPartyBuildWithStatus)); ok && fn != nil {
			fn(isDocker, info)
		}
	}
}

func notifyBuildCountChanged() {
	if v := buildCountHook.Load(); v != nil {
		if fn, ok := v.(func()); ok && fn != nil {
			fn()
		}
	}
}

// RunningCounts 返回当前本机真实占用的普通构建槽位数（含已认领未出 PID 的 preInstances）与 Docker 构建槽位数。
func RunningCounts() (normal int, docker int) {
	return GBuildManager.GetInstanceCount() + GBuildManager.GetPreInstancesCount(),
		GBuildDockerManager.GetInstanceCount()
}

// ReserveAndStartBuildV2 在 BuildTotalManager.Lock 下检查待退出和升级状态，
// 检查并占用普通或 Docker 并发槽位，随后在后台协程中异步执行构建并在结束时回调 onDone。
// 参数非法或环境不满足等永久性错误仍先返回 V2ReserveAccepted，随后沿用现有 workerBuildFinish 上报失败（RFC §4.2）。
func ReserveAndStartBuildV2(
	buildInfo *api.ThirdPartyBuildInfo,
	beforeStart func() error, onDone func(),
) (V2BuildReservation, int, int) {
	if buildInfo == nil {
		return V2ReserveAccepted, 0, 0
	}

	if !BuildTotalManager.Lock.TryLock() {
		normal, docker := RunningCounts()
		return V2ReserveUpgrading, normal, docker
	}
	// 待退出时保留已接任务的幂等应答，拒绝新的预占，给自愈留出空闲窗口。
	if exitcode.PeekExitError() != nil {
		normal, docker := RunningCounts()
		BuildTotalManager.Lock.Unlock()
		return V2ReserveExiting, normal, docker
	}
	if BuildTotalManager.Upgrading.Load() {
		normal, docker := RunningCounts()
		BuildTotalManager.Lock.Unlock()
		return V2ReserveUpgrading, normal, docker
	}

	isDocker := buildInfo.DockerBuildInfo != nil
	dockerCanRun, normalCanRun := CheckParallelTaskCount()
	// 必须先确认槽位可用，再记录幂等键，避免把 BUSY 误记为受理。
	if (isDocker && !dockerCanRun) || (!isDocker && !normalCanRun) {
		normal, docker := RunningCounts()
		BuildTotalManager.Lock.Unlock()
		return V2ReserveBusy, normal, docker
	}
	if err := beforeStart(); err != nil {
		normal, docker := RunningCounts()
		BuildTotalManager.Lock.Unlock()
		logs.Errorf("persist accepted build failed: %v", err)
		return V2ReserveStorageError, normal, docker
	}
	var slot buildSlotType
	if isDocker {
		GBuildDockerManager.AddBuild(BuildKey(buildInfo), &api.ThirdPartyDockerTaskInfo{
			ProjectId: buildInfo.ProjectId,
			BuildId:   buildInfo.BuildId,
			VmSeqId:   buildInfo.VmSeqId,
		})
		slot = buildTypeDocker
	} else {
		GBuildManager.AddPreInstance(BuildKey(buildInfo))
		slot = buildTypeNormal
	}
	v2InFlight.Add(1)
	normal, docker := RunningCounts()
	BuildTotalManager.Lock.Unlock()

	notifyBuildCountChanged()

	runReservedV2(buildInfo, slot, onDone, func() {
		i18n.CheckLocalizer()
		switch slot {
		case buildTypeDocker:
			runDockerBuild(buildInfo)
		case buildTypeNormal:
			if err := runBuild(buildInfo); err != nil {
				logs.WithError(err).Error("v2 start normal build failed")
			}
		}
	})
	return V2ReserveAccepted, normal, docker
}

// ResumeBuildV2 只接管已验证存活的 Worker，不再创建进程或容器。
// 即使并发上限已经降低，旧任务也必须计入负载并上报结果。
func ResumeBuildV2(
	info *api.ThirdPartyBuildInfo, pid int, containerID string,
	alive func() (bool, error), onDone func(),
) {
	key := BuildKey(info)
	BuildTotalManager.Lock.Lock()
	v2InFlight.Add(1)
	slot := buildTypeNormal
	if containerID != "" {
		slot = buildTypeDocker
		GBuildDockerManager.AddBuild(key, &api.ThirdPartyDockerTaskInfo{
			ProjectId: info.ProjectId, BuildId: info.BuildId, VmSeqId: info.VmSeqId,
		})
	} else {
		GBuildManager.instances.Store(pid, info)
	}
	BuildTotalManager.Lock.Unlock()
	notifyBuildCountChanged()
	runReservedV2(info, slot, onDone, func() {
		if containerID != "" {
			defer GBuildDockerManager.RemoveBuild(key)
			runner := newBuildDockerRunner(info)
			ctx := context.Background()
			waitDockerBuild(ctx, runner, info, containerID, containerID)
			if config.IsDebug {
				return
			}
			// wait 失败时容器可能仍在执行，禁止无条件强删。
			if running, err := alive(); err != nil || running {
				return
			}
			if err := runner.RemoveContainer(ctx, containerID); err != nil {
				logs.WithError(err).Warn("remove recovered build container")
			}
			return
		}
		// 旧进程已不是当前 Agent 的子进程，不能使用 cmd.Wait。
		defer GBuildManager.instances.CompareAndDelete(pid, info)
		for {
			time.Sleep(time.Second)
			running, err := alive()
			if err == nil && !running {
				break
			}
		}
		// 与 Unix / Windows 的正常完工路径使用相同的 Worker 错误文件。
		msg, err := os.ReadFile(getWorkerErrorMsgFile(info.BuildId, info.VmSeqId))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			workerBuildFinish(info.ToFinish(false, err.Error(), api.BuildProcessRunErrorEnum))
		} else if len(msg) > 0 {
			workerBuildFinish(info.ToFinish(false, string(msg), api.BuildProcessRunErrorEnum))
		} else {
			workerBuildFinish(info.ToFinish(true, "", api.NoErrorEnum))
		}
	})
}

func runReservedV2(buildInfo *api.ThirdPartyBuildInfo, slot buildSlotType, onDone, run func()) {
	go func() {
		defer v2InFlight.Add(-1)
		defer func() {
			if r := recover(); r != nil {
				logs.Errorf("build panic build=%s: %v", BuildKey(buildInfo), r)
				if slot == buildTypeDocker {
					GBuildDockerManager.RemoveBuild(BuildKey(buildInfo))
				} else {
					GBuildManager.DeletePreInstance(BuildKey(buildInfo))
				}
				reportFinish(buildInfo.ToFinish(false, "agent build panic", api.LoseRunFileErrorEnum))
			}
			if onDone != nil {
				onDone()
			}
			notifyBuildCountChanged()
		}()
		run()
	}()
}

// reportFinish 对网络异常和业务错误统一走持久化补报，隔离单个任务的故障。
func reportFinish(info *api.ThirdPartyBuildWithStatus) {
	result, err := api.WorkerBuildFinish(info)
	if err == nil && result != nil && !result.IsNotOk() {
		return
	}
	logs.Errorf("worker finish failed build=%s err=%v", BuildKey(&info.ThirdPartyBuildInfo), err)
	if fn, ok := finishRetryHook.Load().(func(*api.ThirdPartyBuildWithStatus)); ok {
		fn(info)
	}
}

var finishRetryHook atomic.Value

// SetFinishRetryHook 由 Agent 启动时注入持久化补报，避免 job 包直接依赖存储层。
func SetFinishRetryHook(fn func(*api.ThirdPartyBuildWithStatus)) {
	finishRetryHook.Store(fn)
}
