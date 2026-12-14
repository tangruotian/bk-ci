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

package tunnelv1

import (
	"encoding/json"
	"fmt"

	"google.golang.org/protobuf/proto"
)

// MarshalEnvelope 将 Envelope 序列化为二进制帧，并在发送侧强制校验 1MB 单帧硬上限。
// 若编码体积超出 MaxEnvelopeBytes，调用方应改用 STREAM_DATA 分片发送。
func MarshalEnvelope(env *Envelope) ([]byte, error) {
	if env == nil {
		return nil, fmt.Errorf("envelope is nil")
	}
	raw, err := proto.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("marshal envelope failed: %w", err)
	}
	if len(raw) > MaxEnvelopeBytes {
		return nil, fmt.Errorf(
			"envelope size %d exceeds max limit %d", len(raw), MaxEnvelopeBytes,
		)
	}
	return raw, nil
}

// UnmarshalEnvelope 从二进制帧反序列化 Envelope，并在接收侧校验帧大小上限以防御畸形大包。
func UnmarshalEnvelope(raw []byte) (*Envelope, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("empty envelope bytes")
	}
	if len(raw) > MaxEnvelopeBytes {
		return nil, fmt.Errorf(
			"incoming envelope size %d exceeds max limit %d", len(raw), MaxEnvelopeBytes,
		)
	}
	env := &Envelope{}
	if err := proto.Unmarshal(raw, env); err != nil {
		return nil, fmt.Errorf("unmarshal envelope failed: %w", err)
	}
	return env, nil
}

// IsHighPriorityFrame 判断帧是否应进入单写协程的高优先级发送队列。
// 控制请求、同步 RPC 响应、取消指令与摘流通知走高优队列，流式分片和结束帧（STREAM_DATA / STREAM_END）走普通队列，
// 防止大块日志分片挤占构建派发或 CANCEL 指令的发送带宽。
func IsHighPriorityFrame(env *Envelope) bool {
	if env == nil {
		return false
	}
	switch env.Type {
	case FrameType_STREAM_DATA, FrameType_STREAM_END:
		return false
	default:
		return true
	}
}

// NewJSONReq 构造携带 JSON payload 的请求帧。
func NewJSONReq(reqID, traceID, method string, body any, deadlineMs int64) (*Envelope, error) {
	var raw []byte
	if body != nil {
		switch v := body.(type) {
		case []byte:
			raw = v
		case json.RawMessage:
			raw = v
		default:
			b, err := json.Marshal(body)
			if err != nil {
				return nil, fmt.Errorf("marshal json req payload failed: %w", err)
			}
			raw = b
		}
	}
	return &Envelope{
		RequestId:      reqID,
		TraceId:        traceID,
		Type:           FrameType_REQ,
		Method:         method,
		PayloadIsJson:  true,
		Payload:        raw,
		DeadlineUnixMs: deadlineMs,
	}, nil
}

// NewJSONResp 构造对应请求帧的 JSON 响应帧。
func NewJSONResp(req *Envelope, code int32, errMsg string, body any) (*Envelope, error) {
	var raw []byte
	if body != nil {
		switch v := body.(type) {
		case []byte:
			raw = v
		case json.RawMessage:
			raw = v
		default:
			b, err := json.Marshal(body)
			if err != nil {
				return nil, fmt.Errorf("marshal json resp payload failed: %w", err)
			}
			raw = b
		}
	}
	var reqID, traceID, method string
	if req != nil {
		reqID = req.RequestId
		traceID = req.TraceId
		method = req.Method
	}
	return &Envelope{
		RequestId:     reqID,
		TraceId:       traceID,
		Type:          FrameType_RESP,
		Method:        method,
		PayloadIsJson: len(raw) > 0,
		Payload:       raw,
		Code:          code,
		ErrorMsg:      errMsg,
	}, nil
}

// NewProtoResp 构造携带 Protobuf payload 的响应帧（如 RegisterAck、BuildStartAck）。
func NewProtoResp(req *Envelope, code int32, errMsg string, msg proto.Message) (*Envelope, error) {
	var raw []byte
	if msg != nil {
		b, err := proto.Marshal(msg)
		if err != nil {
			return nil, fmt.Errorf("marshal proto resp payload failed: %w", err)
		}
		raw = b
	}
	var reqID, traceID, method string
	if req != nil {
		reqID = req.RequestId
		traceID = req.TraceId
		method = req.Method
	}
	return &Envelope{
		RequestId:     reqID,
		TraceId:       traceID,
		Type:          FrameType_RESP,
		Method:        method,
		PayloadIsJson: false,
		Payload:       raw,
		Code:          code,
		ErrorMsg:      errMsg,
	}, nil
}
