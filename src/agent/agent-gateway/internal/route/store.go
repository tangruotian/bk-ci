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

package route

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/auth"
)

// ErrStoreUnavailable 表示底层路由存储（Redis）当前不可达，调用方应返回 1503 / OnlineStateUnknown。
var ErrStoreUnavailable = errors.New("route store dependency unavailable")

// ErrRouteLost 表示路由已丢失或被替换，旧会话不能直接覆盖新路由。
var ErrRouteLost = errors.New("route missing or superseded")

// Record 表示单台在线 Agent 在集群路由表中的定位信息。
type Record struct {
	AgentID       string `json:"agentId"`
	ProjectID     string `json:"projectId"`
	PodInstanceID string `json:"podInstanceId"`
	SessionID     string `json:"sessionId"`
	Transport     string `json:"transport"`
	ConnectedAt   int64  `json:"connectedAt"`
}

// Store 管理路由、副本存活租约和令牌吊销。
type Store interface {
	auth.RevocationStore
	RegisterPodLease(ctx context.Context, podID, advertiseAddr string, ttl time.Duration) error
	GetPodAddr(ctx context.Context, podID string) (string, bool, error)
	SaveRoute(ctx context.Context, rec Record, ttl time.Duration) (*Record, error)
	RenewRoute(ctx context.Context, agentID, sessionID string, ttl time.Duration) error
	DeleteRouteCAS(ctx context.Context, agentID, expectedSessionID string) (bool, error)
	GetRoute(ctx context.Context, agentID string) (*Record, string, bool, error)
	BatchGetRoutes(ctx context.Context, agentIDs []string) (map[string]LookupResult, error)
}

// LookupResult 表示批量路由与副本存活联合查询结果。
type LookupResult struct {
	Record   *Record
	PodAddr  string
	PodAlive bool
	Online   bool
}

const (
	keyPrefixRoute = "bkci:agw:route:"
	keyPrefixPod   = "bkci:agw:pod:"
	keyRevokedSet  = "bkci:agw:revoked:"
)

// 续期只修改当前会话的 TTL，避免旧连接覆盖已迁移到其他副本的路由。
var renewRoute = redis.NewScript(`
local val=redis.call('GET',KEYS[1])
if val and cjson.decode(val).sessionId==ARGV[1] then
 return redis.call('PEXPIRE',KEYS[1],ARGV[2])
end
return 0`)

func (s *RedisStore) RenewRoute(ctx context.Context, agentID, sessionID string, ttl time.Duration) error {
	n, err := renewRoute.Run(ctx, s.rdb, []string{keyPrefixRoute + agentID}, sessionID, ttl.Milliseconds()).Int()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrRouteLost
	}
	return nil
}

// 单副本内存路由由连接关闭时移除，无独立过期时间。
func (m *MemoryStore) RenewRoute(_ context.Context, agentID, sessionID string, _ time.Duration) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.down {
		return ErrStoreUnavailable
	}
	if rec, ok := m.routes[agentID]; !ok || rec.SessionID != sessionID {
		return ErrRouteLost
	}
	return nil
}

// luaCASDeleteRoute 仅在当前 Redis 路由记录的 sessionId 与断开会话一致时才执行删除，防止误删新连接路由。
var luaCASDeleteRoute = redis.NewScript(`
local raw = redis.call("GET", KEYS[1])
if not raw then
  return 0
end
local ok, obj = pcall(cjson.decode, raw)
if not ok or obj["sessionId"] ~= ARGV[1] then
  return 0
end
redis.call("DEL", KEYS[1])
return 1
`)

type podAliveCacheEntry struct {
	addr      string
	alive     bool
	expiresAt time.Time
}

// RedisStore 为生产环境基于 Redis 的路由与租约存储，内置 2s 副本存活本地缓存与断连待补写缓冲。
type RedisStore struct {
	rdb          *redis.Client
	podCacheMu   sync.RWMutex
	podCache     map[string]podAliveCacheEntry
	pendingMu    sync.Mutex
	pendingSaves map[string]Record
	// 只有失败的条件删除需要重试。按原会话记录，不能覆盖同机的其他待删项。
	pendingDeletes map[routeSession]struct{}
	fallbackTTL    time.Duration
}

// NewRedisStore 创建 Redis 路由存储实例。
func NewRedisStore(addr, password string, db int, fallbackTTL time.Duration) *RedisStore {
	if fallbackTTL <= 0 {
		fallbackTTL = 7 * 24 * time.Hour
	}
	rdb := redis.NewClient(&redis.Options{
		Addr:                  addr,
		Password:              password,
		DB:                    db,
		ContextTimeoutEnabled: true,
		DialTimeout:           2 * time.Second,
		ReadTimeout:           2 * time.Second,
		WriteTimeout:          2 * time.Second,
	})
	return &RedisStore{
		rdb:          rdb,
		podCache:     make(map[string]podAliveCacheEntry),
		pendingSaves: make(map[string]Record),
		fallbackTTL:  fallbackTTL,
	}
}

// Close 关闭底层 Redis 连接池。
func (s *RedisStore) Close() error {
	return s.rdb.Close()
}

type routeSession struct{ agentID, sessionID string }

// RegisterPodLease 复用租约续期机会，重试断线期间失败的会话清理和路由写入。
func (s *RedisStore) RegisterPodLease(
	ctx context.Context, podID, advertiseAddr string, ttl time.Duration,
) error {
	if err := s.rdb.Set(ctx, keyPrefixPod+podID, advertiseAddr, ttl).Err(); err != nil {
		return ErrStoreUnavailable
	}
	// 补偿限时限量，不能占满下一次副本续租周期。
	retryCtx, cancel := context.WithTimeout(ctx, min(ttl/5, 2*time.Second))
	defer cancel()
	s.flushPendingDeletes(retryCtx)
	s.flushPendingRoutes(retryCtx)
	return nil
}

const maxRouteRetries = 128

func (s *RedisStore) flushPendingDeletes(ctx context.Context) {
	s.pendingMu.Lock()
	batch := make([]routeSession, 0, min(maxRouteRetries, len(s.pendingDeletes)))
	for key := range s.pendingDeletes {
		batch = append(batch, key)
		if len(batch) == maxRouteRetries {
			break
		}
	}
	s.pendingMu.Unlock()
	for _, key := range batch {
		if ctx.Err() != nil {
			return
		}
		if _, err := s.DeleteRouteCAS(ctx, key.agentID, key.sessionID); err != nil {
			return
		}
		s.pendingMu.Lock()
		delete(s.pendingDeletes, key)
		s.pendingMu.Unlock()
	}
}

// 断连期间积压的连接只能接管比自己更旧的路由，不能覆盖恢复后已注册的新会话。
var recoverRoute = redis.NewScript(`
local old=redis.call("GET",KEYS[1])
if old then
 local rec=cjson.decode(old)
 if rec.sessionId~=ARGV[1] and tonumber(rec.connectedAt)>=tonumber(ARGV[2]) then return 0 end
end
redis.call("SET",KEYS[1],ARGV[3],"PX",ARGV[4])
return 1`)

func (s *RedisStore) flushPendingRoutes(ctx context.Context) {
	s.pendingMu.Lock()
	batch := make([]Record, 0, min(maxRouteRetries, len(s.pendingSaves)))
	for _, rec := range s.pendingSaves {
		batch = append(batch, rec)
		if len(batch) == maxRouteRetries {
			break
		}
	}
	s.pendingMu.Unlock()
	for _, rec := range batch {
		if ctx.Err() != nil {
			return
		}
		raw, _ := json.Marshal(rec)
		if err := recoverRoute.Run(
			ctx, s.rdb, []string{keyPrefixRoute + rec.AgentID}, rec.SessionID,
			rec.ConnectedAt, raw, s.fallbackTTL.Milliseconds(),
		).Err(); err != nil {
			return
		}
		s.pendingMu.Lock()
		current, ok := s.pendingSaves[rec.AgentID]
		if ok && current.SessionID == rec.SessionID {
			delete(s.pendingSaves, rec.AgentID)
		}
		s.pendingMu.Unlock()
		// 补写时连接已断开：仅清理自己的路由，不影响刚接管的副本。
		if !ok || current.SessionID != rec.SessionID {
			_, _ = s.DeleteRouteCAS(ctx, rec.AgentID, rec.SessionID)
		}
	}
}

func (s *RedisStore) GetPodAddr(ctx context.Context, podID string) (string, bool, error) {
	now := time.Now()
	s.podCacheMu.RLock()
	cached, ok := s.podCache[podID]
	s.podCacheMu.RUnlock()
	if ok && now.Before(cached.expiresAt) {
		return cached.addr, cached.alive, nil
	}

	val, err := s.rdb.Get(ctx, keyPrefixPod+podID).Result()
	if errors.Is(err, redis.Nil) {
		s.cachePod(podID, "", false, now)
		return "", false, nil
	}
	if err != nil {
		return "", false, ErrStoreUnavailable
	}
	s.cachePod(podID, val, true, now)
	return val, true, nil
}

func (s *RedisStore) cachePod(podID, addr string, alive bool, now time.Time) {
	s.podCacheMu.Lock()
	s.podCache[podID] = podAliveCacheEntry{
		addr:      addr,
		alive:     alive,
		expiresAt: now.Add(2 * time.Second),
	}
	s.podCacheMu.Unlock()
}

var saveRoute = redis.NewScript(`
local old=redis.call("GET",KEYS[1])
redis.call("SET",KEYS[1],ARGV[1],"PX",ARGV[2])
return old or ""`)

// SaveRoute 写入或覆盖 Agent 路由并返回覆盖前的旧记录（供跨副本通知踢掉旧连接）。
// 若 Redis 当前不可用，将路由暂存内存队列待副本续期成功时补写，不中断已建立的长连接。
func (s *RedisStore) SaveRoute(ctx context.Context, rec Record, ttl time.Duration) (*Record, error) {
	if ttl <= 0 {
		ttl = s.fallbackTTL
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	// 同步写入 TTL，避免 GETSET 成功但续期前故障导致路由永久残留。
	prevRaw, getErr := saveRoute.Run(ctx, s.rdb, []string{keyPrefixRoute + rec.AgentID}, raw, ttl.Milliseconds()).Text()
	if getErr != nil && !errors.Is(getErr, redis.Nil) {
		s.pendingMu.Lock()
		if pending, ok := s.pendingSaves[rec.AgentID]; !ok || pending.ConnectedAt <= rec.ConnectedAt {
			s.pendingSaves[rec.AgentID] = rec
		}
		s.pendingMu.Unlock()
		return nil, ErrStoreUnavailable
	}
	s.pendingMu.Lock()
	if pending, ok := s.pendingSaves[rec.AgentID]; ok && pending.ConnectedAt <= rec.ConnectedAt {
		delete(s.pendingSaves, rec.AgentID)
	}
	s.pendingMu.Unlock()
	if errors.Is(getErr, redis.Nil) || prevRaw == "" {
		return nil, nil
	}
	var prev Record
	if err := json.Unmarshal([]byte(prevRaw), &prev); err != nil {
		return nil, nil
	}
	return &prev, nil
}

// DeleteRouteCAS 使用 Lua 脚本原子校验 sessionId 匹配后删除路由。
func (s *RedisStore) DeleteRouteCAS(ctx context.Context, agentID, expectedSessionID string) (bool, error) {
	s.pendingMu.Lock()
	if pending, ok := s.pendingSaves[agentID]; ok && pending.SessionID == expectedSessionID {
		delete(s.pendingSaves, agentID)
	}
	s.pendingMu.Unlock()

	res, err := luaCASDeleteRoute.Run(ctx, s.rdb, []string{keyPrefixRoute + agentID}, expectedSessionID).Int()
	if err != nil {
		s.pendingMu.Lock()
		if s.pendingDeletes == nil {
			s.pendingDeletes = make(map[routeSession]struct{})
		}
		s.pendingDeletes[routeSession{agentID, expectedSessionID}] = struct{}{}
		s.pendingMu.Unlock()
		return false, ErrStoreUnavailable
	}
	return res == 1, nil
}

// GetRoute 查询单台 Agent 的路由及对应副本是否存活。
func (s *RedisStore) GetRoute(ctx context.Context, agentID string) (*Record, string, bool, error) {
	raw, err := s.rdb.Get(ctx, keyPrefixRoute+agentID).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, "", false, nil
	}
	if err != nil {
		return nil, "", false, ErrStoreUnavailable
	}
	var rec Record
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, "", false, nil
	}
	addr, alive, err := s.GetPodAddr(ctx, rec.PodInstanceID)
	if err != nil {
		return &rec, "", false, err
	}
	if !alive {
		return &rec, "", false, nil
	}
	return &rec, addr, true, nil
}

// BatchGetRoutes 批量查询多台 Agent 的路由与副本存活状态，供 online:batch 高效使用。
func (s *RedisStore) BatchGetRoutes(
	ctx context.Context, agentIDs []string,
) (map[string]LookupResult, error) {
	out := make(map[string]LookupResult, len(agentIDs))
	if len(agentIDs) == 0 {
		return out, nil
	}
	keys := make([]string, len(agentIDs))
	for i, id := range agentIDs {
		keys[i] = keyPrefixRoute + id
	}
	vals, err := s.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, ErrStoreUnavailable
	}
	// 一批路由最多再做一次租约查询，避免离线风暴下按副本串行等待。
	podIndex := make(map[string]int)
	pods := make([]string, 0)
	for i, id := range agentIDs {
		if vals[i] == nil {
			out[id] = LookupResult{}
			continue
		}
		str, ok := vals[i].(string)
		var rec Record
		if !ok || json.Unmarshal([]byte(str), &rec) != nil || rec.PodInstanceID == "" {
			// 未知路由不能作为离线证据。
			continue
		}
		if _, ok := podIndex[rec.PodInstanceID]; !ok {
			podIndex[rec.PodInstanceID] = len(pods)
			pods = append(pods, keyPrefixPod+rec.PodInstanceID)
		}
		out[id] = LookupResult{Record: &rec}
	}
	if len(pods) == 0 {
		return out, nil
	}
	leases, err := s.rdb.MGet(ctx, pods...).Result()
	if err != nil {
		return nil, ErrStoreUnavailable
	}
	for id, item := range out {
		if item.Record == nil {
			continue
		}
		item.PodAddr, item.PodAlive = leases[podIndex[item.Record.PodInstanceID]].(string)
		item.Online = item.PodAlive
		out[id] = item
	}
	return out, nil
}

// IsRevoked 检查 Agent Token 是否处于吊销期。
func (s *RedisStore) IsRevoked(ctx context.Context, agentID string) (bool, error) {
	n, err := s.rdb.Exists(ctx, keyRevokedSet+agentID).Result()
	if err != nil {
		return false, ErrStoreUnavailable
	}
	return n > 0, nil
}

// RevokeAgent 将指定 Agent 加入 Token 吊销表。
func (s *RedisStore) RevokeAgent(ctx context.Context, agentID string, ttl time.Duration) error {
	err := s.rdb.Set(ctx, keyRevokedSet+agentID, "1", ttl).Err()
	if err != nil {
		return ErrStoreUnavailable
	}
	return nil
}

// MemoryStore 为单机开发与多副本集成测试提供的纯内存 Store 实现，可主动注入故障模拟 Redis 宕机。
type MemoryStore struct {
	mu      sync.RWMutex
	down    bool
	pods    map[string]podAliveCacheEntry
	routes  map[string]Record
	revoked map[string]time.Time
}

// NewMemoryStore 创建内存路由与鉴权缓存实例。
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		pods:    make(map[string]podAliveCacheEntry),
		routes:  make(map[string]Record),
		revoked: make(map[string]time.Time),
	}
}

// SetDown 用于混沌测试中模拟 Redis 不可用与恢复。
func (m *MemoryStore) SetDown(down bool) {
	m.mu.Lock()
	m.down = down
	m.mu.Unlock()
}

func (m *MemoryStore) RegisterPodLease(
	_ context.Context, podID, advertiseAddr string, ttl time.Duration,
) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down {
		return ErrStoreUnavailable
	}
	m.pods[podID] = podAliveCacheEntry{
		addr:      advertiseAddr,
		alive:     true,
		expiresAt: time.Now().Add(ttl),
	}
	return nil
}

func (m *MemoryStore) GetPodAddr(_ context.Context, podID string) (string, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.down {
		return "", false, ErrStoreUnavailable
	}
	p, ok := m.pods[podID]
	if !ok || time.Now().After(p.expiresAt) {
		return "", false, nil
	}
	return p.addr, true, nil
}

func (m *MemoryStore) SaveRoute(_ context.Context, rec Record, _ time.Duration) (*Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down {
		return nil, ErrStoreUnavailable
	}
	var prevPtr *Record
	if prev, ok := m.routes[rec.AgentID]; ok {
		cp := prev
		prevPtr = &cp
	}
	m.routes[rec.AgentID] = rec
	return prevPtr, nil
}

func (m *MemoryStore) DeleteRouteCAS(_ context.Context, agentID, expectedSessionID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down {
		return false, ErrStoreUnavailable
	}
	cur, ok := m.routes[agentID]
	if !ok || cur.SessionID != expectedSessionID {
		return false, nil
	}
	delete(m.routes, agentID)
	return true, nil
}

func (m *MemoryStore) GetRoute(ctx context.Context, agentID string) (*Record, string, bool, error) {
	m.mu.RLock()
	if m.down {
		m.mu.RUnlock()
		return nil, "", false, ErrStoreUnavailable
	}
	rec, ok := m.routes[agentID]
	m.mu.RUnlock()
	if !ok {
		return nil, "", false, nil
	}
	cp := rec
	addr, alive, err := m.GetPodAddr(ctx, rec.PodInstanceID)
	if err != nil {
		return &cp, "", false, err
	}
	if !alive {
		return &cp, "", false, nil
	}
	return &cp, addr, true, nil
}

func (m *MemoryStore) BatchGetRoutes(
	ctx context.Context, agentIDs []string,
) (map[string]LookupResult, error) {
	out := make(map[string]LookupResult, len(agentIDs))
	for _, id := range agentIDs {
		rec, addr, online, err := m.GetRoute(ctx, id)
		if err != nil {
			return nil, err
		}
		out[id] = LookupResult{
			Record:   rec,
			PodAddr:  addr,
			PodAlive: online,
			Online:   online,
		}
	}
	return out, nil
}

func (m *MemoryStore) IsRevoked(_ context.Context, agentID string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.down {
		return false, ErrStoreUnavailable
	}
	exp, ok := m.revoked[agentID]
	if !ok {
		return false, nil
	}
	return time.Now().Before(exp), nil
}

func (m *MemoryStore) RevokeAgent(_ context.Context, agentID string, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down {
		return ErrStoreUnavailable
	}
	m.revoked[agentID] = time.Now().Add(ttl)
	return nil
}
