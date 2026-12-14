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

package command

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"time"

	"github.com/pkg/errors"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/common/logs"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/envs"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/util/process"
)

func RunCommand(command string, args []string, workDir string, envMap map[string]string) (output []byte, err error) {
	return runCommand(context.Background(), command, args, workDir, envMap, 0)
}

// RunVersionCommand 限制升级期间外部程序的探测时间。
func RunVersionCommand(command string, args []string, workDir string, envMap map[string]string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return runCommand(ctx, command, args, workDir, envMap, 0)
}

// RunPipelineCommand 仅保留回执预算和一个溢出字节。多余输出继续消费，避免阻塞子进程。
func RunPipelineCommand(command, workDir string) ([]byte, error) {
	return runCommand(context.Background(), command, nil, workDir, nil, 60001)
}

type commandOutput struct {
	buf   bytes.Buffer
	limit int
}

func (w *commandOutput) Write(data []byte) (int, error) {
	n := len(data)
	if w.limit > 0 {
		data = data[:min(n, w.limit-w.buf.Len())]
	}
	_, err := w.buf.Write(data)
	return n, err
}

func runCommand(ctx context.Context, command string, args []string, workDir string, envMap map[string]string, limit int) (output []byte, err error) {
	cmd := exec.CommandContext(ctx, command)
	if _, ok := ctx.Deadline(); ok {
		cmd.WaitDelay = 2 * time.Second
	}

	if len(args) > 0 {
		cmd.Args = append(cmd.Args, args...)
	}

	if workDir != "" {
		cmd.Dir = workDir
	}

	cmd.Env = envs.Envs()
	for k, v := range envMap {
		cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", k, v))
	}

	logs.Info("cmd.Path: ", cmd.Path)
	logs.Debug("cmd argument count: ", len(cmd.Args))
	logs.Info("cmd.workDir: ", cmd.Dir)

	// 等价于 cmd.CombinedOutput()，但经 process.StartCmd 以普通优先级启动，
	// 避免 pipeline 脚本等业务命令继承控制面的高优先级 / OOM 保护。
	outBuf := commandOutput{limit: limit}
	cmd.Stdout = &outBuf
	cmd.Stderr = &outBuf
	err = process.StartCmd(cmd)
	if err == nil {
		err = cmd.Wait()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	outPut := outBuf.buf.Bytes()
	// 业务输出可能包含凭据，不能复制到可远程读取的 Agent 日志。
	logs.Infof("command finished, output bytes=%d, success=%t", len(outPut), err == nil)
	if err != nil {
		return outPut, err
	}

	return outPut, nil
}

func StartProcess(
	command string, args []string, workDir string,
	envMap map[string]string, runUser string,
) (int, error) {
	cmd := exec.Command(command)

	if len(args) > 0 {
		cmd.Args = append(cmd.Args, args...)
	}

	if workDir != "" {
		cmd.Dir = workDir
	}

	cmd.Env = envs.Envs()
	for k, v := range envMap {
		cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", k, v))
	}

	err := SetUser(cmd, runUser)
	if err != nil {
		logs.WithError(err).Error("set user failed")
		return -1, errors.New(
			fmt.Sprintf("%s, Please check [devops.slave.user] in the {agent_dir}/.agent.properties", err.Error()))
	}

	logs.Info("cmd.Path: ", cmd.Path)
	logs.Debug("cmd argument count: ", len(cmd.Args))
	logs.Info("cmd.workDir: ", cmd.Dir)
	logs.Info("runUser: ", runUser)

	err = process.StartCmd(cmd)
	if err != nil {
		return -1, err
	}
	return cmd.Process.Pid, nil
}
