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
	"sync/atomic"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/api"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/common/logs"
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
)

var (
	// 构建回调结束前仍视为执行中，避免升级提前中断收尾。
	v2InFlight       atomic.Int64
	infraFailureHook atomic.Value // func(isDocker bool, info *api.ThirdPartyBuildWithStatus)
	buildCountHook   atomic.Value // func()
)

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

// SetInfraFailureHook 注册构建启动阶段基础设施错误回调（worker 或 docker 拉起失败时触发快照与在线上报）。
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
	return GBuildManager.OccupiedCount(),
		GBuildDockerManager.GetInstanceCount()
}

// ReserveAndStartBuildV2 在 BuildTotalManager.Lock 下检查待退出和升级状态，
// 检查并占用普通或 Docker 并发槽位，随后在后台协程中异步执行构建并在结束时回调 onDone。
// 参数非法或环境不满足等永久性错误仍先返回 V2ReserveAccepted，随后沿用现有 workerBuildFinish 上报失败（RFC §4.2）。
func ReserveAndStartBuildV2(
	buildInfo *api.ThirdPartyBuildInfo,
	onDone func(mayHaveStarted bool),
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
	// 预占前在同一把锁内检查并发。BUSY 返回后由接单入口撤销临时幂等标记。
	if (isDocker && !dockerCanRun) || (!isDocker && !normalCanRun) {
		normal, docker := RunningCounts()
		BuildTotalManager.Lock.Unlock()
		return V2ReserveBusy, normal, docker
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
		GBuildManager.AddPreInstance(buildInfo)
		slot = buildTypeNormal
	}
	v2InFlight.Add(1)
	normal, docker := RunningCounts()
	BuildTotalManager.Lock.Unlock()

	notifyBuildCountChanged()

	go runReservedV2(buildInfo, slot, onDone)
	return V2ReserveAccepted, normal, docker
}

// runReservedV2 在独立协程中复用 V1 执行路径，完工上报结束后才通知接单入口处理去重记录。
func runReservedV2(buildInfo *api.ThirdPartyBuildInfo, slot buildSlotType, onDone func(mayHaveStarted bool)) {
	// 只有明确未启动时才允许重新派发。panic 等结果未知的路径保留短期去重。
	mayHaveStarted := true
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
			onDone(mayHaveStarted)
		}
		notifyBuildCountChanged()
	}()

	i18n.CheckLocalizer()
	switch slot {
	case buildTypeDocker:
		mayHaveStarted = runDockerBuild(buildInfo)
	case buildTypeNormal:
		if err := runBuild(buildInfo); err != nil {
			mayHaveStarted = false
			logs.WithError(err).Error("v2 start normal build failed")
		}
	}
}

// reportFinish 沿用原完工接口，失败只记日志，最终状态由后台超时处理。
func reportFinish(info *api.ThirdPartyBuildWithStatus) {
	result, err := api.WorkerBuildFinish(info)
	if err == nil && result != nil && !result.IsNotOk() {
		return
	}
	logs.Errorf("worker finish failed build=%s err=%v", BuildKey(&info.ThirdPartyBuildInfo), err)
}
