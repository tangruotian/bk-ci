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
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	innerFileUtil "github.com/TencentBlueKing/bk-ci/agent/src/pkg/util/fileutil"
)

// PreviousBinarySuffix 定义升级器替换前自动保留的上一版本二进制后缀（对应 RFC §7.3）。
const PreviousBinarySuffix = ".previous"

// handleSelfCheck 为升级器覆盖旧二进制之前调用的快速冒烟自检子命令（./devopsAgent.new self-check）。
// 负责验证新二进制能够正常启动、动态库齐全且能够无错解析当前目录的 .agent.properties 核心配置。
func handleSelfCheck(workDir string, args []string, probe func(string) error) error {
	if len(args) > 0 {
		if len(args) != 1 || !filepath.IsAbs(args[0]) {
			return fmt.Errorf("self-check requires absolute installation directory")
		}
		workDir = args[0]
	}
	raw, err := os.ReadFile(filepath.Join(workDir, ".agent.properties"))
	if err != nil {
		return fmt.Errorf("self-check read config: %w", err)
	}
	if err = config.ValidateConfigContent(raw); err != nil {
		return fmt.Errorf("self-check: %w", err)
	}
	cfg, err := config.UpgradeProbeConfig(raw)
	if err != nil {
		return err
	}
	prior := config.GAgentConfig
	config.GAgentConfig = cfg
	defer func() { config.GAgentConfig = prior }()
	if err = probe(workDir); err != nil {
		return fmt.Errorf("self-check: %w", err)
	}
	fmt.Printf("self-check ok (version=%s)\n", config.AgentVersion)
	return nil
}

// handleRollback 供机器管理员在极端情况下手动将 devopsAgent 回退至升级前保留的 .previous 备份并重启服务。
func handleRollback(workDir string) error {
	agentBinName := config.GetAgentBinary()
	curPath := filepath.Join(workDir, agentBinName)
	prevPath := curPath + PreviousBinarySuffix

	prevBytes, err := os.ReadFile(prevPath)
	if err != nil {
		if os.IsNotExist(err) {
			return cliErrorf(
				"no previous agent backup found at %s",
				"未找到上一版本备份文件: %s",
				prevPath,
			)
		}
		return err
	}
	if len(prevBytes) == 0 {
		return cliErrorf(
			"previous agent backup file is empty: %s",
			"上一版本备份文件为空: %s",
			prevPath,
		)
	}

	if err := handleStop(workDir); err != nil {
		return fmt.Errorf("stop agent before rollback: %w", err)
	}

	perm := os.FileMode(0755)
	if st, sErr := os.Stat(curPath); sErr == nil {
		perm = st.Mode()
	}
	if err := innerFileUtil.AtomicWriteFile(curPath, bytes.NewReader(prevBytes), perm); err != nil {
		return fmt.Errorf("restore previous agent binary failed: %w", err)
	}
	printStep(msgf(
		"Restored previous agent binary from %s",
		"已从 %s 恢复上一版本二进制",
		filepath.Base(prevPath),
	))
	return handleStart(workDir)
}
