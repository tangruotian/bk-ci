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

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gopkg.in/natefinch/lumberjack.v2"

	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

// CodedError 允许能力实现显式返回协议标准错误码（如 1009 平台不支持、1004 参数越界）。
type CodedError struct {
	Code int32
	Msg  string
}

func (e *CodedError) Error() string {
	return e.Msg
}

// NewCodedError 构造携带标准协议错误码的错误实例。
func NewCodedError(code int32, msg string) error {
	return &CodedError{Code: code, Msg: msg}
}

// AuditEntry 为端侧写往 logs/audit.log 的本地审计日志结构（保留 7 天，机器主人可随时自行核查云端操作）。
type AuditEntry struct {
	Timestamp string `json:"ts"`
	TraceID   string `json:"traceId,omitempty"`
	RequestID string `json:"requestId"`
	Caller    string `json:"caller,omitempty"`
	Operator  string `json:"operator,omitempty"`
	Method    string `json:"method"`
	Code      int32  `json:"code"`
	CostMs    int64  `json:"costMs"`
	OutBytes  int    `json:"outBytes"`
}

// Dispatcher 负责端侧能力的统一调度：并发信号量控制（单机诊断总并发 <= 2）、deadline 超时裁剪、
// 活跃请求 CANCEL 取消传播、panic 捕获隔离、输出预算截断以及端侧审计日志落盘。
type Dispatcher struct {
	registry *Registry
	diagSem  chan struct{}
	inFlight sync.Map // requestID -> context.CancelFunc
	auditMu  sync.Mutex
	auditOut *lumberjack.Logger
}

// NewDispatcher 创建能力调度器；workDir 非空时自动初始化 logs/audit.log 7 天滚动审计文件。
func NewDispatcher(registry *Registry, workDir string) *Dispatcher {
	var auditWriter *lumberjack.Logger
	if workDir != "" {
		logDir := filepath.Join(workDir, "logs")
		_ = os.MkdirAll(logDir, 0755)
		auditWriter = &lumberjack.Logger{
			Filename:   filepath.Join(logDir, "audit.log"),
			MaxSize:    20, // MB
			MaxBackups: 5,
			MaxAge:     7, // 保留 7 天（RFC §8.4）
		}
	}
	return &Dispatcher{
		registry: registry,
		diagSem:  make(chan struct{}, 2), // 单机诊断类调用总并发上限 <= 2（RFC §6.4）
		auditOut: auditWriter,
	}
}

// Close 关闭端侧审计文件句柄。
func (d *Dispatcher) Close() error {
	if d.auditOut != nil {
		return d.auditOut.Close()
	}
	return nil
}

// Cancel 根据网关透传的 CANCEL 帧立即中断对应 request_id 的执行上下文。
func (d *Dispatcher) Cancel(requestID string) {
	if requestID == "" {
		return
	}
	if v, ok := d.inFlight.Load(requestID); ok {
		if cancelFn, ok := v.(context.CancelFunc); ok {
			cancelFn()
		}
	}
}

// DispatchLocal 供本机 127.0.0.1 MCP 适配器直接调用只读能力，复用同一套超时、并发与审计保护。
func (d *Dispatcher) DispatchLocal(ctx context.Context, method string, params []byte) (Result, int32, string) {
	env := &tunnelv1.Envelope{
		RequestId:     fmt.Sprintf("local-%d", time.Now().UnixNano()),
		Type:          tunnelv1.FrameType_REQ,
		Method:        method,
		PayloadIsJson: true,
		Payload:       params,
		Meta:          map[string]string{tunnelv1.MetaKeyCaller: "local-mcp"},
	}
	var res Result
	var finalCode int32
	var finalMsg string
	d.DispatchEnvelope(ctx, env, func(out *tunnelv1.Envelope) error {
		finalCode = out.Code
		finalMsg = out.ErrorMsg
		res = Result{
			Data:        out.Payload,
			IsJSON:      out.PayloadIsJson,
			IsTruncated: out.Code == tunnelv1.CodeTruncated,
		}
		return nil
	})
	return res, finalCode, finalMsg
}

// 新版网关给出相对预算，旧网关沿用原绝对时间；能力自身的上限不可放宽。
func requestDeadline(start time.Time, timeout time.Duration, env *tunnelv1.Envelope) time.Time {
	deadline := start.Add(timeout)
	if raw, ok := env.Meta[tunnelv1.MetaKeyTimeoutMs]; ok {
		ms, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || ms <= 0 {
			return start
		}
		if ms < timeout.Milliseconds() {
			return start.Add(time.Duration(ms) * time.Millisecond)
		}
	} else if env.DeadlineUnixMs > 0 && env.DeadlineUnixMs < deadline.UnixMilli() {
		return time.UnixMilli(env.DeadlineUnixMs)
	}
	return deadline
}

type envelopeStreamWriter struct {
	budget    int64
	written   atomic.Int64
	truncated atomic.Bool
	reqID     string
	trace     string
	method    string
	seq       atomic.Uint32
	sendFn    func(*tunnelv1.Envelope) error
	used      atomic.Bool
}

func (w *envelopeStreamWriter) WriteChunk(data []byte) error {
	w.used.Store(true)
	if w.budget > 0 && w.written.Add(int64(len(data))) > w.budget {
		w.truncated.Store(true)
		return NewCodedError(tunnelv1.CodeTruncated, "stream output budget exceeded")
	}
	seq := w.seq.Add(1)
	return w.sendFn(&tunnelv1.Envelope{
		RequestId: w.reqID,
		TraceId:   w.trace,
		Type:      tunnelv1.FrameType_STREAM_DATA,
		Method:    w.method,
		Payload:   data,
		Seq:       seq,
	})
}

// DispatchEnvelope 执行单条下行请求或事件信封，并通过 sendFn 异步回写响应或流式分片。
// 内部强制 recover 任何能力 Handler 的意外 panic，确保单个探针缺陷绝不导致 Agent 主进程崩溃（RFC §7.1）。
func (d *Dispatcher) DispatchEnvelope(
	parentCtx context.Context,
	env *tunnelv1.Envelope,
	sendFn func(*tunnelv1.Envelope) error,
) {
	d.dispatch(parentCtx, env, sendFn, false)
}

// DispatchAsync 在读协程中按收帧顺序登记请求和处理 CANCEL，处理器仍异步执行。
func (d *Dispatcher) DispatchAsync(ctx context.Context, env *tunnelv1.Envelope, send func(*tunnelv1.Envelope) error) {
	d.dispatch(ctx, env, send, true)
}

func (d *Dispatcher) dispatch(ctx context.Context, env *tunnelv1.Envelope, send func(*tunnelv1.Envelope) error, async bool) {
	if env == nil {
		return
	}
	if env.Type == tunnelv1.FrameType_CANCEL {
		d.Cancel(env.RequestId)
		return
	}
	// 构建必须能够关联同步 ACK。事件帧、响应帧不能触发执行。
	if env.Method == tunnelv1.MethodCIBuildStart && (env.Type != tunnelv1.FrameType_REQ || env.RequestId == "") {
		return
	}
	start := time.Now()
	var cancel context.CancelFunc
	if env.RequestId != "" && env.Type == tunnelv1.FrameType_REQ {
		ctx, cancel = context.WithCancel(ctx)
		if _, loaded := d.inFlight.LoadOrStore(env.RequestId, cancel); loaded {
			cancel()
			return
		}
	}
	run := func() {
		if cancel != nil {
			defer cancel()
			defer d.inFlight.Delete(env.RequestId)
		}
		d.execute(ctx, env, send, start)
	}
	if async {
		go run()
	} else {
		run()
	}
}

func (d *Dispatcher) execute(parentCtx context.Context, env *tunnelv1.Envelope, sendFn func(*tunnelv1.Envelope) error, start time.Time) {
	caller := ""
	operator := ""
	if env.Meta != nil {
		caller = env.Meta[tunnelv1.MetaKeyCaller]
		operator = env.Meta[tunnelv1.MetaKeyOperator]
	}

	capEntry, exists := d.registry.lookup(env.Method)
	if !exists {
		if env.Type == tunnelv1.FrameType_REQ {
			resp, _ := tunnelv1.NewJSONResp(
				env, tunnelv1.CodeMethodNotFound, "capability not registered: "+env.Method, nil,
			)
			_ = sendFn(resp)
		}
		d.writeAudit(env, caller, operator, tunnelv1.CodeMethodNotFound, start, 0)
		return
	}

	meta := capEntry.handler.Meta()
	isDiag := strings.HasPrefix(meta.Name, tunnelv1.PrefixDiag)
	if isDiag {
		select {
		case d.diagSem <- struct{}{}:
			defer func() { <-d.diagSem }()
		default:
			if env.Type == tunnelv1.FrameType_REQ {
				resp, _ := tunnelv1.NewJSONResp(
					env, tunnelv1.CodeRateLimited, "host diagnostic concurrency limit (2) reached", nil,
				)
				_ = sendFn(resp)
			}
			d.writeAudit(env, caller, operator, tunnelv1.CodeRateLimited, start, 0)
			return
		}
	}

	select {
	case capEntry.sem <- struct{}{}:
		defer func() { <-capEntry.sem }()
	default:
		if env.Type == tunnelv1.FrameType_REQ {
			resp, _ := tunnelv1.NewJSONResp(
				env, tunnelv1.CodeRateLimited, "capability concurrency limit reached", nil,
			)
			_ = sendFn(resp)
		}
		d.writeAudit(env, caller, operator, tunnelv1.CodeRateLimited, start, 0)
		return
	}

	timeout := meta.MaxTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	deadline := requestDeadline(start, timeout, env)
	if !time.Now().Before(deadline) {
		if env.Type == tunnelv1.FrameType_REQ {
			resp, _ := tunnelv1.NewJSONResp(env, tunnelv1.CodeTimeout, "request already past deadline", nil)
			_ = sendFn(resp)
		}
		d.writeAudit(env, caller, operator, tunnelv1.CodeTimeout, start, 0)
		return
	}

	execCtx, cancel := context.WithDeadline(parentCtx, deadline)
	defer cancel()

	sw := &envelopeStreamWriter{
		reqID:  env.RequestId,
		trace:  env.TraceId,
		method: env.Method,
		sendFn: sendFn,
	}

	if isDiag {
		sw.budget = int64(meta.OutputBudget)
		if sw.budget <= 0 || sw.budget > tunnelv1.HardMaxDiagOutputBytes {
			sw.budget = tunnelv1.HardMaxDiagOutputBytes
		}
	}
	var result Result
	var execErr error
	func() {
		defer func() {
			if r := recover(); r != nil {
				execErr = NewCodedError(tunnelv1.CodeInternalError, fmt.Sprintf("handler panic: %v", r))
			}
		}()
		if execErr = execCtx.Err(); execErr != nil {
			return
		}
		result, execErr = capEntry.handler.Handle(execCtx, Request{
			RequestID: env.RequestId,
			TraceID:   env.TraceId,
			Method:    env.Method,
			Caller:    caller,
			Operator:  operator,
			Params:    env.Payload,
		}, sw)
	}()

	code, errMsg := mapExecError(execCtx, execErr, result.IsTruncated)
	if sw.truncated.Load() {
		code, errMsg = tunnelv1.CodeTruncated, "stream output budget exceeded"
	}
	outBytes := len(result.Data)
	if isDiag && outBytes > tunnelv1.HardMaxDiagOutputBytes {
		// 结构化数据禁止在字节边界截断。分页器遗漏的超限结果仍须能被网关编码。
		if result.IsJSON {
			result.Data = []byte(`{"truncated":true,"message":"diagnostic response exceeds size limit"}`)
		} else {
			result.Data = result.Data[:tunnelv1.HardMaxDiagOutputBytes]
		}
		result.IsTruncated = true
		outBytes = len(result.Data)
		code = tunnelv1.CodeTruncated
	}

	if env.Type == tunnelv1.FrameType_REQ {
		if sw.used.Load() {
			_ = sendFn(&tunnelv1.Envelope{
				RequestId: env.RequestId,
				TraceId:   env.TraceId,
				Type:      tunnelv1.FrameType_STREAM_END,
				Method:    env.Method,
				Code:      code,
				ErrorMsg:  errMsg,
				Seq:       sw.seq.Add(1),
			})
		} else {
			_ = sendFn(&tunnelv1.Envelope{
				RequestId:     env.RequestId,
				TraceId:       env.TraceId,
				Type:          tunnelv1.FrameType_RESP,
				Method:        env.Method,
				PayloadIsJson: result.IsJSON,
				Payload:       result.Data,
				Code:          code,
				ErrorMsg:      errMsg,
			})
		}
	}
	d.writeAudit(env, caller, operator, code, start, outBytes)
}

func mapExecError(ctx context.Context, err error, truncated bool) (int32, string) {
	if err == nil {
		if truncated {
			return tunnelv1.CodeTruncated, ""
		}
		return tunnelv1.CodeOK, ""
	}
	var ce *CodedError
	if errors.As(err, &ce) {
		return ce.Code, ce.Msg
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return tunnelv1.CodeTimeout, "capability execution timed out"
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return tunnelv1.CodeCanceled, "capability execution canceled"
	}
	return tunnelv1.CodeInternalError, err.Error()
}

func (d *Dispatcher) writeAudit(
	env *tunnelv1.Envelope, caller, operator string, code int32, start time.Time, outBytes int,
) {
	if d.auditOut == nil || strings.HasPrefix(env.Method, tunnelv1.PrefixSys) {
		return
	}
	raw, err := json.Marshal(AuditEntry{
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		TraceID:   env.TraceId,
		RequestID: env.RequestId,
		Caller:    caller,
		Operator:  operator,
		Method:    env.Method,
		Code:      code,
		CostMs:    time.Since(start).Milliseconds(),
		OutBytes:  outBytes,
	})
	if err != nil {
		return
	}
	d.auditMu.Lock()
	_, _ = d.auditOut.Write(append(raw, '\n'))
	d.auditMu.Unlock()
}
