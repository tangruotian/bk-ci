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

package com.tencent.devops.environment.service.thirdpartyagent.v2

import com.github.benmanes.caffeine.cache.Caffeine
import com.github.benmanes.caffeine.cache.LoadingCache
import com.tencent.devops.common.api.pojo.agent.UpgradeItem
import com.tencent.devops.common.api.util.HashUtil
import com.tencent.devops.environment.dao.thirdpartyagent.v2.AgentV2Dao
import com.tencent.devops.environment.model.AgentProps
import com.tencent.devops.environment.pojo.AgentUpgradeType
import com.tencent.devops.environment.service.thirdpartyagent.upgrade.AgentPropsScope
import com.tencent.devops.environment.service.thirdpartyagent.upgrade.AgentScope
import com.tencent.devops.environment.service.thirdpartyagent.upgrade.ProjectScope
import com.tencent.devops.model.environment.tables.records.TEnvironmentThirdpartyAgentRecord
import java.time.Duration
import org.jooq.DSLContext
import org.springframework.stereotype.Service

// 共享升级配置、额度和名单，V2 独立判断是否入选，以及实际推送哪些组件。
@Service
class V2UpgradePolicy(
    private val dslContext: DSLContext,
    private val dao: AgentV2Dao,
    private val agentPropsScope: AgentPropsScope,
    private val agentScope: AgentScope,
    private val projectScope: ProjectScope
) {
    private val versionCounts: LoadingCache<String, Long> = Caffeine.newBuilder()
        .maximumSize(10)
        .expireAfterWrite(Duration.ofSeconds(5))
        .build { version -> dao.countByMasterVersion(dslContext, version) }

    // 每轮预算使用最新统计，随后 5 秒内的发送复核直接复用这次查询。
    fun refreshVersionCount(version: String): Long =
        dao.countByMasterVersion(dslContext, version).also { versionCounts.put(version, it) }

    private fun allowed(project: String, type: AgentUpgradeType): Boolean =
        !projectScope.checkDenyUpgradeProject(project, type) &&
            projectScope.checkInPriorityUpgradeProjectOrEmpty(project, type)

    // 只为普通 V1 Go 升级预留名额，避免把同一份额度再推给 V2。
    fun reservesGoUpgradeSlot(record: TEnvironmentThirdpartyAgentRecord, target: String): Boolean {
        if (target.isBlank() || record.masterVersion == target ||
            agentPropsScope.checkInReleaseVersion(record.masterVersion.orEmpty())
        ) return false
        val id = HashUtil.encodeLongId(record.id)
        val type = AgentUpgradeType.GO_AGENT
        return !agentScope.checkLockUpgrade(id, type) && !agentScope.checkForceUpgrade(id, type) &&
            allowed(record.projectId, type)
    }

    // 符合普通条件的强升机器仍占候选名额。名单外的强升目标由推送端另行补齐。
    fun isCandidate(
        record: TEnvironmentThirdpartyAgentRecord,
        agentVersion: String,
        workerVersion: String,
        limitReached: Boolean
    ): Boolean {
        val props by lazy(LazyThreadSafetyMode.NONE) { agentPropsScope.parseAgentProps(record.agentProps) }
        return AgentUpgradeType.entries.any { type ->
            if (limitReached && type != AgentUpgradeType.WORKER) return@any false
            if (!allowed(record.projectId, type)) return@any false
            val changed = when (type) {
                AgentUpgradeType.GO_AGENT -> {
                    val current = record.masterVersion?.trim().orEmpty()
                    !agentPropsScope.checkInReleaseVersion(current) && agentVersion.trim() != current
                }
                AgentUpgradeType.WORKER -> workerVersion.trim() != record.version?.trim().orEmpty()
                AgentUpgradeType.JDK -> {
                    val info = props ?: return@any false
                    needsJdk(agentPropsScope.getJdkVersion(record.os, info.arch), info.jdkVersion)
                }
                AgentUpgradeType.DOCKER_INIT_FILE -> {
                    // 没有轮询，首次缺少 Docker 初始化文件也需要主动推送。
                    val docker = props?.dockerInitFileInfo ?: return@any false
                    if (!docker.needUpgrade) return@any false
                    val md5 = agentPropsScope.getDockerInitFileMd5(record.os)
                    !md5.isNullOrBlank() && md5.trim() != docker.fileMd5.trim()
                }
            }
            changed && !agentScope.checkLockUpgrade(HashUtil.encodeLongId(record.id), type)
        }
    }

    private fun needsJdk(target: String?, current: List<String>?): Boolean =
        !target.isNullOrBlank() && (current.isNullOrEmpty() ||
            (current.size > 2 && target.trim() != current[2].trim()))

    // 异步队列中的配置可能已更新。锁定优先于强升，Worker 有独立的项目名单和额度。
    fun components(
        record: TEnvironmentThirdpartyAgentRecord,
        id: String,
        props: AgentProps?
    ): UpgradeItem {
        val worker = agentPropsScope.getWorkerVersion()
        val agent = agentPropsScope.getAgentVersion()
        val jdk = agentPropsScope.getJdkVersion(record.os, props?.arch)
        val docker = agentPropsScope.getDockerInitFileMd5(record.os)
        val dockerInfo = props?.dockerInitFileInfo
        val listed = agentScope.checkCanUpgrade(id)
        val goAllowed by lazy(LazyThreadSafetyMode.NONE) {
            allowed(record.projectId, AgentUpgradeType.GO_AGENT) &&
                (agentScope.getAgentMaxUpgradeCount()?.let { versionCounts.get(agent) < it } ?: true)
        }
        fun selected(type: AgentUpgradeType): Boolean = when {
            agentScope.checkLockUpgrade(id, type) -> false
            agentScope.checkForceUpgrade(id, type) -> true
            !listed -> false
            type == AgentUpgradeType.WORKER -> allowed(record.projectId, type)
            else -> goAllowed
        }

        return UpgradeItem(
            agent = agent.isNotBlank() && agent != record.masterVersion &&
                !agentPropsScope.checkInReleaseVersion(record.masterVersion) && selected(AgentUpgradeType.GO_AGENT),
            worker = worker.isNotBlank() && worker != record.version && selected(AgentUpgradeType.WORKER),
            jdk = needsJdk(jdk, props?.jdkVersion) && selected(AgentUpgradeType.JDK),
            dockerInitFile = !docker.isNullOrBlank() && dockerInfo?.needUpgrade == true &&
                docker != dockerInfo.fileMd5 && selected(AgentUpgradeType.DOCKER_INIT_FILE)
        )
    }
}
