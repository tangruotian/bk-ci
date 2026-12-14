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
	"sync"
	"time"

	exitcode "github.com/TencentBlueKing/bk-ci/agent/src/pkg/exiterror"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/job"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
	"github.com/google/uuid"
)

// 每个 WS 会话独立注册一次，以后只发容量变化。ACK 丢失重发同一请求，不轮询空队列。
type buildWait struct {
	mu      sync.Mutex
	last    *tunnelv1.BuildWait
	pending *tunnelv1.Envelope
	send    func(*tunnelv1.Envelope) error
	retry   *time.Timer
}

func (w *buildWait) refresh() {
	w.mu.Lock()
	defer w.mu.Unlock()
	var now tunnelv1.BuildWait
	if !job.BuildTotalManager.Upgrading.Load() && exitcode.PeekExitError() == nil {
		now.Docker, now.Normal = job.CheckParallelTaskCount()
	}
	if w.last != nil && *w.last == now {
		return
	}
	w.last = &now
	w.pending, _ = tunnelv1.NewJSONReq(uuid.NewString(), "", tunnelv1.MethodCIBuildWait, now, 0)
	w.sendLocked()
}

func (w *buildWait) sendLocked() {
	if w.pending == nil {
		return
	}
	_ = w.send(w.pending)
	w.retry.Reset(2 * time.Second)
}

func (w *buildWait) ack(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pending != nil && w.pending.RequestId == id {
		w.pending = nil
		w.retry.Stop()
	}
}
