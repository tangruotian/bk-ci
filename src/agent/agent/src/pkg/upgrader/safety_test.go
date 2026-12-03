//go:build !windows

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

package upgrader

import (
	"os"
	"testing"
)

// 在独立安装目录验证自检失败时不覆盖备份，以及自检成功时保留完整旧二进制。
func TestVerifyAndBackupBeforeSwap(t *testing.T) {
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(old)
	if err = os.Mkdir("tmp", 0700); err != nil {
		t.Fatal(err)
	}
	put := func(path, content string) {
		if err := os.WriteFile(path, []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
	}
	put("agent", "original")
	put("tmp/agent", "#!/bin/sh\nexit 1\n")
	if VerifyAndBackupAgentBeforeSwap("agent") == nil {
		t.Fatal("自检错误未拦截")
	}
	if _, err = os.Stat("agent.previous"); !os.IsNotExist(err) {
		t.Fatal("不应写入备份")
	}
	put("tmp/agent", "#!/bin/sh\ntest \"$1\" = self-check && test \"$2\" = \"$PWD\"\n")
	if err = VerifyAndBackupAgentBeforeSwap("agent"); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile("agent.previous"); err != nil || string(data) != "original" {
		t.Fatalf("备份不完整 %v", err)
	}
}
