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
	"time"

	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
	"github.com/google/uuid"
)

const snapshotLifetime = 5 * time.Second

// QueueSnapshot 是全量提示，位 1 表示普通任务，位 2 表示 Docker。发布后只读。
type QueueSnapshot struct {
	Version  int64            `json:"version"`
	Targets  map[string]uint8 `json:"targets"`
	received time.Time
}

// QueueStatus 仅暴露本副本调度信号，不包含机器或任务信息。
type QueueStatus struct {
	Version            int64  `json:"version"`
	AgeMs              int64  `json:"ageMs"`
	Fresh              bool   `json:"fresh"`
	ClaimPublishErrors uint64 `json:"claimPublishErrors"`
}

func (m *Manager) QueueStatus() QueueStatus {
	status := QueueStatus{AgeMs: -1, ClaimPublishErrors: m.claimPublishErrors.Load()}
	if q := m.queue.Load(); q != nil {
		age := m.nowFn().Sub(q.received)
		status.Version, status.AgeMs, status.Fresh = q.Version, age.Milliseconds(), age <= snapshotLifetime
	}
	return status
}

func (m *Manager) RecordClaimPublishError() { m.claimPublishErrors.Add(1) }

// 与连接同寿命，由 Session.mu 保护。每种任务最多有一个有效领取凭证。
type buildLane struct {
	waiting bool
	sending bool
	version int64
	offer   *tunnelv1.BuildClaim
}

func (m *Manager) Claims() <-chan *tunnelv1.BuildClaim { return m.claims }

func (m *Manager) ApplySnapshot(q *QueueSnapshot) {
	if q.Version <= 0 || q.Targets == nil {
		return
	}
	old := m.queue.Load()
	if old != nil && q.Version <= old.Version {
		return
	}
	for id, flags := range q.Targets {
		if id == "" || flags < 1 || flags > 3 {
			return
		}
	}
	q.received = m.nowFn()
	if !m.queue.CompareAndSwap(old, q) {
		return
	}
	for id := range q.Targets {
		if s, ok := m.Get(id); ok {
			s.mu.Lock()
			m.matchLocked(s)
			s.mu.Unlock()
		}
	}
}

func (m *Manager) SetWait(s *Session, wait tunnelv1.BuildWait) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, ready := range [2]bool{wait.Normal, wait.Docker} {
		lane := &s.lanes[i]
		if lane.waiting != ready {
			lane.waiting = ready
			lane.offer = nil
			lane.version = 0
		}
	}
	m.matchLocked(s)
}

func (m *Manager) matchLocked(s *Session) {
	q := m.queue.Load()
	if q == nil || s.closed.Load() || !s.registered.Load() || m.nowFn().Sub(q.received) > snapshotLifetime {
		return
	}
	flags := q.Targets[s.AgentID]
	for i := range s.lanes {
		lane := &s.lanes[i]
		if flags&(1<<i) == 0 || !lane.waiting || lane.sending || lane.version == q.Version {
			continue
		}
		// 漏通知时由后续快照重发同一凭证，迟到的回调不能再次消费。
		if lane.offer == nil {
			lane.offer = &tunnelv1.BuildClaim{
				ProjectID: s.ProjectID, AgentID: s.AgentID, SessionID: s.SessionID,
				ClaimID: uuid.NewString(), Docker: i == 1,
			}
		} else {
			// 旧指针仍可能在发布队列中，只允许最新一份发送。
			next := *lane.offer
			lane.offer = &next
		}
		select {
		case m.claims <- lane.offer:
			lane.version = q.Version
		default: // 有界队列满时让下一份快照重新匹配，不阻塞 WS 读协程。
		}
	}
}

func (s *Session) lane(docker bool) *buildLane {
	if docker {
		return &s.lanes[1]
	}
	return &s.lanes[0]
}

// 发布协程可能刚从 MQ 断线中恢复，跳过缓冲区中已经撤销、换连接或过期的匹配。
func (m *Manager) Pending(c *tunnelv1.BuildClaim) bool {
	s, ok := m.Get(c.AgentID)
	if !ok {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	lane := s.lane(c.Docker)
	q := m.queue.Load()
	return lane.offer == c && q != nil && lane.version == q.Version && m.nowFn().Sub(q.received) <= snapshotLifetime
}

func (s *Session) BeginClaim(c *tunnelv1.BuildClaim) bool {
	if c == nil || c.AgentID != s.AgentID || c.ProjectID != s.ProjectID || c.SessionID != s.SessionID || c.ClaimID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	lane := s.lane(c.Docker)
	if s.closed.Load() || !lane.waiting || lane.offer == nil || lane.offer.ClaimID != c.ClaimID {
		return false
	}
	lane.offer = nil
	lane.sending = true
	return true
}

func (m *Manager) FinishClaim(s *Session, docker, accepted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lane := s.lane(docker)
	lane.sending = false
	if accepted {
		// Agent 在 ACK 前刷新 WAIT，尚有余量时无需等下一轮快照。
		lane.version = 0
		m.matchLocked(s)
	}
}
