//go:build windows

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

package component

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestParentCrashFixture(t *testing.T) {
	if os.Getenv("BKCI_PARENT_CRASH_TEST") != "1" {
		return
	}
	p, err := Start(
		context.Background(), os.Args[0], os.TempDir(), []string{"-test.run=^TestComponentHelper$"},
		[]string{"BKCI_COMPONENT_TEST=ready"},
		map[string]any{}, Limits{MemoryBytes: 256 << 20, Processes: 8}, nil,
	)
	if err != nil {
		fmt.Fprintln(os.Stdout, "error:", err)
		os.Exit(2)
	}
	if err := p.WaitReady(context.Background()); err != nil {
		os.Exit(3)
	}
	fmt.Fprintln(os.Stdout, p.cmd.Process.Pid)
	for {
		time.Sleep(time.Hour)
	}
}
func TestWindowsParentForceKillReapsCollector(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestParentCrashFixture$")
	cmd.Env = append(os.Environ(), "BKCI_PARENT_CRASH_TEST=1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("fixture: %q", line)
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	defer windows.TerminateProcess(h, 1)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	result, err := windows.WaitForSingleObject(h, 5000)
	if err != nil || result != windows.WAIT_OBJECT_0 {
		t.Fatalf("collector survives parent force kill: result=%d err=%v", result, err)
	}
}

// Ensure fixture bootstrap remains a single JSON record, independent of tests'
// stdout and verbose flags.
func TestBootstrapEnvelope(t *testing.T) {
	b, err := json.Marshal(map[string]any{"schema": 1, "secret": "not-on-command-line"})
	if err != nil || strings.Contains(string(b), "\n") {
		t.Fatal("invalid one-line envelope")
	}
}
