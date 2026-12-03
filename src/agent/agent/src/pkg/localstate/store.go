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

package localstate

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/shirou/gopsutil/v4/process"
	bolt "go.etcd.io/bbolt"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/api"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

// 本地发件箱允许写入的离散控制事件类型白名单（对应 RFC §7.1，正常构建完工与日志由 Worker 直连后台）。
const (
	OutboxPipelineRetry    = "pipeline_finish_retry"
	OutboxFinishRetry      = "worker_finish_retry"
	OutboxBuildStartFailed = "build_start_failed"
	OutboxExitError        = "exit_error"
	OutboxUpgradeFinished  = "upgrade_finished"
	OutboxPipelineResult   = "pipeline_result"

	maxOutboxBytes = 10 << 20           // 10MB 发件箱总体积上限
	maxOutboxAge   = 7 * 24 * time.Hour // 7 天过期上限
)

var (
	bucketAccepted = []byte("accepted")
	bucketLKG      = []byte("lkg")
	bucketOutbox   = []byte("outbox")
	keyLKGConfig   = []byte("agent_config_v2")
)

var allowedOutboxTypes = map[string]bool{
	OutboxBuildStartFailed: true,
	OutboxFinishRetry:      true,
	OutboxPipelineRetry:    true,
	OutboxExitError:        true,
	OutboxUpgradeFinished:  true,
	OutboxPipelineResult:   true,
}

// Store 封装基于 bbolt 的端侧本地状态库，承载两部分静态稳定性职责：
// 1. 最后一次正确配置（LKG）：使 Agent 启动时可立即加载缓存的环境变量与并发配置，彻底摆脱对后台在线的启动依赖；
// 2. 离散状态发件箱（Outbox）：断连期间将关键失败/升级/管道结果先落本地，重连后按幂等键可靠补发。
type Store struct {
	db       *bolt.DB
	instance uuid.UUID
	nowFn    func() time.Time
}

type outboxRecord struct {
	Seq     uint64                      `json:"seq"`
	Size    int                         `json:"size"`
	Payload tunnelv1.StateReportPayload `json:"payload"`
}

// Open 打开或创建位于 workDir/runtime/localstate.db 的本地持久化状态库。
func Open(workDir string) (*Store, error) {
	runtimeDir := filepath.Join(workDir, "runtime")
	if err := os.MkdirAll(runtimeDir, 0700); err != nil {
		return nil, fmt.Errorf("create runtime dir failed: %w", err)
	}
	dbPath := filepath.Join(runtimeDir, "localstate.db")
	db, err := bolt.Open(dbPath, 0600, &bolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("open bbolt localstate failed: %w", err)
	}
	err = db.Update(func(tx *bolt.Tx) error {
		if _, bErr := tx.CreateBucketIfNotExists(bucketLKG); bErr != nil {
			return bErr
		}
		if _, err := tx.CreateBucketIfNotExists(bucketAccepted); err != nil {
			return err
		}
		_, bErr := tx.CreateBucketIfNotExists(bucketOutbox)
		return bErr
	})
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db, nowFn: time.Now, instance: uuid.New()}, nil
}

// Close 安全刷盘并关闭底层 bbolt 文件锁。
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// SaveLKG 原子保存最新收到的服务端配置快照（RegisterAck 或 sys.config_update）。
func (s *Store) SaveLKG(cfg tunnelv1.ConfigUpdatePayload) error {
	if s == nil || s.db == nil {
		return nil
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketLKG).Put(keyLKGConfig, raw)
	})
}

// LoadLKG 在 Agent 进程启动阶段读取上次持久化的正确配置；若尚无记录则返回 ok=false。
func (s *Store) LoadLKG() (tunnelv1.ConfigUpdatePayload, bool, error) {
	var out tunnelv1.ConfigUpdatePayload
	if s == nil || s.db == nil {
		return out, false, nil
	}
	var raw []byte
	err := s.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket(bucketLKG).Get(keyLKGConfig)
		if len(v) > 0 {
			raw = make([]byte, len(v))
			copy(raw, v)
		}
		return nil
	})
	if err != nil || len(raw) == 0 {
		return out, false, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, false, err
	}
	return out, true, nil
}

// EnqueueOutbox 将白名单内的离散状态事件按幂等键写入本地发件箱，并自动裁剪超期（>7d）或超量（>10MB）记录。
// 淘汰策略：优先保留 build_start_failed 与 exit_error 类高优故障证据，优先淘汰普通状态事件。
func (s *Store) EnqueueOutbox(ev tunnelv1.StateReportPayload) error {
	if s == nil || s.db == nil {
		return nil
	}
	if !allowedOutboxTypes[ev.EventType] {
		return fmt.Errorf("event type %q not permitted in localstate outbox", ev.EventType)
	}
	if ev.IdempotencyKey == "" {
		return fmt.Errorf("outbox event requires non-empty idempotencyKey")
	}
	now := s.nowFn()
	if ev.OccurredUnixMs <= 0 {
		ev.OccurredUnixMs = now.UnixMilli()
	}

	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketOutbox)
		// 相同幂等键已存在时直接跳过，避免重复积压
		if b.Get([]byte(ev.IdempotencyKey)) != nil {
			return nil
		}
		seq, err := b.NextSequence()
		if err != nil {
			return err
		}
		rec := outboxRecord{
			Seq:     seq,
			Payload: ev,
		}
		encoded, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		rec.Size = len(encoded)
		encoded, err = json.Marshal(rec)
		if err != nil {
			return err
		}
		if err := b.Put([]byte(ev.IdempotencyKey), encoded); err != nil {
			return err
		}
		return pruneOutboxLocked(b, now)
	})
}

// ListPendingOutbox 按写入顺序读取最多 limit 条待补发事件。
func (s *Store) ListPendingOutbox(limit int) ([]tunnelv1.StateReportPayload, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 100
	}
	var records []outboxRecord
	cutoff := s.nowFn().Add(-maxOutboxAge).UnixMilli()
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketOutbox)
		return b.ForEach(func(_, v []byte) error {
			var rec outboxRecord
			if json.Unmarshal(v, &rec) == nil && rec.Payload.OccurredUnixMs >= cutoff {
				records = append(records, rec)
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(records, func(i, j int) bool {
		return records[i].Seq < records[j].Seq
	})
	if len(records) > limit {
		records = records[:limit]
	}
	out := make([]tunnelv1.StateReportPayload, len(records))
	for i, r := range records {
		out[i] = r.Payload
	}
	return out, nil
}

// AckOutbox 在事件通过长连接成功投递后按幂等键删除本地发件箱记录。
func (s *Store) AckOutbox(idempotencyKey string) error {
	if s == nil || s.db == nil || idempotencyKey == "" {
		return nil
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketOutbox).Delete([]byte(idempotencyKey))
	})
}

func pruneOutboxLocked(b *bolt.Bucket, now time.Time) error {
	cutoffMs := now.Add(-maxOutboxAge).UnixMilli()
	type itemMeta struct {
		key      []byte
		seq      uint64
		size     int
		critical bool
	}
	var items []itemMeta
	totalBytes := 0

	c := b.Cursor()
	for k, v := c.First(); k != nil; k, v = c.Next() {
		var rec outboxRecord
		if err := json.Unmarshal(v, &rec); err != nil || rec.Payload.OccurredUnixMs < cutoffMs {
			_ = b.Delete(k)
			continue
		}
		keyCopy := make([]byte, len(k))
		copy(keyCopy, k)
		crit := rec.Payload.EventType == OutboxPipelineRetry ||
			rec.Payload.EventType == OutboxFinishRetry ||
			rec.Payload.EventType == OutboxBuildStartFailed ||
			rec.Payload.EventType == OutboxExitError
		items = append(items, itemMeta{
			key:      keyCopy,
			seq:      rec.Seq,
			size:     len(v),
			critical: crit,
		})
		totalBytes += len(v)
	}
	if totalBytes <= maxOutboxBytes {
		return nil
	}

	// 先淘汰非关键状态事件（按最旧优先），仍超限时再按最旧淘汰关键事件
	sort.Slice(items, func(i, j int) bool {
		if items[i].critical != items[j].critical {
			return !items[i].critical
		}
		return items[i].seq < items[j].seq
	})
	for _, it := range items {
		if totalBytes <= maxOutboxBytes {
			break
		}
		if err := b.Delete(it.key); err == nil {
			totalBytes -= it.size
		}
	}
	return nil
}

// 旧版和完工记录只包含 8 字节过期时间。在途记录在其后追加本次 Agent 实例 ID
// 和可选的 Worker 身份。90 天仅限制孤立记录占用的空间，不作为进程存活证据。
const (
	expirySize        = 8
	runningHeaderSize = expirySize + 16
	FinishedBuildTTL  = 15 * time.Minute
)

type WorkerIdentity struct {
	Build       api.ThirdPartyBuildInfo
	PID         int32
	CreatedAt   int64
	ContainerID string
}

// Accepted 用于完工窗口和当前实例的预占。跨实例的在途任务还需要由调用方核验。
func (s *Store) Accepted(key string) (bool, error) {
	accepted, _, err := s.BuildAcceptance(key)
	return accepted, err
}

// BuildAcceptance 返回已确认的受理状态，或需要核验的旧进程 Worker。
// 进程及容器查询必须在 bbolt 事务外进行。
func (s *Store) BuildAcceptance(key string) (bool, *WorkerIdentity, error) {
	if s == nil {
		return false, nil, nil
	}
	var accepted bool
	var previous *WorkerIdentity
	now := s.nowFn()
	err := s.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket(bucketAccepted).Get([]byte(key))
		if v == nil {
			return nil
		}
		if len(v) < expirySize {
			return errors.New("invalid acceptance expiry")
		}
		expires := int64(binary.BigEndian.Uint64(v))
		if expires <= now.UnixMilli() {
			return nil
		}
		if len(v) == expirySize {
			// 旧格式将预占写成 90 天，不能把它当成完工回执。
			accepted = expires <= now.Add(FinishedBuildTTL).UnixMilli()
			return nil
		}
		if len(v) < runningHeaderSize {
			return errors.New("invalid running marker")
		}
		owner, err := uuid.FromBytes(v[expirySize:runningHeaderSize])
		if err != nil {
			return err
		}
		if owner == s.instance {
			accepted = true
			return nil
		}
		if len(v) == runningHeaderSize {
			// 旧实例在 Worker 启动前退出。
			return nil
		}
		previous = &WorkerIdentity{}
		return json.Unmarshal(v[runningHeaderSize:], previous)
	})
	return accepted, previous, err
}

// PreviousWorkerKeys 只在启动时扫描一次，返回快照后再逐条核验，避免进程查询阻塞写事务。
func (s *Store) PreviousWorkerKeys() ([]string, error) {
	if s == nil {
		return nil, nil
	}
	var keys []string
	now := s.nowFn().UnixMilli()
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketAccepted).ForEach(func(k, v []byte) error {
			if len(v) > runningHeaderSize && int64(binary.BigEndian.Uint64(v)) > now &&
				!bytes.Equal(v[expirySize:runningHeaderSize], s.instance[:]) {
				keys = append(keys, string(k))
			}
			return nil
		})
	})
	return keys, err
}

func (s *Store) RememberRunning(key string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("local state unavailable")
	}
	return s.remember(key, 90*24*time.Hour, s.instance[:])
}

// BindWorker 只更新当前实例的预占，不能覆盖完工回执或其他实例的记录。
func (s *Store) BindWorker(key string, info *api.ThirdPartyBuildInfo, pid int, containerID string) error {
	// 仅持久化补报完工所需的标识，不保存工作目录、镜像信息或凭据。
	worker := WorkerIdentity{
		PID: int32(pid), ContainerID: containerID,
		Build: api.ThirdPartyBuildInfo{
			ProjectId: info.ProjectId, PipelineId: info.PipelineId, BuildId: info.BuildId,
			VmSeqId: info.VmSeqId, ExecuteCount: info.ExecuteCount, ContainerHashId: info.ContainerHashId,
		},
	}
	if pid > 0 {
		// 拉起后进程可能已经退出，也可能暂时读不到创建时间。仍保存 PID，
		// 以便下次核验时区分“进程已消失”和“存活但无法确认身份”。
		if proc, err := process.NewProcess(worker.PID); err == nil {
			worker.CreatedAt, _ = proc.CreateTime()
		}
	}
	data, err := json.Marshal(worker)
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketAccepted)
		v := b.Get([]byte(key))
		if len(v) != runningHeaderSize || !bytes.Equal(v[expirySize:], s.instance[:]) {
			return errors.New("no matching build reservation")
		}
		value := make([]byte, len(v), len(v)+len(data))
		copy(value, v)
		return b.Put([]byte(key), append(value, data...))
	})
}

func (s *Store) RememberAccepted(key string, ttl time.Duration) error {
	if s == nil {
		return nil
	}
	return s.remember(key, ttl, nil)
}

func (s *Store) remember(key string, ttl time.Duration, suffix []byte) error {
	now := s.nowFn()
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketAccepted)
		seq, err := b.NextSequence()
		if err != nil {
			return err
		}
		if seq%64 == 0 {
			c := b.Cursor()
			for k, v := c.First(); k != nil; k, v = c.Next() {
				if len(v) < expirySize || int64(binary.BigEndian.Uint64(v)) <= now.UnixMilli() {
					if err := c.Delete(); err != nil {
						return err
					}
				}
			}
		}
		value := binary.BigEndian.AppendUint64(nil, uint64(now.Add(ttl).UnixMilli()))
		return b.Put([]byte(key), append(value, suffix...))
	})
}
