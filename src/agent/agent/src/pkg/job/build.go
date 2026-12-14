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

package job

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/api"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/common/logs"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/common/utils/fileutil"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/envs"
	exitcode "github.com/TencentBlueKing/bk-ci/agent/src/pkg/exiterror"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/i18n"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/util/systemutil"
	"github.com/TencentBlueKing/bk-ci/agent/src/third_components"
)

type BuildTotalManagerType struct {
	// Lock 多协程修改时的执行锁，这个锁主要用来判断当前是否还有任务，所以添加了任务就可以解锁了
	Lock sync.Mutex
	// Upgrading 标识升级流程是否正在进行。升级期间拒绝新任务预占，避免重启中断新构建。
	Upgrading atomic.Bool
}

var BuildTotalManager *BuildTotalManagerType

func init() {
	BuildTotalManager = new(BuildTotalManagerType)
}

type buildSlotType int

const (
	buildTypeDocker buildSlotType = iota + 1
	buildTypeNormal
)

// CheckParallelTaskCount 按当前配置检查两类任务的剩余容量，普通构建需要计入已预占的槽位。
func CheckParallelTaskCount() (dockerCanRun bool, normalCanRun bool) {
	limits := config.Snapshot()
	dockerCap, normalCap := limits.DockerParallelTaskCount, limits.ParallelTaskCount
	return dockerCap == 0 || GBuildDockerManager.GetInstanceCount() < dockerCap,
		normalCap == 0 || GBuildManager.OccupiedCount() < normalCap
}

// runBuild 仅在 Worker 进程未启动时返回错误。启动后的执行结果通过 workerBuildFinish 上报。
func runBuild(buildInfo *api.ThirdPartyBuildInfo) error {
	defer func() {
		// 防止因为某种场景无法进入构建时也要删除预构建任务，防止产生干扰
		GBuildManager.DeletePreInstance(BuildKey(buildInfo))
	}()

	workDir := systemutil.GetWorkDir()
	agentJarPath := config.BuildAgentJarPath()
	if !fileutil.Exists(agentJarPath) {
		// #5806 尝试自愈
		upgradeWorkerFile := systemutil.GetUpgradeDir() + "/" + config.WorkAgentFile

		if fileutil.Exists(upgradeWorkerFile) {
			_, err := fileutil.CopyFile(upgradeWorkerFile, agentJarPath, true)
			upgradeWorkerFileVersion := third_components.Worker.DetectWorkerVersion()
			if err != nil || !strings.HasPrefix(upgradeWorkerFileVersion, "v") {
				// #5806 宽松判断合法的版本v开头
				errorMsg := i18n.Localize("AttemptToRestoreFailed", map[string]interface{}{
					"filename": agentJarPath,
					"dir":      workDir,
				})
				logs.Error(errorMsg)
				workerBuildFinish(buildInfo.ToFinish(false, errorMsg, api.RecoverRunFileErrorEnum))
				return fmt.Errorf("%s", errorMsg)
			} else { // #5806 替换后修正版本号
				if third_components.Worker.GetVersion() != upgradeWorkerFileVersion {
					third_components.Worker.SetVersion(upgradeWorkerFileVersion)
				}
			}
		} else {
			errorMsg := i18n.Localize("ExecutableFileMissing", map[string]interface{}{"filename": agentJarPath, "dir": workDir})
			logs.Error(errorMsg)
			workerBuildFinish(buildInfo.ToFinish(false, errorMsg, api.LoseRunFileErrorEnum))

			// 丢失 worker 添加退出码
			exitcode.AddExitError(exitcode.ExitNotWorker, errorMsg)
			return fmt.Errorf("%s", errorMsg)
		}
	}

	runUser := config.GAgentConfig.SlaveUser

	settings := config.Snapshot()
	goEnv := map[string]string{
		"DEVOPS_AGENT_VERSION":     config.AgentVersion,
		"DEVOPS_WORKER_VERSION":    third_components.Worker.GetVersion(),
		"DEVOPS_PROJECT_ID":        buildInfo.ProjectId,
		"DEVOPS_BUILD_ID":          buildInfo.BuildId,
		"DEVOPS_VM_SEQ_ID":         buildInfo.VmSeqId,
		"DEVOPS_SLAVE_VERSION":     third_components.Worker.GetVersion(), //deprecated
		"PROJECT_ID":               buildInfo.ProjectId,                  //deprecated
		"BUILD_ID":                 buildInfo.BuildId,                    //deprecated
		"VM_SEQ_ID":                buildInfo.VmSeqId,                    //deprecated
		"DEVOPS_FILE_GATEWAY":      settings.FileGateway,
		"DEVOPS_GATEWAY":           config.GetGateWay(),
		"BK_CI_LOCALE_LANGUAGE":    settings.Language,
		"DEVOPS_AGENT_JDK_8_PATH":  third_components.Jdk.Jdk8.GetJavaOrNull(),
		"DEVOPS_AGENT_JDK_17_PATH": third_components.Jdk.Jdk17.GetJavaOrNull(),
	}
	if envs.GApiEnvVars != nil {
		envs.GApiEnvVars.RangeDo(func(k, v string) bool {
			goEnv[k] = v
			return true
		})
	}
	// 使用 agent 当前识别的 IP，避免被同名下发变量覆盖。
	goEnv["BK_CI_AGENT_IP"] = config.GAgentEnv.GetAgentIp()
	// #5806 定义临时目录
	tmpDir, tmpMkErr := systemutil.MkBuildTmpDir()
	if tmpMkErr != nil {
		errMsg := i18n.Localize("CreateTmpDirectoryFailed", map[string]interface{}{"err": tmpMkErr.Error()})
		logs.Error(errMsg)
		workerBuildFinish(buildInfo.ToFinish(false, errMsg, api.MakeTmpDirErrorEnum))
		return tmpMkErr
	}

	if err := doBuild(buildInfo, tmpDir, workDir, goEnv, runUser); err != nil {
		return err
	}

	return nil
}

func getEncodedBuildInfo(buildInfo *api.ThirdPartyBuildInfo) string {
	strBuildInfo, _ := json.Marshal(buildInfo)
	return base64.StdEncoding.EncodeToString(strBuildInfo)
}

func executionCount(b *api.ThirdPartyBuildInfo) int {
	count := 1
	if b.ExecuteCount != nil && *b.ExecuteCount > 0 {
		count = *b.ExecuteCount
	}
	return count
}

// BuildKey 对齐服务端幂等键，多 VM 与重试分别占用槽位。
func BuildKey(b *api.ThirdPartyBuildInfo) string {
	return fmt.Sprintf("%s:%s:%d", b.BuildId, b.VmSeqId, executionCount(b))
}

func localVMKey(b *api.ThirdPartyBuildInfo) string {
	return fmt.Sprintf("%s_%d", b.VmSeqId, executionCount(b))
}

func workerBuildFinish(buildInfo *api.ThirdPartyBuildWithStatus) {
	if buildInfo == nil {
		logs.Warn("buildInfo not exist")
		return
	}
	// 启动失败时还没有 PID，完工回执同样会触发下一轮派发。
	GBuildManager.DeletePreInstance(BuildKey(&buildInfo.ThirdPartyBuildInfo))
	if !buildInfo.Success {
		notifyInfraFailure(buildInfo.DockerBuildInfo != nil, buildInfo)
	}

	// #5806 防止意外情况没有清理生成的脚本
	// 清理构建过程生成的文件
	if buildInfo.ToDelTmpFiles != nil {
		for _, filePath := range buildInfo.ToDelTmpFiles {
			e := fileutil.TryRemoveFile(filePath)
			logs.Info(fmt.Sprintf("build[%s] finish, delete:%s, err:%s", buildInfo.BuildId, filePath, e))
		}
	}

	// #7453 Agent build_tmp目录清理
	go checkAndDeleteBuildTmpFile()

	if buildInfo.Success {
		time.Sleep(8 * time.Second)
	}
	reportFinish(buildInfo)
}

// checkAndDeleteBuildTmpFile 删除可能因为进程中断导致的没有被删除的构建过程临时文件
// Job最长运行时间为7天，所以这里通过检查超过7天最后修改时间的文件
func checkAndDeleteBuildTmpFile() {
	// win只用检查build_tmp目录
	workDir := systemutil.GetWorkDir()
	dir := workDir + "/build_tmp"
	fss, err := os.ReadDir(dir)
	if err != nil {
		logs.Error("checkAndDeleteBuildTmpFile|read build_tmp dir error ", err)
		return
	}
	for _, f := range fss {
		if f.IsDir() {
			continue
		}
		// build_tmp 目录下的文件超过7天都清除掉
		removeFileThan7Days(dir, f)
	}

	// darwin和linux还有prepare 和start文件
	if !systemutil.IsWindows() {
		fss, err = os.ReadDir(workDir)
		if err != nil {
			logs.Error("checkAndDeleteBuildTmpFile|read worker dir error ", err)
			return
		}
		for _, f := range fss {
			if f.IsDir() {
				continue
			}
			if !(strings.HasPrefix(f.Name(), startScriptFilePrefix) && strings.HasSuffix(f.Name(), startScriptFileSuffix)) &&
				!(strings.HasPrefix(f.Name(), prepareStartScriptFilePrefix) &&
					strings.HasSuffix(f.Name(), prepareStartScriptFileSuffix)) {
				continue
			}
			removeFileThan7Days(workDir, f)
		}
	}
}

func removeFileThan7Days(dir string, f fs.DirEntry) {
	info, err := f.Info()
	if err != nil {
		logs.Error("removeFileThan7Days|read file info error ", "file: ", f.Name(), " error: ", err)
		return
	}
	if (time.Since(info.ModTime())) > 7*24*time.Hour {
		err = os.Remove(dir + "/" + f.Name())
		if err != nil {
			logs.Error("removeFileThan7Days|remove file error ", "file: ", f.Name(), " error: ", err)
		}
	}
}

const (
	errorMsgFileSuffix           = "build_msg.log"
	prepareStartScriptFilePrefix = "devops_agent_prepare_start"
	prepareStartScriptFileSuffix = ".sh"
	startScriptFilePrefix        = "devops_agent_start"
	startScriptFileSuffix        = ".sh"
)

// getWorkerErrorMsgFile 获取worker执行错误信息的日志文件
func getWorkerErrorMsgFile(buildId, vmSeqId string) string {
	return fmt.Sprintf("%s/build_tmp/%s_%s_%s",
		systemutil.GetWorkDir(), buildId, vmSeqId, errorMsgFileSuffix)
}

// getUnixWorkerPrepareStartScriptFile 获取unix系统，主要是darwin和linux的prepare start script文件
func getUnixWorkerPrepareStartScriptFile(projectId, buildId, vmSeqId string) string {
	return fmt.Sprintf("%s/%s_%s_%s_%s%s",
		systemutil.GetWorkDir(), prepareStartScriptFilePrefix, projectId, buildId, vmSeqId, prepareStartScriptFileSuffix)
}

// getUnixWorkerStartScriptFile 获取unix系统，主要是darwin和linux的prepare start script文件
func getUnixWorkerStartScriptFile(projectId, buildId, vmSeqId string) string {
	return fmt.Sprintf("%s/%s_%s_%s_%s%s",
		systemutil.GetWorkDir(), startScriptFilePrefix, projectId, buildId, vmSeqId, startScriptFileSuffix)
}

// CheckRunningJob 校验当前是否有正在跑的任务
func CheckRunningJob() bool {
	if v2InFlight.Load() != 0 || GBuildManager.GetPreInstancesCount() > 0 ||
		GBuildManager.GetInstanceCount() > 0 ||
		GBuildDockerManager.GetInstanceCount() > 0 {
		return true
	}
	return false
}
