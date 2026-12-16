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
	"fmt"
	"strings"
	"sync"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/api"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/common/logs"
)

// buildManager 二进制构建对象管理
type buildManager struct {
	// 预占转为运行时，快照和并发检查都只能看见其中一个阶段。
	transition sync.RWMutex
	// preInstances 按 BuildKey 存储尚未取得 PID 的任务摘要。
	preInstances sync.Map
	// instances 正在执行中的构建对象 [int]*api.ThirdPartyBuildInfo
	instances sync.Map
}

var GBuildManager *buildManager

func init() {
	GBuildManager = new(buildManager)
}

func (b *buildManager) GetInstanceCount() int {
	var i = 0
	b.instances.Range(func(_, _ interface{}) bool {
		i++
		return true
	})
	return i
}

func (b *buildManager) GetInstanceStr() string {
	var sb strings.Builder
	b.instances.Range(func(_, value interface{}) bool {
		v := *value.(*api.ThirdPartyBuildInfo)
		sb.WriteString(fmt.Sprintf("%s[%s],", v.BuildId, v.VmSeqId))
		return true
	})
	return sb.String()
}

func (b *buildManager) GetInstances() []api.ThirdPartyBuildInfo {
	result := make([]api.ThirdPartyBuildInfo, 0)
	b.instances.Range(func(_, value interface{}) bool {
		result = append(result, *value.(*api.ThirdPartyBuildInfo))
		return true
	})
	return result
}

// DiagnosticSnapshot 取同一时刻的运行任务和预占任务。耗时的进程探测留到锁外执行。
func (b *buildManager) DiagnosticSnapshot() (map[int]*api.ThirdPartyBuildInfo, []api.ThirdPartyTaskInfo) {
	b.transition.RLock()
	defer b.transition.RUnlock()
	result := make(map[int]*api.ThirdPartyBuildInfo)
	b.instances.Range(func(key, value interface{}) bool {
		pid := key.(int)
		info := value.(*api.ThirdPartyBuildInfo)
		result[pid] = info
		return true
	})
	return result, b.pendingTasks()
}

func (b *buildManager) AddBuild(processId int, buildInfo *api.ThirdPartyBuildInfo) {
	logs.Infof("add build processId=%d build=%s", processId, BuildKey(buildInfo))
	b.transition.Lock()
	b.instances.Store(processId, buildInfo)
	b.DeletePreInstance(BuildKey(buildInfo))
	b.transition.Unlock()
	notifyBuildCountChanged()
}

// OccupiedCount 同时统计正在启动和已拿到 PID 的任务。
func (b *buildManager) OccupiedCount() int {
	b.transition.RLock()
	defer b.transition.RUnlock()
	return b.GetInstanceCount() + b.GetPreInstancesCount()
}

func taskInfo(info *api.ThirdPartyBuildInfo) api.ThirdPartyTaskInfo {
	return api.ThirdPartyTaskInfo{ProjectId: info.ProjectId, BuildId: info.BuildId, VmSeqId: info.VmSeqId, Workspace: info.Workspace}
}

// TaskSnapshot 用于连接注册与状态上报，不读取磁盘或探测历史进程。
func (b *buildManager) TaskSnapshot() []api.ThirdPartyTaskInfo {
	b.transition.RLock()
	defer b.transition.RUnlock()
	tasks := b.pendingTasks()
	b.instances.Range(func(_, value any) bool {
		tasks = append(tasks, taskInfo(value.(*api.ThirdPartyBuildInfo)))
		return true
	})
	return tasks
}

// 调用方持有 transition 读锁，避免同一任务在两张表中重复出现。
func (b *buildManager) pendingTasks() []api.ThirdPartyTaskInfo {
	tasks := make([]api.ThirdPartyTaskInfo, 0)
	b.preInstances.Range(func(_, value any) bool {
		tasks = append(tasks, value.(api.ThirdPartyTaskInfo))
		return true
	})
	return tasks
}

func (b *buildManager) DeleteBuild(processId int) {
	b.instances.Delete(processId)
	notifyBuildCountChanged()
}

func (b *buildManager) GetPreInstancesCount() int {
	var i = 0
	b.preInstances.Range(func(_, _ interface{}) bool {
		i++
		return true
	})
	return i
}

func (b *buildManager) AddPreInstance(info *api.ThirdPartyBuildInfo) {
	b.preInstances.Store(BuildKey(info), taskInfo(info))
}

func (b *buildManager) DeletePreInstance(buildId string) {
	b.preInstances.Delete(buildId)
}
