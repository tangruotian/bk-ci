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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/process"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/agentcli"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/dockercli"
	exitcode "github.com/TencentBlueKing/bk-ci/agent/src/pkg/exiterror"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/job"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/job_docker"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/kernel"
	child "github.com/TencentBlueKing/bk-ci/agent/src/pkg/util/process"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

// RegisterAll 向微内核注册本期交付的全部 6 个只读诊断工具（对应 RFC §6.4）。
// 所有能力默认输出预算为 32KB（超出自动生成 nextCursor 并标记截断），硬上限 256KB，全部经 RedactBytes 脱敏。
func RegisterAll(registry *kernel.Registry, workDir string, recorder *FlightRecorder) {
	registry.Register(kernel.NewFuncHandler(kernel.CapabilityMeta{
		Name:        tunnelv1.MethodDiagAgentLogs,
		Version:     "1.0.0",
		Description: "按级别、关键字、时间窗口或分页游标读取 Agent 运行日志（自动脱敏）",
		InputSchema: []byte(
			`{"type":"object","properties":{"level":{"type":"string","enum":["error","warn","all"]},` +
				`"keyword":{"type":"string"},"since_minutes":{"type":"integer"},` +
				`"cursor":{"type":"string"},"stream":{"type":"boolean"}}}`,
		),
		OutputSchema: []byte(
			`{"type":"object","properties":{"lines":{"type":"array","items":{"type":"string"}},` +
				`"nextCursor":{"type":"string"},"logFile":{"type":"string"}}}`,
		),
		ReadOnly:     true,
		MaxTimeout:   10 * time.Second,
		MaxConc:      2,
		OutputBudget: tunnelv1.DefaultDiagOutputBudget,
	}, func(ctx context.Context, req kernel.Request, stream kernel.StreamWriter) (kernel.Result, error) {
		return handleAgentLogs(ctx, workDir, req, stream)
	}))

	registry.Register(kernel.NewFuncHandler(kernel.CapabilityMeta{
		Name:        tunnelv1.MethodDiagBuildLogs,
		Version:     "1.0.0",
		Description: "读取指定构建或容器序号在宿主机本地的 Worker 日志尾部、工作空间与退出错误摘要",
		InputSchema: []byte(
			`{"type":"object","required":["build_id"],"properties":{"build_id":{"type":"string"},` +
				`"vm_seq_id":{"type":"string"},"cursor":{"type":"string"}}}`,
		),
		OutputSchema: []byte(
			`{"type":"object","properties":{"buildId":{"type":"string"},"vmSeqId":{"type":"string"},` +
				`"logFiles":{"type":"array"},"lines":{"type":"array"},"nextCursor":{"type":"string"}}}`,
		),
		ReadOnly:     true,
		MaxTimeout:   10 * time.Second,
		MaxConc:      2,
		OutputBudget: tunnelv1.DefaultDiagOutputBudget,
	}, func(ctx context.Context, req kernel.Request, _ kernel.StreamWriter) (kernel.Result, error) {
		return handleBuildLogs(ctx, workDir, req)
	}))

	registry.Register(kernel.NewFuncHandler(kernel.CapabilityMeta{
		Name:        tunnelv1.MethodDiagRunningBuilds,
		Version:     "1.0.0",
		Description: "列出本机正在执行的普通构建与 Docker 构建实例、PID、进程树 CPU 与内存占用",
		InputSchema: []byte(`{"type":"object","properties":{}}`),
		OutputSchema: []byte(
			`{"type":"object","properties":{"normalCount":{"type":"integer"},` +
				`"dockerCount":{"type":"integer"},"normalBuilds":{"type":"array"},` +
				`"dockerBuilds":{"type":"array"}}}`,
		),
		ReadOnly:     true,
		MaxTimeout:   8 * time.Second,
		MaxConc:      2,
		OutputBudget: tunnelv1.DefaultDiagOutputBudget,
	}, func(ctx context.Context, _ kernel.Request, _ kernel.StreamWriter) (kernel.Result, error) {
		return handleRunningBuilds(ctx)
	}))

	registry.Register(kernel.NewFuncHandler(kernel.CapabilityMeta{
		Name:        tunnelv1.MethodDiagHostHealth,
		Version:     "1.0.0",
		Description: "采集宿主机磁盘、工作目录可写性、网关 DNS/TCP/TLS/代理连通性、证书有效期、时钟偏移及 Linux OOM 记录",
		InputSchema: []byte(`{"type":"object","properties":{"check_gateway":{"type":"boolean"}}}`),
		OutputSchema: []byte(
			`{"type":"object","properties":{"diskFreeBytes":{"type":"integer"},` +
				`"diskWritable":{"type":"boolean"},"endpoints":{"type":"array"}}}`,
		),
		ReadOnly:     true,
		MaxTimeout:   15 * time.Second,
		MaxConc:      2,
		OutputBudget: tunnelv1.DefaultDiagOutputBudget,
	}, func(_ context.Context, req kernel.Request, _ kernel.StreamWriter) (kernel.Result, error) {
		var args struct {
			CheckGateway *bool `json:"check_gateway"`
		}
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params, &args)
		}
		checkGW := true
		if args.CheckGateway != nil {
			checkGW = *args.CheckGateway
		}
		rep := agentcli.CollectHostHealthReport(workDir, checkGW)
		raw, err := json.Marshal(rep)
		if err != nil {
			return kernel.Result{}, err
		}
		return kernel.Result{Data: RedactBytes(raw), IsJSON: true}, nil
	}))

	registry.Register(kernel.NewFuncHandler(kernel.CapabilityMeta{
		Name:        tunnelv1.MethodDiagDockerEnv,
		Version:     "1.0.0",
		Description: "检查宿主机 Docker/Podman 守护进程状态、bridge 网络配置、路由表、ip_forward、overlay2 占用与近期退出容器",
		InputSchema: []byte(
			`{"type":"object","properties":{"container_id":{"type":"string"},` +
				`"check_network":{"type":"boolean"}}}`,
		),
		OutputSchema: []byte(
			`{"type":"object","properties":{"binary":{"type":"string"},"daemonOk":{"type":"boolean"},` +
				`"dockerInfo":{"type":"string"},"networks":{"type":"string"}}}`,
		),
		ReadOnly:     true,
		MaxTimeout:   15 * time.Second,
		MaxConc:      2,
		OutputBudget: tunnelv1.DefaultDiagOutputBudget,
	}, func(ctx context.Context, req kernel.Request, _ kernel.StreamWriter) (kernel.Result, error) {
		return handleDockerEnv(ctx, req)
	}))

	registry.Register(kernel.NewFuncHandler(kernel.CapabilityMeta{
		Name:         tunnelv1.MethodDiagSnapshots,
		Version:      "1.0.0",
		Description:  "查询 FlightRecorder 在基础设施异常（Docker 拉起失败 / Worker 启动失败 / exiterror）发生瞬间保留的快照",
		InputSchema:  []byte(`{"type":"object","properties":{"build_id":{"type":"string"},"limit":{"type":"integer"}}}`),
		OutputSchema: []byte(`{"type":"object","properties":{"snapshots":{"type":"array"}}}`),
		ReadOnly:     true,
		MaxTimeout:   5 * time.Second,
		MaxConc:      2,
		OutputBudget: tunnelv1.DefaultDiagOutputBudget,
	}, func(_ context.Context, req kernel.Request, _ kernel.StreamWriter) (kernel.Result, error) {
		var args struct {
			BuildID string `json:"build_id"`
			Limit   int    `json:"limit"`
		}
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params, &args)
		}
		if recorder == nil {
			raw, _ := json.Marshal(map[string]any{"snapshots": []any{}})
			return kernel.Result{Data: raw, IsJSON: true}, nil
		}
		list, err := recorder.List(strings.TrimSpace(args.BuildID), args.Limit)
		if err != nil {
			return kernel.Result{}, err
		}
		raw, err := json.Marshal(map[string]any{"snapshots": list})
		if err != nil {
			return kernel.Result{}, err
		}
		return kernel.Result{Data: RedactBytes(raw), IsJSON: true}, nil
	}))
}

// VerifyPathUnderRoot 严格校验目标路径必须位于白名单根目录之下，并通过 EvalSymlinks 阻断软链接越界逃逸（RFC §8.1）。
func VerifyPathUnderRoot(rootDir, targetPath string) (string, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return "", err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		realRoot = absRoot
	}

	absTarget, err := filepath.Abs(targetPath)
	if err != nil {
		return "", err
	}
	realTarget, err := filepath.EvalSymlinks(absTarget)
	if err != nil {
		if !os.IsNotExist(err) {
			return "", err
		}
		// 目标文件本身尚不存在时，解析其父目录防止父目录为逃逸软链
		parentReal, pErr := filepath.EvalSymlinks(filepath.Dir(absTarget))
		if pErr != nil {
			parentReal = filepath.Dir(absTarget)
		}
		realTarget = filepath.Join(parentReal, filepath.Base(absTarget))
	}

	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", kernel.NewCodedError(
			tunnelv1.CodeForbidden, "path escapes allowed workspace root",
		)
	}
	return realTarget, nil
}

func handleAgentLogs(
	ctx context.Context, workDir string, req kernel.Request, stream kernel.StreamWriter,
) (kernel.Result, error) {
	var args struct {
		Level        string `json:"level"`
		Keyword      string `json:"keyword"`
		Lines        int    `json:"lines"`
		SinceMinutes int    `json:"since_minutes"`
		Cursor       string `json:"cursor"`
		Stream       bool   `json:"stream"`
	}
	if len(req.Params) > 0 {
		_ = json.Unmarshal(req.Params, &args)
	}
	level := strings.ToLower(strings.TrimSpace(args.Level))
	if level == "" {
		level = "error"
	}

	logPath, err := VerifyPathUnderRoot(workDir, resolveAgentLogPath(workDir))
	if err != nil {
		return kernel.Result{}, err
	}
	content, err := readBoundedTail(logPath, 512<<10)
	if err != nil {
		if os.IsNotExist(err) {
			raw, _ := json.Marshal(map[string]any{"logFile": logPath, "lines": []string{}})
			return kernel.Result{Data: raw, IsJSON: true}, nil
		}
		return kernel.Result{}, err
	}

	var sinceCutoff time.Time
	if args.SinceMinutes > 0 {
		sinceCutoff = time.Now().Add(-time.Duration(args.SinceMinutes) * time.Minute)
	}
	kw := strings.ToLower(strings.TrimSpace(args.Keyword))
	allLines := strings.Split(strings.TrimRight(content, "\r\n"), "\n")

	matched := make([]string, 0, 128)
	for _, line := range allLines {
		if ctx.Err() != nil {
			return kernel.Result{}, ctx.Err()
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !matchLogLevel(line, level) {
			continue
		}
		if kw != "" && !strings.Contains(strings.ToLower(line), kw) {
			continue
		}
		if !sinceCutoff.IsZero() {
			if ts, ok := parseLeadingTimestamp(line); ok && ts.Before(sinceCutoff) {
				continue
			}
		}
		matched = append(matched, line)
	}

	if args.Lines > 0 && len(matched) > args.Lines {
		matched = matched[len(matched)-args.Lines:]
	}
	if args.Stream && stream != nil {
		for _, l := range matched {
			if err := stream.WriteChunk([]byte(l + "\n")); err != nil {
				return kernel.Result{}, err
			}
		}
		return kernel.Result{}, nil
	}

	sliced, nextCursor, truncated := paginateLinesByBudget(
		matched, args.Cursor, tunnelv1.DefaultDiagOutputBudget-512,
	)
	raw, err := json.Marshal(map[string]any{
		"logFile":    logPath,
		"level":      level,
		"totalMatch": len(matched),
		"lines":      sliced,
		"nextCursor": nextCursor,
	})
	if err != nil {
		return kernel.Result{}, err
	}
	return kernel.Result{Data: raw, IsJSON: true, IsTruncated: truncated}, nil
}

var logID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// 只接受 Worker 的 logback 文件名，不能用子串匹配其他构建或普通 Agent 日志。
func buildLogFiles(ctx context.Context, workDir, buildID, vmSeq string) ([]string, bool, error) {
	const maxFiles = 8
	var files []string
	vm := regexp.QuoteMeta(vmSeq)
	if vm == "" {
		vm = "[A-Za-z0-9-]+"
	}
	worker := regexp.MustCompile("^" + regexp.QuoteMeta(buildID) + "_" + vm + `_agent(-[0-9]{4}-[0-9]{2}-[0-9]{2}\.[0-9]+)?\.log$`)
	dirs := []string{filepath.Join(workDir, "logs")}
	if vmSeq != "" {
		dirs = append(dirs, filepath.Join(workDir, job_docker.LocalDockerWorkSpaceDirName, "logs", buildID, vmSeq))
	}
	for i, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		safe, err := VerifyPathUnderRoot(workDir, dir)
		if err != nil {
			continue
		}
		d, err := os.Open(safe)
		if err != nil {
			continue
		}
		defer d.Close()
		for {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			entries, readErr := d.ReadDir(128)
			for _, entry := range entries {
				name := entry.Name()
				if !entry.Type().IsRegular() || (i == 0 && !worker.MatchString(name)) || (i != 0 && name != "docker.log" && !worker.MatchString(name)) {
					continue
				}
				if len(files) == maxFiles {
					return files, true, nil
				}
				files = append(files, filepath.Join(safe, name))
			}
			if readErr != nil || len(entries) == 0 {
				break
			}
		}
	}
	return files, false, nil
}

func handleBuildLogs(
	ctx context.Context, workDir string, req kernel.Request,
) (kernel.Result, error) {
	var args struct {
		BuildID string `json:"build_id"`
		VmSeqID string `json:"vm_seq_id"`
		Cursor  string `json:"cursor"`
	}
	if err := json.Unmarshal(req.Params, &args); err != nil || strings.TrimSpace(args.BuildID) == "" {
		return kernel.Result{}, kernel.NewCodedError(
			tunnelv1.CodeForbidden, "build_id is required",
		)
	}
	buildID, vmSeq := strings.TrimSpace(args.BuildID), strings.TrimSpace(args.VmSeqID)
	if !logID.MatchString(buildID) || (vmSeq != "" && !logID.MatchString(vmSeq)) {
		return kernel.Result{}, kernel.NewCodedError(tunnelv1.CodeForbidden, "invalid build or VM identifier")
	}
	candidateFiles, limited, err := buildLogFiles(ctx, workDir, buildID, vmSeq)
	if err != nil {
		return kernel.Result{}, err
	}
	// 每次最多 8 个文件，每个只读末尾 128 KiB。

	var mergedLines []string
	for _, fpath := range candidateFiles {
		if err := ctx.Err(); err != nil {
			return kernel.Result{}, err
		}
		chunk, rErr := readBoundedTail(fpath, 128<<10)
		if rErr != nil {
			continue
		}
		mergedLines = append(mergedLines, "=== "+filepath.Base(fpath)+" ===")
		for _, l := range strings.Split(strings.TrimRight(chunk, "\r\n"), "\n") {
			if err := ctx.Err(); err != nil {
				return kernel.Result{}, err
			}
			if strings.TrimSpace(l) != "" {
				mergedLines = append(mergedLines, l)
			}
		}
	}

	sliced, nextCursor, truncated := paginateLinesByBudget(
		mergedLines, args.Cursor, tunnelv1.DefaultDiagOutputBudget-1024,
	)

	var lastExitErr any
	if ee := exitcode.PeekExitError(); ee != nil {
		lastExitErr = ee
	}

	raw, err := json.Marshal(map[string]any{
		"buildId":    buildID,
		"vmSeqId":    args.VmSeqID,
		"logFiles":   candidateFiles,
		"exitError":  lastExitErr,
		"lines":      sliced,
		"nextCursor": nextCursor,
	})
	if err != nil {
		return kernel.Result{}, err
	}
	return kernel.Result{Data: RedactBytes(raw), IsJSON: true, IsTruncated: truncated || limited}, nil
}

func handleRunningBuilds(ctx context.Context) (kernel.Result, error) {
	normalMap, pending := job.GBuildManager.DiagnosticSnapshot()
	dockerList := job.GBuildDockerManager.GetInstances()

	type procStat struct {
		PID        int     `json:"pid"`
		BuildID    string  `json:"buildId"`
		ProjectID  string  `json:"projectId"`
		PipelineID string  `json:"pipelineId"`
		VmSeqID    string  `json:"vmSeqId"`
		Workspace  string  `json:"workspace"`
		RSSBytes   uint64  `json:"rssBytes,omitempty"`
		CPUPercent float64 `json:"cpuPercent,omitempty"`
		ElapsedSec int64   `json:"elapsedSec,omitempty"`
	}

	normals := make([]procStat, 0, len(normalMap)+len(pending))
	// 预占中的普通任务已消耗槽位，PID 尚未分配，不能据此查询宿主机进程。
	for _, info := range pending {
		normals = append(normals, procStat{BuildID: info.BuildId, ProjectID: info.ProjectId, VmSeqID: info.VmSeqId, Workspace: info.Workspace})
	}
	for pid, info := range normalMap {
		item := procStat{
			PID:        pid,
			BuildID:    info.BuildId,
			ProjectID:  info.ProjectId,
			PipelineID: info.PipelineId,
			VmSeqID:    info.VmSeqId,
			Workspace:  info.Workspace,
		}
		if p, err := process.NewProcessWithContext(ctx, int32(pid)); err == nil {
			if mem, mErr := p.MemoryInfoWithContext(ctx); mErr == nil && mem != nil {
				item.RSSBytes = mem.RSS
			}
			if cpuPct, cErr := p.CPUPercentWithContext(ctx); cErr == nil {
				item.CPUPercent = cpuPct
			}
			if createMs, tErr := p.CreateTimeWithContext(ctx); tErr == nil && createMs > 0 {
				item.ElapsedSec = (time.Now().UnixMilli() - createMs) / 1000
			}
		}
		normals = append(normals, item)
	}

	raw, err := json.Marshal(map[string]any{
		"normalCount":  len(normals),
		"dockerCount":  len(dockerList),
		"normalBuilds": normals,
		"dockerBuilds": dockerList,
	})
	if err != nil {
		return kernel.Result{}, err
	}
	return kernel.Result{Data: RedactBytes(raw), IsJSON: true}, nil
}

// 诊断命令只采集受限的标准输出，丢弃 stderr 中可能出现的认证信息。
type diagnosticOutput struct{ buf bytes.Buffer }

func (o *diagnosticOutput) Write(p []byte) (int, error) {
	o.buf.Write(p[:min(len(p), 6144-o.buf.Len())])
	return len(p), nil
}
func diagnosticCommand(ctx context.Context, bin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.WaitDelay = time.Second
	var out diagnosticOutput
	cmd.Stdout = &out
	if err := child.StartCmd(cmd); err != nil {
		return "", err
	}
	if err := cmd.Wait(); err != nil {
		return "", err
	}
	return RedactText(strings.TrimSpace(out.buf.String())), nil
}

const containerSummary = "{{.ID}} {{.Status}}"

var containerIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

func handleDockerEnv(ctx context.Context, req kernel.Request) (kernel.Result, error) {
	var args struct {
		ContainerID  string `json:"container_id"`
		CheckNetwork *bool  `json:"check_network"`
	}
	if len(req.Params) > 0 {
		_ = json.Unmarshal(req.Params, &args)
	}
	checkNet := true
	if args.CheckNetwork != nil {
		checkNet = *args.CheckNetwork
	}

	bin := dockercli.RuntimeBinary()
	if bin == "" {
		bin = "docker"
	}
	outMap := map[string]any{
		"binary":   bin,
		"platform": runtime.GOOS,
	}

	runCmd := func(cmdArgs ...string) (string, error) {
		cCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		return diagnosticCommand(cCtx, bin, cmdArgs...)
	}

	infoOut, infoErr := runCmd("info", "--format", "{{.ServerVersion}} {{.OSType}} {{.Driver}}")
	outMap["daemonOk"] = infoErr == nil
	outMap["dockerInfo"] = infoOut
	if infoErr != nil {
		outMap["daemonError"] = infoErr.Error()
	}

	if checkNet && infoErr == nil {
		if netLs, err := runCmd("network", "ls"); err == nil {
			outMap["networks"] = netLs
		}
		if bridgeInfo, err := runCmd("network", "inspect", "--format", "{{.Driver}} {{.Scope}} {{.Internal}}", "bridge"); err == nil {
			outMap["bridgeInspect"] = bridgeInfo
		}
		if runtime.GOOS == "linux" {
			if ipForward, err := os.ReadFile("/proc/sys/net/ipv4/ip_forward"); err == nil {
				outMap["ipv4Forward"] = strings.TrimSpace(string(ipForward))
			}
			rCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			if routes, err := diagnosticCommand(rCtx, "ip", "route"); err == nil {
				outMap["hostRoutes"] = truncateStr(routes, 4096)
			}
			cancel()
		}
	}

	if infoErr == nil {
		if dfOut, err := runCmd("system", "df"); err == nil {
			outMap["systemDf"] = dfOut
		}
		if psOut, err := runCmd("ps", "-a", "--last", "10", "--format", containerSummary); err == nil {
			outMap["recentContainers"] = psOut
		}
		if cid := strings.TrimSpace(args.ContainerID); containerIDPattern.MatchString(cid) {
			if cInspect, err := runCmd("inspect", "--type", "container", "--format", "{{.Id}} {{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}}", cid); err == nil {
				outMap["containerInspect"] = cInspect
			}
		}
	}

	raw, err := json.Marshal(outMap)
	if err != nil {
		return kernel.Result{}, err
	}
	raw = RedactBytes(raw)
	if len(raw) > tunnelv1.DefaultDiagOutputBudget {
		summary, _ := json.Marshal(map[string]any{"daemonOk": infoErr == nil, "binary": bin, "platform": runtime.GOOS})
		return kernel.Result{Data: summary, IsJSON: true, IsTruncated: true}, nil
	}
	return kernel.Result{Data: raw, IsJSON: true}, nil
}

func paginateLinesByBudget(lines []string, cursorStr string, budget int) ([]string, string, bool) {
	if budget <= 0 {
		budget = tunnelv1.DefaultDiagOutputBudget
	}
	startIdx := 0
	if cursorStr != "" {
		if parsed, err := strconv.Atoi(cursorStr); err == nil && parsed >= 0 && parsed < len(lines) {
			startIdx = parsed
		}
	}
	var out []string
	used := 0
	for i := startIdx; i < len(lines); i++ {
		// 以转义后 JSON 的实际长度计费。单行超过整页时按字符边界截短，保证游标能够推进。
		line := lines[i]
		raw, _ := json.Marshal(line)
		lineBytes := len(raw) + 1
		if used+lineBytes > budget {
			if len(out) > 0 {
				return out, strconv.Itoa(i), true
			}
			runes := []rune(line)
			lo, hi := 0, len(runes)
			for lo < hi {
				mid := (lo + hi + 1) / 2
				sample, _ := json.Marshal(string(runes[:mid]) + "…")
				if len(sample)+1 <= budget {
					lo = mid
				} else {
					hi = mid - 1
				}
			}
			next := ""
			if i+1 < len(lines) {
				next = strconv.Itoa(i + 1)
			}
			return []string{string(runes[:lo]) + "…"}, next, true
		}
		out = append(out, line)
		used += lineBytes
	}
	return out, "", false
}

func readBoundedTail(path string, maxBytes int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	offset := int64(0)
	if st.Size() > maxBytes {
		offset = st.Size() - maxBytes
	}
	buf := make([]byte, st.Size()-offset)
	n, _ := f.ReadAt(buf, offset)
	return redactLogTail(buf[:n], offset > 0), nil
}

// 截断可能从凭据值中间开始，丢弃不完整首行。先脱敏，再分行过滤、分页或流式返回。
func redactLogTail(raw []byte, partial bool) string {
	text := string(raw)
	if partial {
		_, text, _ = strings.Cut(text, "\n")
	}
	return RedactText(text)
}

func matchLogLevel(line, level string) bool {
	upper := strings.ToUpper(line)
	switch level {
	case "all":
		return true
	case "warn":
		return strings.Contains(upper, "ERROR") || strings.Contains(upper, "WARN") ||
			strings.Contains(upper, "ERRO") || strings.Contains(upper, "FATAL")
	default:
		return strings.Contains(upper, "ERROR") || strings.Contains(upper, "ERRO") ||
			strings.Contains(upper, "FATAL")
	}
}

func parseLeadingTimestamp(line string) (time.Time, bool) {
	if len(line) < 19 {
		return time.Time{}, false
	}
	candidates := []string{
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
	}
	head := line[:19]
	for _, layout := range candidates {
		if t, err := time.ParseInLocation(layout, head, time.Local); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

var _ = fmt.Sprintf
