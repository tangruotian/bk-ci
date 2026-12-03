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

package events

import (
	"context"
	"errors"
	"testing"
	"time"
)

type recoveringSink struct{ attempts int }

func (s *recoveringSink) PublishBatch(_ context.Context, batch []Message) error {
	s.attempts++
	if s.attempts == 1 {
		return errors.New("broker unavailable")
	}
	return nil
}
func (s *recoveringSink) Close() error { return nil }

// 第一次投递失败时不能确认，成功重投后也只能确认一次。
func TestStateConfirmationWaitsForBroker(t *testing.T) {
	s := &recoveringSink{}
	p := NewPublisher(s, nil, time.Minute, time.Hour)
	defer p.Close()
	confirmed := 0
	p.EnqueueReport(EventAgentState, "p", "a", "s", "owner", []byte("{}"), func() { confirmed++ })
	for i, want := range []int{0, 1, 1} {
		p.FlushOnce(context.Background())
		if confirmed != want {
			t.Fatalf("flush %d: got %d acknowledgements, want %d", i, confirmed, want)
		}
	}
}
