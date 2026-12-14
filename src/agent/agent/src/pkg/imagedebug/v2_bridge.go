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

package imagedebug

import (
	"context"
	"sync"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/api"
)

type debugWaitResult struct {
	debugURL string
	errMsg   string
}

var debugWaiters sync.Map // debugId(int64) -> chan debugWaitResult

func notifyDebugReady(debugID int64, debugURL, errMsg string) {
	if v, ok := debugWaiters.LoadAndDelete(debugID); ok {
		ch := v.(chan debugWaitResult)
		select {
		case ch <- debugWaitResult{debugURL: debugURL, errMsg: errMsg}:
		default:
		}
	}
}

// StartImageDebugDirect 为 V2 直接派发链路启动镜像调试容器并在 ctx 超时前等待生成的 WebSocket 调试地址。
// 若镜像体积较大拉取耗时超过本次 RPC 窗口，后台 DoImageDebug 协程仍会继续运行并通过 FinishDockerDebug 回写结果。
func StartImageDebugDirect(ctx context.Context, debugInfo *api.ImageDebug) (string, bool, string) {
	if debugInfo == nil {
		return "", false, "empty image debug payload"
	}
	waitCh := make(chan debugWaitResult, 1)
	if _, loaded := debugWaiters.LoadOrStore(debugInfo.DebugId, waitCh); loaded {
		return "", true, "container_starting_async"
	}

	go func() {
		defer debugWaiters.CompareAndDelete(debugInfo.DebugId, waitCh)
		DoImageDebug(debugInfo)
	}()

	select {
	case res := <-waitCh:
		if res.errMsg != "" {
			return "", false, res.errMsg
		}
		return res.debugURL, true, ""
	case <-ctx.Done():
		return "", true, "container_starting_async"
	}
}
