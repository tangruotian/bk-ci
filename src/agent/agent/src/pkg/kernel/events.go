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

package kernel

import "sync"

// InfraEventKind 定义进程内轻量事件类别，仅覆盖基础设施异常与构建启停，不引入重型事件总线。
type InfraEventKind string

const (
	EventExitError         InfraEventKind = "exit_error"
	EventDockerStartFailed InfraEventKind = "docker_start_failed"
	EventWorkerStartFailed InfraEventKind = "worker_start_failed"
	EventBuildCountChanged InfraEventKind = "build_count_changed"
)

// InfraEvent 为进程内异步通知消息，驱动 FlightRecorder 快照抓取、本地发件箱落盘与任务数即时上报。
type InfraEvent struct {
	Kind      InfraEventKind
	BuildID   string
	VmSeqID   string
	ErrorCode string
	Message   string
}

// Notifier 使用带缓冲通道实现无阻塞订阅分发，避免诊断或上报慢阻塞构建主流程。
type Notifier struct {
	mu   sync.RWMutex
	subs []chan InfraEvent
}

// GlobalNotifier 为进程级默认事件通知器，方便 job / exiterror 等复用包零侵入投递一行事件。
var GlobalNotifier = NewNotifier()

// NewNotifier 创建新的事件通知器。
func NewNotifier() *Notifier {
	return &Notifier{}
}

// Subscribe 注册一个带缓冲的订阅通道（cap 默认 64）。
func (n *Notifier) Subscribe(bufSize int) <-chan InfraEvent {
	if bufSize <= 0 {
		bufSize = 64
	}
	ch := make(chan InfraEvent, bufSize)
	n.mu.Lock()
	n.subs = append(n.subs, ch)
	n.mu.Unlock()
	return ch
}

// Publish 非阻塞广播事件；若某个订阅者消费过慢导致缓冲满，仅跳过该慢订阅者，绝不阻塞业务协程。
func (n *Notifier) Publish(ev InfraEvent) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	for _, ch := range n.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}
