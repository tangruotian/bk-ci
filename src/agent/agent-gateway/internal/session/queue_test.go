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
	"fmt"
	"testing"
	"time"

	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

func TestSnapshotAndWait(t *testing.T) {
	m := NewManager()
	now := time.Now()
	m.nowFn = func() time.Time { return now }
	s := NewSession("owner", "agent", nil)
	s.MarkRegistered(nil)
	m.Replace(s)
	both := tunnelv1.BuildWait{Normal: true, Docker: true}
	apply := func(v int64, flags uint8) {
		m.ApplySnapshot(&QueueSnapshot{Version: v, Targets: map[string]uint8{"agent": flags, "other": 3}})
	}
	take := func(docker bool) tunnelv1.BuildClaim {
		t.Helper()
		select {
		case c := <-m.Claims():
			if c.Docker != docker || c.ProjectID != "owner" || c.SessionID != s.SessionID {
				t.Fatalf("unexpected claim %+v", c)
			}
			if !m.Pending(c) {
				t.Fatal("claim not valid for publish")
			}
			return *c
		default:
			t.Fatal("missing claim")
		}
		return tunnelv1.BuildClaim{}
	}
	quiet := func() {
		t.Helper()
		if len(m.Claims()) != 0 {
			t.Fatalf("unexpected claim %+v", <-m.Claims())
		}
	}
	m.SetWait(s, both)
	quiet()
	apply(1, 1)
	first := take(false)
	m.SetWait(s, both)
	apply(1, 3)
	quiet()
	apply(2, 3)
	again, docker := take(false), take(true)
	if again != first || !s.BeginClaim(&first) || s.BeginClaim(&again) || !s.BeginClaim(&docker) {
		t.Fatal("duplicate claim")
	}
	apply(3, 3)
	quiet()
	m.SetWait(s, tunnelv1.BuildWait{Docker: true})
	m.FinishClaim(s, false, true)
	m.FinishClaim(s, true, true)
	next := take(true)
	if next == docker {
		t.Fatal("accepted claim reused")
	}
	m.SetWait(s, tunnelv1.BuildWait{})
	if s.BeginClaim(&next) {
		t.Fatal("withdrawn claim accepted")
	}
	apply(4, 3)
	quiet()
	m.SetWait(s, tunnelv1.BuildWait{Normal: true})
	released := take(false)
	if !s.BeginClaim(&released) {
		t.Fatal("slot release lost")
	}
	m.FinishClaim(s, false, false)
	quiet()
	m.ApplySnapshot(&QueueSnapshot{Version: 5, Targets: map[string]uint8{}})
	apply(4, 3)
	m.SetWait(s, both)
	quiet()
	apply(6, 0)
	m.ApplySnapshot(&QueueSnapshot{Version: 7})
	apply(6, 1)
	old := take(false)
	newSession := NewSession("owner", "agent", nil)
	newSession.MarkRegistered(nil)
	if newSession.BeginClaim(&old) {
		t.Fatal("stale session")
	}
	now = now.Add(6 * time.Second)
	if status := m.QueueStatus(); status.Fresh || status.AgeMs != 6000 {
		t.Fatal(status)
	}
	m.SetWait(s, tunnelv1.BuildWait{})
	m.SetWait(s, both)
	quiet()
}

func TestSimultaneousWaits(t *testing.T) {
	m := NewManager()
	targets := make(map[string]uint8)
	for i := 0; i < 10000; i++ {
		id := fmt.Sprintf("%08d", i)
		s := NewSession("p", id, nil)
		s.MarkRegistered(nil)
		m.Replace(s)
		targets[id] = 3
		m.SetWait(s, tunnelv1.BuildWait{Normal: true, Docker: true})
	}
	m.ApplySnapshot(&QueueSnapshot{Version: 1, Targets: targets})
	if len(m.Claims()) != 2*len(targets) {
		t.Fatalf("matched %d", len(m.Claims()))
	}
	m.ApplySnapshot(&QueueSnapshot{Version: 2, Targets: targets})
	if m.Pending(<-m.Claims()) {
		t.Fatal("reconnect should discard old buffered matches")
	}
	m.ApplySnapshot(&QueueSnapshot{Version: 3, Targets: map[string]uint8{}})
	if m.Pending(<-m.Claims()) {
		t.Fatal("stale claim in broker buffer")
	}
}

func BenchmarkBusyQueue(b *testing.B) {
	m := NewManager()
	targets := make(map[string]uint8)
	for i := 0; i < 50000; i++ {
		id := fmt.Sprintf("%08d", i)
		s := NewSession("p", id, nil)
		s.MarkRegistered(nil)
		m.Replace(s)
		if i < 10000 {
			targets[id] = 3
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.ApplySnapshot(&QueueSnapshot{Version: int64(i + 1), Targets: targets})
	}
	if len(m.Claims()) != 0 {
		b.Fatal("busy agents triggered work")
	}
}
