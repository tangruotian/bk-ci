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

package session

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

type captureSender struct{ frames chan *tunnelv1.Envelope }

func (s captureSender) Enqueue(e *tunnelv1.Envelope) error { s.frames <- e; return nil }
func (s captureSender) TransportName() string              { return "ws" }
func (s captureSender) Close(string) error                 { return nil }

func TestStreamTruncationAndCloseRace(t *testing.T) {
	for i := 0; i < 100; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		sender := captureSender{make(chan *tunnelv1.Envelope, 2)}
		s := NewSession("p", "a", sender)
		stream, err := s.InvokeStream(ctx, "diag.log", nil, "t", "diag", "", time.Now().Add(time.Minute))
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		req := <-sender.frames
		if req.Meta[tunnelv1.MetaKeyTimeoutMs] == "" {
			cancel()
			t.Fatal("missing relative timeout")
		}
		data := &tunnelv1.Envelope{Type: tunnelv1.FrameType_STREAM_DATA, RequestId: req.RequestId}
		var wg sync.WaitGroup
		if i == 0 {
			for j := 0; j < 100; j++ {
				s.DeliverIncoming(data)
			}
		} else {
			wg.Add(2)
			go func() { defer wg.Done(); s.DeliverIncoming(data) }()
			go func() { defer wg.Done(); s.Close("test") }()
			wg.Wait()
		}
		cancel()
		var end *tunnelv1.Envelope
		for e := range stream {
			end = e
		}
		if i == 0 && (end == nil || end.Code != tunnelv1.CodeTruncated || end.Type != tunnelv1.FrameType_STREAM_END) {
			t.Fatal(end)
		}
	}
}
