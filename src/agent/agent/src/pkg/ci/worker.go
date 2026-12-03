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
	"errors"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/shirou/gopsutil/v4/process"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/common/logs"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/dockercli"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/job"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/localstate"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/util/systemutil"
)

// RecoverBuilds 在开始接单前恢复仍在运行的任务，补回槽位和完工上报。
// 启动扫描有总时限。超时或运行时暂不可用的记录在重推时再次核验。
func (a *Adapter) RecoverBuilds() {
	keys, err := a.state.PreviousWorkerKeys()
	if err != nil {
		logs.WithError(err).Warn("list previous build workers")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, key := range keys {
		if ctx.Err() != nil {
			break
		}
		_, worker, err := a.state.BuildAcceptance(key)
		if err == nil && worker != nil && !job.HasBuild(key) {
			_, err = a.recoverWorker(ctx, key, worker)
		}
		if err != nil {
			logs.WithError(err).Warn("restore previous build worker")
		}
	}
}

// 仅在接单前或持有 reserveMu 时调用。上次 Agent 的进程监控协程已消失，
// 只回复幂等成功会丢失 Worker 结束后的 Dispatch 完工回调。
func (a *Adapter) recoverWorker(ctx context.Context, key string, worker *localstate.WorkerIdentity) (bool, error) {
	if job.BuildKey(&worker.Build) != key {
		return false, fmt.Errorf("mismatched worker build key")
	}
	alive, err := workerAlive(ctx, *worker)
	if !alive || err != nil {
		return false, err
	}
	if !a.checkOrMarkIdempotent(key) {
		job.ResumeBuildV2(&worker.Build, int(worker.PID), worker.ContainerID, func() (bool, error) {
			return workerAlive(context.Background(), *worker)
		}, func() { a.finishBuild(key) })
	}
	return true, nil
}

// 新进程的任务表为空时，旧 Worker 可能仍在宿主机或 Docker 守护进程中执行。
// PID 可能已被复用，必须同时匹配创建时间。无法确认时由调用方返回 RETRY_LATER。
func workerAlive(ctx context.Context, worker localstate.WorkerIdentity) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if worker.ContainerID != "" {
		return dockercli.NewRunner(systemutil.GetWorkDir(), nil).ContainerRunning(ctx, worker.ContainerID)
	}
	if worker.PID <= 0 {
		return false, fmt.Errorf("invalid worker identity")
	}
	proc, err := process.NewProcessWithContext(ctx, worker.PID)
	if errors.Is(err, process.ErrorProcessNotRunning) || errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	created, err := proc.CreateTimeWithContext(ctx)
	if err != nil {
		return false, err
	}
	if worker.CreatedAt == 0 {
		return false, fmt.Errorf("worker creation time unavailable")
	}
	if created != worker.CreatedAt {
		return false, nil
	}
	if runtime.GOOS != "windows" {
		status, err := proc.StatusWithContext(ctx)
		if err != nil {
			return false, err
		}
		for _, state := range status {
			if state == process.Zombie {
				return false, nil
			}
		}
	}
	return true, nil
}
