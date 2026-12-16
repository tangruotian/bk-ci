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
	"sync"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

type fpKickState struct {
	lastFingerprint string
	conflictTimes   []time.Time
}

// Manager 维护本网关副本上的全部活跃会话（agentId -> *Session）以及重复安装指纹互踢检测器。
// 并发规则：sessions 与 fpTracker 分别由各自的读写锁保护；Replace 会锁外关闭被替换的旧会话以避免死锁。
type Manager struct {
	queue              atomic.Pointer[QueueSnapshot]
	claimPublishErrors atomic.Uint64
	claims             chan *tunnelv1.BuildClaim
	mu                 sync.RWMutex
	sessions           map[string]*Session
	fpMu               sync.Mutex
	fpTracker          map[string]*fpKickState
	nowFn              func() time.Time
}

// NewManager 创建本副本会话管理器。
func NewManager() *Manager {
	return &Manager{
		// 5 万连接，每台最多各有一个普通和 Docker 领取意向。只预留指针。
		claims:    make(chan *tunnelv1.BuildClaim, 2*50000),
		sessions:  make(map[string]*Session),
		fpTracker: make(map[string]*fpKickState),
		nowFn:     time.Now,
	}
}

// CheckFingerprintConflict 只统计本副本的指纹变更。跨副本重复安装由安装侧预防，冲突时人工核对身份（R04）。
// 若同一 agentId 在 10 分钟窗口内出现不同机器指纹交替重连超过 3 次，返回 true 拒绝后来者（错误码 1012）。
func (m *Manager) CheckFingerprintConflict(agentID, newFP string) bool {
	if newFP == "" {
		return false
	}
	now := m.nowFn()
	cutoff := now.Add(-10 * time.Minute)

	m.fpMu.Lock()
	defer m.fpMu.Unlock()

	st, ok := m.fpTracker[agentID]
	if !ok {
		m.fpTracker[agentID] = &fpKickState{lastFingerprint: newFP}
		return false
	}

	// 清理滑出 10 分钟窗口的旧冲突时间戳
	valid := st.conflictTimes[:0]
	for _, ts := range st.conflictTimes {
		if ts.After(cutoff) {
			valid = append(valid, ts)
		}
	}
	st.conflictTimes = valid

	if st.lastFingerprint != "" && st.lastFingerprint != newFP {
		if len(st.conflictTimes) >= 3 {
			// 已超过 3 次互踢，拒绝新指纹覆盖，保护当前在线机器不被挤掉。
			return true
		}
		st.conflictTimes = append(st.conflictTimes, now)
	}
	st.lastFingerprint = newFP
	return false
}

// Replace 注册新会话并返回本副本同 agentId 的旧会话（若存在则自动关闭旧会话）。
func (m *Manager) Replace(sess *Session) *Session {
	m.mu.Lock()
	old := m.sessions[sess.AgentID]
	m.sessions[sess.AgentID] = sess
	m.mu.Unlock()

	if old != nil && old.SessionID != sess.SessionID {
		old.Close("superseded by new connection")
	}
	return old
}

// RemoveCAS 仅当本副本当前持有的会话 ID 与断开连接一致时才移除，防止旧连接清理时误删刚建好的新连接。
func (m *Manager) RemoveCAS(agentID, sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.sessions[agentID]
	if !ok || cur.SessionID != sessionID {
		return false
	}
	delete(m.sessions, agentID)
	return true
}

// Get 按 agentId 查找本副本上的活跃会话。
func (m *Manager) Get(agentID string) (*Session, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[agentID]
	return s, ok
}

// Count 返回当前本副本托管的在线会话总数。
func (m *Manager) Count() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.sessions)
}

// Snapshot 返回全部当前活跃会话的快照切片，用于分批 GOAWAY 优雅摘流。
func (m *Manager) Snapshot() []*Session {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		out = append(out, s)
	}
	return out
}
