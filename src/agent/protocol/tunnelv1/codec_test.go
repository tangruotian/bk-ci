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
	"bytes"
	"testing"
)

// TestEnvelopeMarshalRoundTrip 验证 Envelope 编解码往返一致性、单帧 1MB 硬上限拦截以及双队列优先级判定。
func TestEnvelopeMarshalRoundTrip(t *testing.T) {
	req, err := NewJSONReq("req-1", "trace-1", MethodDiagDockerEnv, map[string]any{
		"checkNetwork": true,
	}, 1765500000000)
	if err != nil {
		t.Fatalf("NewJSONReq failed: %v", err)
	}
	if !IsHighPriorityFrame(req) {
		t.Fatalf("REQ frame must be classified as high priority")
	}

	raw, err := MarshalEnvelope(req)
	if err != nil {
		t.Fatalf("MarshalEnvelope failed: %v", err)
	}
	decoded, err := UnmarshalEnvelope(raw)
	if err != nil {
		t.Fatalf("UnmarshalEnvelope failed: %v", err)
	}
	if decoded.RequestId != "req-1" || decoded.Method != MethodDiagDockerEnv || !decoded.PayloadIsJson {
		t.Fatalf("unexpected decoded envelope: %+v", decoded)
	}

	// 验证流式数据分片被归入低优先级队列，防止阻塞控制帧。
	streamChunk := &Envelope{
		RequestId: "req-stream",
		Type:      FrameType_STREAM_DATA,
		Seq:       1,
		Payload:   []byte("log line"),
	}
	if IsHighPriorityFrame(streamChunk) {
		t.Fatalf("STREAM_DATA must be classified as normal/low priority")
	}
	if IsHighPriorityFrame(&Envelope{Type: FrameType_STREAM_END}) {
		t.Fatal("stream end must not overtake data")
	}

	// 验证超过 1MB 的超大单帧在编码侧被立即拦截。
	oversized := &Envelope{
		RequestId: "req-oversized",
		Type:      FrameType_RESP,
		Payload:   bytes.Repeat([]byte("a"), MaxEnvelopeBytes+1),
	}
	if _, err := MarshalEnvelope(oversized); err == nil {
		t.Fatalf("expected oversized envelope (>1MB) to fail marshaling")
	}
}
