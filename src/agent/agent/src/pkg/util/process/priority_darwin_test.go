//go:build darwin
// +build darwin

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

package process

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/constant"
)

func TestElevateAndReset_Darwin(t *testing.T) {
	// 非 root 下应优雅降级不 panic，root 下应成功提权。
	ElevateCurrentProcess()

	ResetChildProcessPriority(0, false)
	ResetChildProcessPriority(-1, true)

	cmd := exec.Command("sleep", "1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := StartCmd(cmd); err != nil {
		t.Fatalf("start child failed: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	ResetChildProcessPriority(cmd.Process.Pid, true)

	childNice, err := syscall.Getpriority(syscall.PRIO_PROCESS, cmd.Process.Pid)
	if err != nil {
		t.Fatalf("Getpriority child failed: %v", err)
	}
	if childNice < 0 {
		t.Errorf("child nice = %d, expected >= 0 after ResetChildProcessPriority", childNice)
	}
}

// TestStartCmd_RootZeroRace 需要 root 才能构造负 nice 的控制面状态。
func TestStartCmd_RootZeroRace(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root to elevate nice")
	}
	t.Setenv(constant.DevopsAgentDisablePriorityBoost, "")
	orig, _ := syscall.Getpriority(syscall.PRIO_PROCESS, 0)
	defer func() { _ = syscall.Setpriority(syscall.PRIO_PROCESS, 0, orig) }()

	ElevateCurrentProcess()

	var out bytes.Buffer
	cmd := exec.Command("nice")
	cmd.Stdout = &out
	if err := StartCmd(cmd); err != nil {
		t.Fatalf("StartCmd error: %v", err)
	}
	_ = cmd.Wait()
	if got := strings.TrimSpace(out.String()); got != "0" {
		t.Errorf("child nice = %q, want 0 (inherited before reset?)", got)
	}
	if cur, _ := syscall.Getpriority(syscall.PRIO_PROCESS, 0); cur != AgentControlPlaneNice {
		t.Errorf("control plane nice = %d after StartCmd, want restored %d", cur, AgentControlPlaneNice)
	}
}
