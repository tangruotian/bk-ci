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

package diag

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/common/logs"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/dockercli"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/job"
)

const (
	snapshotDirName     = "diag_snapshots"
	maxSnapshotsPerMin  = 3
	maxSnapshotBytes    = 100 << 10 // 单份快照硬上限 100KB（RFC §6.4）
	maxSnapshotRetained = 20
	maxSnapshotAge      = 24 * time.Hour
)

// Snapshot 表示 FlightRecorder 在基础设施异常发生瞬间抓取并脱敏落盘的结构化现场快照。
type Snapshot struct {
	ID            string            `json:"id"`
	Kind          string            `json:"kind"`
	BuildID       string            `json:"buildId,omitempty"`
	VmSeqID       string            `json:"vmSeqId,omitempty"`
	ErrorCode     string            `json:"errorCode,omitempty"`
	Message       string            `json:"message"`
	CapturedUnix  int64             `json:"capturedUnixMs"`
	RunningNormal int               `json:"runningNormal"`
	RunningDocker int               `json:"runningDocker"`
	AgentLogTail  []string          `json:"agentLogTail,omitempty"`
	DockerSummary map[string]string `json:"dockerSummary,omitempty"`
	Extra         map[string]string `json:"extra,omitempty"`
}

// InfraEvent 只记录基础设施故障，用户构建脚本自身的非零退出不触发快照。
type InfraEvent struct {
	Kind      string
	BuildID   string
	VmSeqID   string
	ErrorCode string
	Message   string
}

const (
	EventExitError         = "exit_error"
	EventDockerStartFailed = "docker_start_failed"
	EventWorkerStartFailed = "worker_start_failed"
)

// FlightRecorder 由一个后台协程消费快照请求。通道属于实例，监管器重启 Serve 时继续使用。
type FlightRecorder struct {
	workDir string
	events  chan InfraEvent
	nowFn   func() time.Time

	rateMu      sync.Mutex
	recentTimes []time.Time
}

// NewFlightRecorder 创建有界队列，避免连续启动失败时积压过多诊断数据。
func NewFlightRecorder(workDir string) *FlightRecorder {
	return &FlightRecorder{workDir: workDir, events: make(chan InfraEvent, 32), nowFn: time.Now}
}

// Record 可由多个构建协程同时调用，队列满时放弃本次快照，不阻塞构建完工或进程退出。
func (f *FlightRecorder) Record(ev InfraEvent) {
	select {
	case f.events <- ev:
	default:
	}
}

// Serve 串行抓取现场，退出时保留队列，避免与并发上报的协程争用关闭权。
func (f *FlightRecorder) Serve(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev := <-f.events:
			_, _ = f.Capture(ev)
		}
	}
}

// Capture 立即执行一次带频率保护（<= 3 次/分钟）与超时保护（< 900ms）的快照抓取并持久化。
func (f *FlightRecorder) Capture(ev InfraEvent) (*Snapshot, error) {
	now := f.nowFn()
	if !f.allowRate(now) {
		return nil, nil
	}

	capCtx, cancel := context.WithTimeout(context.Background(), 900*time.Millisecond)
	defer cancel()

	normal, docker := job.RunningCounts()
	snap := &Snapshot{
		ID:            fmt.Sprintf("snap-%d", now.UnixNano()),
		Kind:          ev.Kind,
		BuildID:       ev.BuildID,
		VmSeqID:       ev.VmSeqID,
		ErrorCode:     ev.ErrorCode,
		Message:       RedactText(ev.Message),
		CapturedUnix:  now.UnixMilli(),
		RunningNormal: normal,
		RunningDocker: docker,
		AgentLogTail:  tailRecentLogLines(resolveAgentLogPath(f.workDir), 30),
		Extra: map[string]string{
			"os":   runtime.GOOS,
			"arch": runtime.GOARCH,
		},
	}

	if ev.Kind == EventDockerStartFailed {
		snap.DockerSummary = quickDockerCapture(capCtx)
	}

	dir := f.snapshotDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}

	raw, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	raw = RedactBytes(raw)
	if len(raw) > maxSnapshotBytes {
		snap.AgentLogTail = nil
		snap.DockerSummary = nil
		snap.Message = truncateStr(snap.Message, 8<<10)
		raw, err = json.Marshal(snap)
		if err != nil {
			return nil, err
		}
		raw = RedactBytes(raw)
	}
	if len(raw) > maxSnapshotBytes || !json.Valid(raw) {
		return nil, fmt.Errorf("invalid or oversized diagnostic snapshot")
	}

	filePath := filepath.Join(dir, fmt.Sprintf("%020d_%s.json", now.UnixNano(), snap.ID))
	if err := os.WriteFile(filePath, raw, 0600); err != nil {
		logs.Warnf("flight recorder write snapshot failed: %v", err)
		return nil, err
	}
	f.pruneOldSnapshots(now)
	return snap, nil
}

// List 读取本地保留的快照列表（按时间倒序），支持按 buildID 精确过滤。
func (f *FlightRecorder) List(buildID string, limit int) ([]Snapshot, error) {
	if limit <= 0 || limit > maxSnapshotRetained {
		limit = 5
	}
	dir := f.snapshotDir()
	entries, err := snapshotEntries(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	cutoff := f.nowFn().Add(-maxSnapshotAge).UnixMilli()
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))

	var out []Snapshot
	for _, name := range names {
		if len(out) >= limit {
			break
		}
		file, openErr := os.Open(filepath.Join(dir, name))
		if openErr != nil {
			continue
		}
		raw, rErr := io.ReadAll(io.LimitReader(file, maxSnapshotBytes+1))
		_ = file.Close()
		if rErr != nil || len(raw) > maxSnapshotBytes {
			continue
		}
		var s Snapshot
		if json.Unmarshal(RedactBytes(raw), &s) != nil || s.CapturedUnix < cutoff {
			continue
		}
		if buildID != "" && s.BuildID != buildID {
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

// 正常保留 20 份，异常目录只读取有界数量的条目。
func snapshotEntries(dir string) ([]os.DirEntry, error) {
	d, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	entries, err := d.ReadDir(4 * maxSnapshotRetained)
	if err == io.EOF {
		err = nil
	}
	return entries, err
}

func (f *FlightRecorder) snapshotDir() string {
	return filepath.Join(f.workDir, snapshotDirName)
}

func (f *FlightRecorder) allowRate(now time.Time) bool {
	f.rateMu.Lock()
	defer f.rateMu.Unlock()
	cutoff := now.Add(-time.Minute)
	valid := f.recentTimes[:0]
	for _, ts := range f.recentTimes {
		if ts.After(cutoff) {
			valid = append(valid, ts)
		}
	}
	f.recentTimes = valid
	if len(f.recentTimes) >= maxSnapshotsPerMin {
		return false
	}
	f.recentTimes = append(f.recentTimes, now)
	return true
}

func (f *FlightRecorder) pruneOldSnapshots(now time.Time) {
	dir := f.snapshotDir()
	entries, err := snapshotEntries(dir)
	if err != nil {
		return
	}
	var files []string
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".json") {
			files = append(files, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(files)))
	cutoff := now.Add(-maxSnapshotAge)
	for idx, name := range files {
		full := filepath.Join(dir, name)
		info, sErr := os.Stat(full)
		if idx >= maxSnapshotRetained || (sErr == nil && info.ModTime().Before(cutoff)) {
			_ = os.Remove(full)
		}
	}
}

func quickDockerCapture(ctx context.Context) map[string]string {
	bin := dockercli.RuntimeBinary()
	if bin == "" {
		bin = "docker"
	}
	summary := make(map[string]string)
	if out, err := diagnosticCommand(ctx, bin, "network", "ls"); err == nil {
		summary["networkLs"] = RedactText(truncateStr(out, 4096))
	}
	if out, err := diagnosticCommand(ctx, bin, "ps", "-a", "--last", "5", "--format", containerSummary); err == nil {
		summary["recentContainers"] = RedactText(truncateStr(out, 4096))
	}
	return summary
}

func tailRecentLogLines(path string, maxLines int) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return nil
	}
	readBytes := int64(32 << 10)
	offset := int64(0)
	if info.Size() > readBytes {
		offset = info.Size() - readBytes
	}
	buf := make([]byte, info.Size()-offset)
	n, _ := f.ReadAt(buf, offset)
	lines := strings.Split(strings.TrimRight(redactLogTail(buf[:n], offset > 0), "\r\n"), "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

func resolveAgentLogPath(workDir string) string {
	primary := filepath.Join(workDir, "logs", "devopsAgent.log")
	if _, err := os.Stat(primary); err == nil {
		return primary
	}
	fallback := filepath.Join(workDir, "logs", "agent.log")
	if _, err := os.Stat(fallback); err == nil {
		return fallback
	}
	return primary
}

func truncateStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}
