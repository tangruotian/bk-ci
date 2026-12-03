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
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/common/logs"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/common/utils/fileutil"
	innerFileUtil "github.com/TencentBlueKing/bk-ci/agent/src/pkg/util/fileutil"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/util/systemutil"
)

const selfCheckTimeout = 12 * time.Second

// VerifyAndBackupAgentBeforeSwap 在覆盖旧 Agent 二进制或杀掉在跑进程前执行两道安全阀（对应 RFC §7.3）：
// 1. 以 12s 硬超时运行新二进制的 self-check 子命令，验证可执行完整性与 配置解析、核心模块初始化与网关认证；
// 2. 将当前正在使用的旧二进制原子备份为 <agentFile>.previous，供极端场景手动 rollback 恢复。
func VerifyAndBackupAgentBeforeSwap(agentFileName string) error {
	workDir := systemutil.GetWorkDir()
	upgradeDir := systemutil.GetUpgradeDir()
	newBin := filepath.Join(upgradeDir, agentFileName)
	curBin := filepath.Join(workDir, agentFileName)

	if err := fileutil.SetExecutable(newBin); err != nil {
		logs.WithError(err).Warnf("chmod candidate agent binary %s failed", newBin)
	}

	if err := runCandidateSelfCheck(workDir, newBin); err != nil {
		logs.Errorf("candidate agent binary self-check failed, aborting upgrade: %v", err)
		return err
	}

	// 备份不可用时不得交接，保留仍在运行的旧版本。
	st, err := os.Stat(curBin)
	if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
		return fmt.Errorf("invalid installed agent %s: %v", curBin, err)
	}
	old, err := os.Open(curBin)
	if err != nil {
		return err
	}
	defer old.Close()
	if err = innerFileUtil.AtomicWriteFile(curBin+".previous", old, st.Mode().Perm()); err != nil {
		return fmt.Errorf("backup installed agent: %w", err)
	}
	return nil
}

func runCandidateSelfCheck(workDir, candidateBin string) error {
	ctx, cancel := context.WithTimeout(context.Background(), selfCheckTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, candidateBin, "self-check", workDir)
	cmd.Dir = workDir
	configureSelfCheckCmd(cmd)
	out, err := cmd.CombinedOutput()
	if err == nil {
		logs.Infof("candidate agent self-check passed: %s", strings.TrimSpace(string(out)))
		return nil
	}

	outStr := string(out)
	return fmt.Errorf("self-check failed: %w (out=%s)", err, strings.TrimSpace(outStr))
}
