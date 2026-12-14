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

package audit

import (
	"encoding/json"
	"io"
	"log"
	"os"
	"sync"
	"time"
)

// Entry 表示网关侧落盘的单条结构化调用审计记录。
// 注意：为防止泄露构建参数中的解密镜像凭据或环境变量，审计层严禁记录请求或响应的原始 payload，只记元数据。
type Entry struct {
	Timestamp string `json:"ts"`
	TraceID   string `json:"traceId"`
	Caller    string `json:"caller"`
	Operator  string `json:"operator,omitempty"`
	ProjectID string `json:"projectId"`
	AgentID   string `json:"agentId"`
	Method    string `json:"method"`
	Code      int32  `json:"code"`
	CostMs    int64  `json:"costMs"`
	RespBytes int    `json:"respBytes"`
}

// Logger 提供并发安全的 JSON Lines 审计输出，默认输出到标准输出供容器日志平台采集。
type Logger struct {
	mu  sync.Mutex
	out io.Writer
}

// NewLogger 创建审计记录器，out 为 nil 时默认输出至 os.Stdout。
func NewLogger(out io.Writer) *Logger {
	if out == nil {
		out = os.Stdout
	}
	return &Logger{out: out}
}

// Record 序列化并写入一条调用审计记录。
func (l *Logger) Record(e Entry) {
	if e.Timestamp == "" {
		e.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}
	raw, err := json.Marshal(e)
	if err != nil {
		log.Printf("[audit] marshal entry failed: %v", err)
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = l.out.Write(append(raw, '\n'))
}
