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

package upgrade

import (
	"os"
	"slices"
	"sync"
	"time"

	"github.com/pkg/errors"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/api"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/common/logs"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/common/utils/fileutil"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/job"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/upgrade/download"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/util/systemutil"
	"github.com/TencentBlueKing/bk-ci/agent/src/third_components"
)

// DockerFileMd5 缓存，用来计算md5
var DockerFileMd5 struct {
	// 未开启docker构建的机器不用计算md5
	NeedUpgrade bool
	FileModTime time.Time
	Md5         string
}

// 升级分为两个阶段，下载和升级，每个阶段都可能存在不升级的情况，这里用一个对象保证生命周期统一
type upgradeItems api.UpgradeItem

func (u *upgradeItems) NoChange() bool {
	return !u.Agent && !u.Worker && !u.Jdk && !u.DockerInitFile
}

var versionsMu sync.Mutex

// CurrentVersions 注册、状态和升级使用同一份本机版本信息。序列化 Docker 摘要缓存更新。
func CurrentVersions() api.UpgradeInfo {
	versionsMu.Lock()
	defer versionsMu.Unlock()
	v := api.UpgradeInfo{GoAgentVersion: config.AgentVersion}
	if third_components.Worker != nil {
		if _, err := os.Stat(config.BuildAgentJarPath()); !os.IsNotExist(err) {
			v.WorkerVersion = third_components.Worker.GetVersion()
		}
	}
	if config.GAgentConfig == nil {
		return v
	}
	if third_components.Jdk != nil {
		_ = third_components.Jdk.Jdk17.SyncJdkVersion()
		v.JdkVersion = third_components.Jdk.Jdk17.GetVersion()
	}
	_ = SyncDockerInitFileMd5()
	v.DockerInitFileInfo = api.DockerInitFileInfo{FileMd5: DockerFileMd5.Md5, NeedUpgrade: DockerFileMd5.NeedUpgrade}
	return v
}

// 只核对本次要更新的组件，其他组件发生变化不影响升级。
func stale(item api.UpgradeItem, expected, current api.UpgradeInfo) bool {
	return item.Agent && expected.GoAgentVersion != current.GoAgentVersion ||
		item.Worker && expected.WorkerVersion != current.WorkerVersion ||
		item.Jdk && !slices.Equal(expected.JdkVersion, current.JdkVersion) ||
		item.DockerInitFile && expected.DockerInitFileInfo != current.DockerInitFileInfo
}

// TryStartUpgrade 与构建接单共用互斥锁，确认占用后才返回 ACCEPTED。
// 沿用原下载、替换和完工流程，无需 Agent 轮询升级。
func TryStartUpgrade(item api.UpgradeItem, expected *api.UpgradeInfo, report func()) string {
	items := upgradeItems(item)
	if items.NoChange() {
		return "NO_CHANGE"
	}
	if config.IsDebug || !job.BuildTotalManager.Lock.TryLock() {
		return "BUSY_BUILDING"
	}
	started := false
	defer func() {
		if !started {
			job.BuildTotalManager.Lock.Unlock()
		}
	}()
	if job.CheckRunningJob() || job.BuildTotalManager.Upgrading.Load() {
		return "BUSY_BUILDING"
	}
	if expected != nil && stale(item, *expected, CurrentVersions()) {
		if report != nil {
			report()
		}
		return "STALE_VERSION"
	}
	job.BuildTotalManager.Upgrading.Store(true)
	started = true
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logs.Errorf("upgrade panic: %v", r)
			}
		}()
		defer func() {
			job.BuildTotalManager.Upgrading.Store(false)
			job.BuildTotalManager.Lock.Unlock()
			if report != nil {
				report()
			}
		}()
		runUpgrade(&items)
	}()
	return "ACCEPTED"
}

// runUpgrade 只处理已取得升级锁的任务。下载失败和本地已是目标版本的回执不同。
func runUpgrade(upItems *upgradeItems) {
	success := false
	defer func() {
		_, _ = api.FinishUpgrade(success)
		logs.Info("agentUpgrade|report upgrade finish: ", success)
	}()

	// 下载升级文件
	logs.Infof("agentUpgrade|download upgrade files start %+v", upItems)
	downloaded := downloadUpgradeFiles(upItems)
	if upItems.NoChange() {
		logs.Infof("agentUpgrade|nothing to replace, downloaded=%v", downloaded)
		success = downloaded
		return
	}

	// 升级逻辑
	logs.Infof("agentUpgrade|download upgrade files done %+v", upItems)
	err := DoUpgradeOperation(upItems)
	if err != nil {
		logs.WithError(err).Error("agentUpgrade|do upgrade operation failed")
	} else {
		success = downloaded
	}
}

func SyncDockerInitFileMd5() error {
	if !config.Snapshot().EnableDockerBuild {
		DockerFileMd5.NeedUpgrade = false
		return nil
	}

	DockerFileMd5.NeedUpgrade = true

	filePath := config.GetDockerInitFilePath()

	stat, err := os.Stat(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			logs.Warn("syncDockerInitFileMd5 no docker init file find", err)
			DockerFileMd5.Md5 = ""
			return nil
		}
		return errors.Wrap(err, "agent check docker init file error")
	}
	nowModTime := stat.ModTime()

	if DockerFileMd5.Md5 == "" {
		DockerFileMd5.Md5, err = fileutil.GetFileMd5(filePath)
		if err != nil {
			DockerFileMd5.Md5 = ""
			return errors.Wrapf(err, "agent get docker init file %s md5 error", filePath)
		}
		DockerFileMd5.FileModTime = nowModTime
		return nil
	}

	if nowModTime == DockerFileMd5.FileModTime {
		return nil
	}

	DockerFileMd5.Md5, err = fileutil.GetFileMd5(filePath)
	if err != nil {
		DockerFileMd5.Md5 = ""
		return errors.Wrapf(err, "agent get docker init file %s md5 error", filePath)
	}
	DockerFileMd5.FileModTime = nowModTime
	return nil
}

// downloadUpgradeFiles 保留成功下载的组件，部分下载失败仍执行其余替换，但整次升级报告失败。
func downloadUpgradeFiles(item *upgradeItems) bool {
	workDir := systemutil.GetWorkDir()
	upgradeDir := systemutil.GetUpgradeDir()
	if err := os.MkdirAll(upgradeDir, os.ModePerm); err != nil {
		logs.WithError(err).Error("create upgrade dir failed")
		*item = upgradeItems{}
		return false
	}
	ok := true
	if item.Agent {
		changed, err := downloadUpgradeAgent(workDir, upgradeDir)
		item.Agent = changed
		ok = err == nil
	}
	if item.Worker {
		changed, err := downloadUpgradeWorker(workDir, upgradeDir)
		item.Worker = changed
		ok = ok && err == nil
	}
	if item.Jdk {
		item.Jdk = downloadUpgradeJdk(upgradeDir)
		ok = ok && item.Jdk
	}
	if item.DockerInitFile {
		item.DockerInitFile = downloadUpgradeDockerInit(upgradeDir)
		ok = ok && item.DockerInitFile
	}
	return ok
}

func downloadUpgradeAgent(workDir, upgradeDir string) (bool, error) {
	// #4686 devopsDaemon 暂时不考虑单独的替换升级，windows 无法自动升级，仅当devopsAgent有变化时升级。
	logs.Info("agentUpgrade|download upgrader start")
	_, err := download.DownloadUpgradeFile(upgradeDir)
	if err != nil {
		logs.WithError(err).Error("agentUpgrade|download upgrader failed")
		return false, err
	}
	logs.Info("agentUpgrade|download upgrader done")

	logs.Info("agentUpgrade|download daemon start")
	newDaemonMd5, err := download.DownloadDaemonFile(upgradeDir)
	if err != nil {
		logs.WithError(err).Error("agentUpgrade|download daemon failed")
		return false, err
	}
	logs.Info("agentUpgrade|download daemon done")

	logs.Info("agentUpgrade|download agent start")
	newAgentMd5, err := download.DownloadAgentFile(upgradeDir)
	if err != nil {
		logs.Error("agentUpgrade|download agent failed", err)
		return false, err
	}
	logs.Info("agentUpgrade|download agent done")

	daemonMd5, err := fileutil.GetFileMd5(workDir + "/" + config.GetClientDaemonFile())
	if err != nil {
		logs.Error("agentUpgrade|check daemon md5 failed", err)
		return false, err
	}
	agentMd5, err := fileutil.GetFileMd5(workDir + "/" + config.GetClienAgentFile())
	if err != nil {
		logs.Error("agentUpgrade|check agent md5 failed", err)
		return false, err
	}

	logs.Info("agentUpgrade|newDaemonMd5=" + newDaemonMd5 + ",daemonMd5=" + daemonMd5)
	logs.Info("agentUpgrade|newAgentMd5=" + newAgentMd5 + ",agentMd5=" + agentMd5)

	// #5806 增强检测版本，防止下载出错的情况下，意外被替换
	agentVersion := config.DetectAgentVersionByDir(systemutil.GetUpgradeDir())
	if agentVersion == "" {
		return false, errors.New("invalid candidate agent version")
	}
	return agentMd5 != newAgentMd5, nil
}

func downloadUpgradeWorker(workDir, upgradeDir string) (bool, error) {
	logs.Info("agentUpgrade|download worker start")
	newWorkerMd5, err := api.DownloadUpgradeFile("jar/"+config.WorkAgentFile, upgradeDir+"/"+config.WorkAgentFile)
	if err != nil {
		logs.Error("agentUpgrade|download worker failed", err)
		return false, err
	}
	logs.Info("agentUpgrade|download worker done")

	workerMd5, err := fileutil.GetFileMd5(workDir + "/" + config.WorkAgentFile)
	if err != nil {
		logs.Error("agentUpgrade|check worker md5 failed", err)
		return false, err
	}

	logs.Info("agentUpgrade|newWorkerMd5=" + newWorkerMd5 + ",workerMd5=" + workerMd5)

	workerVersion := third_components.Worker.DetectWorkerVersionByDir(systemutil.GetUpgradeDir())
	if workerVersion == "" {
		return false, errors.New("invalid candidate worker version")
	}
	return workerMd5 != newWorkerMd5, nil
}

func downloadUpgradeJdk(upgradeDir string) (jdkChanged bool) {
	logs.Info("agentUpgrade|download jdk start")
	_, err := download.DownloadJdkFile(upgradeDir)
	if err != nil {
		logs.Error("agentUpgrade|download jdk failed", err)
		return false
	}
	logs.Info("agentUpgrade|download jdk done")

	return true
}

func downloadUpgradeDockerInit(upgradeDir string) bool {
	logs.Info("agentUpgrade|download docker init shell start")
	_, err := download.DownloadDockerInitFile(upgradeDir)
	if err != nil {
		logs.Error("agentUpgrade|download docker init shell failed", err)
		return false
	}
	logs.Info("agentUpgrade|download docker init shell done")

	return true
}
