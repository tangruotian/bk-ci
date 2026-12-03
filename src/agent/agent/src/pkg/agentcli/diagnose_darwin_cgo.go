//go:build darwin && cgo
// +build darwin,cgo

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

package agentcli

import (
	"fmt"
	"syscall"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/util/diskutil"
)

// diskFreeBytes 返回指定目录所在分区的可用字节数（优先含 macOS 可清理空间）与总字节数。
func diskFreeBytes(workDir string) (uint64, uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(workDir, &stat); err != nil {
		return 0, 0, err
	}
	total := stat.Blocks * uint64(stat.Bsize)
	var free uint64
	if avail, ok := diskutil.AvailableCapacity(workDir); ok && avail > 0 {
		free = avail
	} else {
		free = stat.Bavail * uint64(stat.Bsize)
	}
	return free, total, nil
}

func checkDiskSpace(workDir string) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(workDir, &stat); err != nil {
		statusLine(msg("  Disk space", "  磁盘空间"), msgf("FAIL: %v ✗", "失败: %v ✗", err))
		return
	}
	total := stat.Blocks * uint64(stat.Bsize)
	if total == 0 {
		statusLine(msg("  Disk space", "  磁盘空间"), msg("unknown ✗", "未知 ✗"))
		return
	}

	// Use macOS Foundation API to get available capacity including purgeable space,
	// which matches what macOS "System Information" (About This Mac) reports.
	var free uint64
	if avail, ok := diskutil.AvailableCapacity(workDir); ok && avail > 0 {
		free = avail
	} else {
		// Fallback to statvfs value
		free = stat.Bavail * uint64(stat.Bsize)
	}

	usedPct := 100 - int(float64(free)/float64(total)*100)
	freeGB := float64(free) / 1024 / 1024 / 1024
	totalGB := float64(total) / 1024 / 1024 / 1024

	status := diagStatusOK
	if freeGB < 1 {
		status = diagStatusLow
	}
	statusLine(msg("  Disk space", "  磁盘空间"),
		fmt.Sprintf("%.1f GB free / %.1f GB (%d%% used) %s", freeGB, totalGB, usedPct, status))
}
