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

package com.tencent.devops.environment.service.thirdpartyagent

import com.tencent.devops.common.api.enums.AgentStatus
import com.tencent.devops.common.api.pojo.agent.UpgradeItem
import com.tencent.devops.common.api.util.PageUtil
import com.tencent.devops.common.api.util.Watcher
import com.tencent.devops.common.client.Client
import com.tencent.devops.common.api.util.HashUtil
import com.tencent.devops.common.redis.RedisLock
import com.tencent.devops.common.redis.RedisOperation
import com.tencent.devops.environment.dao.thirdpartyagent.ThirdPartyAgentDao
import com.tencent.devops.environment.pojo.AgentUpgradeType
import com.tencent.devops.environment.pojo.enums.AgentType
import com.tencent.devops.environment.service.thirdpartyagent.upgrade.AgentPropsScope
import com.tencent.devops.environment.service.thirdpartyagent.upgrade.AgentScope
import com.tencent.devops.environment.service.thirdpartyagent.upgrade.ProjectScope
import com.tencent.devops.environment.service.thirdpartyagent.v2.AgentV2Hooks
import com.tencent.devops.model.environment.tables.records.TEnvironmentThirdpartyAgentRecord
import com.tencent.devops.project.api.service.ServiceProjectTagResource
import org.jooq.DSLContext
import org.slf4j.LoggerFactory
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.context.annotation.Lazy
import org.springframework.scheduling.annotation.Scheduled
import org.springframework.stereotype.Component
import kotlin.math.min

@Component
@Suppress("UNUSED", "LongParameterList", "ReturnCount")
class AgentUpgradeJob @Autowired constructor(
    private val redisOperation: RedisOperation,
    private val agentPropsScope: AgentPropsScope,
    private val agentScope: AgentScope,
    private val dslContext: DSLContext,
    private val thirdPartyAgentDao: ThirdPartyAgentDao,
    private val client: Client,
    private val projectScope: ProjectScope,
    @Lazy
    private val agentV2Hooks: AgentV2Hooks
) {
    companion object {
        private val logger = LoggerFactory.getLogger(AgentUpgradeJob::class.java)
        private const val LOCK_KEY = "env_cron_updateCanUpgradeAgentList"
        private const val MINUTES_10 = 600L
        private const val SECONDS_10 = 10000L
        private const val SECONDS_30 = 30000L
        private const val MAX_UPGRADE_AGENT_COUNT = 500 // 单次最大升级数量500，防止错误的配置导致超出系统承载能力
        private val okStatus = setOf(AgentStatus.IMPORT_OK)
    }

    @Scheduled(initialDelay = SECONDS_10, fixedDelay = SECONDS_30)
    fun updateCanUpgradeAgentList() {
        val watcher = Watcher("updateCanUpgradeAgentList")
        logger.debug("updateCanUpgradeAgentList start")
        watcher.start("try lock")
        val lock = RedisLock(redisOperation, lockKey = LOCK_KEY, expiredTimeInSeconds = MINUTES_10)
        try {
            if (!lock.tryLock()) {
                logger.debug("get lock failed, skip")
                return
            }
            watcher.start("get maxParallelCount")
            var maxParallelCount = agentPropsScope.getMaxParallelUpgradeCount()
            if (maxParallelCount < 1) {
                logger.debug("parallel count set to zero")
                agentScope.setCanUpgradeAgents(listOf())
                return
            }
            // 硬保护防止配置错误导致数量过大，引起系统过载
            maxParallelCount = min(maxParallelCount, MAX_UPGRADE_AGENT_COUNT)

            watcher.start("listCanUpdateAgents")
            val canUpgradeAgents = listCanUpdateAgents(maxParallelCount) ?: return

            if (canUpgradeAgents.isEmpty()) {
                agentScope.setCanUpgradeAgents(emptyList())
            } else {
                watcher.start("setCanUpgradeAgents")
                val targetAgentVer = agentPropsScope.getAgentVersion()
                val targetWorkerVer = agentPropsScope.getWorkerVersion()
                val maxAgentCount = agentScope.getAgentMaxUpgradeCount()
                val limitReached = maxAgentCount != null &&
                    thirdPartyAgentDao.countByMasterVersion(dslContext, targetAgentVer) >= maxAgentCount
                val v1Ids = agentV2Hooks.handleUpgradeSelection(
                    candidates = canUpgradeAgents,
                    targetAgentVer = targetAgentVer,
                    targetWorkerVer = targetWorkerVer,
                    upgradeItemResolver = { rec ->
                        buildUpgradeItemForRecord(rec, targetAgentVer, targetWorkerVer, limitReached)
                    }
                )
                agentScope.setCanUpgradeAgents(v1Ids)
            }
        } catch (ignore: Throwable) {
            logger.warn("update can upgrade agent list failed", ignore)
        } finally {
            lock.unlock()
            logger.info("updateCanUpgradeAgentList| $watcher")
        }
    }

    @Suppress("NestedBlockDepth", "LongMethod")
    private fun listCanUpdateAgents(maxParallelCount: Int): Collection<TEnvironmentThirdpartyAgentRecord>? {
        val currentVersion = agentPropsScope.getWorkerVersion().ifBlank {
            logger.warn("invalid server worker version")
            return null
        }

        val currentMasterVersion = agentPropsScope.getAgentVersion().ifBlank {
            logger.warn("invalid server agent version")
            return null
        }

        // Agent升级总数方便agent按批次升级
        val agentMaxUpgradeCount = agentScope.getAgentMaxUpgradeCount()
        val agentMasterUpgradeExceed = if (agentMaxUpgradeCount != null) {
            thirdPartyAgentDao.countByMasterVersion(dslContext, currentMasterVersion) >= agentMaxUpgradeCount
        } else {
            false
        }

        val priority = projectScope.fetchInPriorityUpgradeProject(AgentUpgradeType.GO_AGENT).toSet() +
            projectScope.fetchInPriorityUpgradeProject(AgentUpgradeType.WORKER)
        val routers = mutableMapOf<String, Boolean>()
        // 先扫优先项目，再补普通项目。过滤窗口内、暂停中的机器后才占用额度，游标始终随原始页推进。
        return selectUpgradeCandidates(maxParallelCount, priority, { projects, cursor ->
            thirdPartyAgentDao.listByStatusAndProjectGtId(
                dslContext, okStatus, projects, cursor, min(PageUtil.MAX_PAGE_SIZE, MAX_UPGRADE_AGENT_COUNT), null
            )
        }) { record ->
            val routed = record.agentType == AgentType.CREATE.name ||
                routers.getOrPut(record.projectId) { checkProjectRouter(record.projectId, false) }
            routed && checkCanUpgrade(currentMasterVersion, currentVersion, agentMasterUpgradeExceed, record) &&
                agentV2Hooks.canSelectUpgrade(record, currentMasterVersion, currentVersion)
        }
    }

    private fun checkProjectRouter(projectId: String, createMode: Boolean): Boolean {
        if (createMode) {
            // 创作流没有route tag先默认放开
            return true
        }
        return client.get(ServiceProjectTagResource::class).checkProjectRouter(projectId).data ?: false
    }

    @Suppress("ComplexMethod")
    private fun checkCanUpgrade(
        goAgentCurrentVersion: String,
        workCurrentVersion: String,
        agentMasterUpgradeExceed: Boolean,
        record: TEnvironmentThirdpartyAgentRecord
    ): Boolean {
        AgentUpgradeType.entries.forEach { type ->
            // Agent超过最大升级数量的不能升级
            if (type != AgentUpgradeType.WORKER && agentMasterUpgradeExceed) {
                return@forEach
            }
            // 校验这个项目下的这个类型是否可以升级
            if (!checkProjectUpgrade(record.projectId, type)) {
                return@forEach
            }
            val res = when (type) {
                AgentUpgradeType.GO_AGENT -> {
                    // 如果存在稳定版本则不参与升级
                    !agentPropsScope.checkInReleaseVersion(record.masterVersion?.trim().orEmpty()) &&
                            goAgentCurrentVersion.trim() != record.masterVersion?.trim().orEmpty()
                }

                AgentUpgradeType.WORKER -> {
                    workCurrentVersion.trim() != record.version?.trim().orEmpty()
                }

                AgentUpgradeType.JDK -> {
                    val props = agentPropsScope.parseAgentProps(record.agentProps) ?: return@forEach
                    val currentJdkVersion =
                        agentPropsScope.getJdkVersion(record.os, props.arch)?.ifBlank { null } ?: return@forEach
                    if (props.jdkVersion.isEmpty()) {
                        true
                    } else if (props.jdkVersion.size > 2) {
                        currentJdkVersion.trim() != props.jdkVersion.last().trim()
                    } else {
                        false
                    }
                }

                AgentUpgradeType.DOCKER_INIT_FILE -> {
                    val props = agentPropsScope.parseAgentProps(record.agentProps) ?: return@forEach
                    if (props.dockerInitFileInfo?.needUpgrade != true) {
                        return@forEach
                    }
                    val currentDockerInitFileMd5 = agentPropsScope.getDockerInitFileMd5(record.os)
                    if (currentDockerInitFileMd5.isNullOrBlank()) {
                        return@forEach
                    }
                    (props.dockerInitFileInfo.fileMd5.isNotBlank() &&
                            props.dockerInitFileInfo.fileMd5.trim() != currentDockerInitFileMd5.trim())
                }
            }
            if (res) {
                return true
            }
        }
        return false
    }

    /**
     * 校验这个agent所属的项目是否可以进行升级或者其他属性，只支持worker和agent设置，除worker外的类型都和agent设置走
     * @return true 可以升级 false 不能进行升级
     */
    private fun checkProjectUpgrade(projectId: String, type: AgentUpgradeType): Boolean {
        // 校验不升级项目，这些项目不参与Agent升级
        if (projectScope.checkDenyUpgradeProject(projectId, type)) {
            return false
        }
        // 校验是否在优先升级的项目列表中，如果不在里面并且优先升级项目的列表为空也允许Agent升级。
        return projectScope.checkInPriorityUpgradeProjectOrEmpty(projectId, type)
    }

    private fun buildUpgradeItemForRecord(
        record: TEnvironmentThirdpartyAgentRecord,
        goAgentCurrentVersion: String,
        workCurrentVersion: String,
        limitReached: Boolean
    ): UpgradeItem {
        val agentId = HashUtil.encodeLongId(record.id)
        fun allowed(type: AgentUpgradeType): Boolean =
            (type == AgentUpgradeType.WORKER || !limitReached) &&
                !agentScope.checkLockUpgrade(agentId, type) && checkProjectUpgrade(record.projectId, type)

        val props = agentPropsScope.parseAgentProps(record.agentProps)
        val upgradeAgent = allowed(AgentUpgradeType.GO_AGENT) &&
            !agentPropsScope.checkInReleaseVersion(record.masterVersion?.trim().orEmpty()) &&
            goAgentCurrentVersion.trim() != record.masterVersion?.trim().orEmpty()
        val upgradeWorker = allowed(AgentUpgradeType.WORKER) &&
            workCurrentVersion.trim() != record.version?.trim().orEmpty()
        val currentJdkVer = agentPropsScope.getJdkVersion(record.os, props?.arch)?.ifBlank { null }
        val upgradeJdk = currentJdkVer != null &&
            allowed(AgentUpgradeType.JDK) &&
            (props?.jdkVersion.isNullOrEmpty() ||
                ((props?.jdkVersion?.size ?: 0) > 2 && currentJdkVer.trim() != props!!.jdkVersion.last().trim()))
        val currentDockerMd5 = agentPropsScope.getDockerInitFileMd5(record.os)
        val upgradeDockerInit = !currentDockerMd5.isNullOrBlank() &&
            props?.dockerInitFileInfo?.needUpgrade == true &&
            props.dockerInitFileInfo.fileMd5.isNotBlank() &&
            props.dockerInitFileInfo.fileMd5.trim() != currentDockerMd5.trim() &&
            allowed(AgentUpgradeType.DOCKER_INIT_FILE)
        return UpgradeItem(
            agent = upgradeAgent,
            worker = upgradeWorker,
            jdk = upgradeJdk,
            dockerInitFile = upgradeDockerInit
        )
    }
}

internal fun selectUpgradeCandidates(
    limit: Int,
    priority: Set<String>,
    fetch: (Set<String>, Long) -> List<TEnvironmentThirdpartyAgentRecord>,
    eligible: (TEnvironmentThirdpartyAgentRecord) -> Boolean
): List<TEnvironmentThirdpartyAgentRecord> {
    val selected = mutableListOf<TEnvironmentThirdpartyAgentRecord>()
    for (projects in listOf(priority, emptySet()).distinct()) {
        var cursor = 0L
        while (selected.size < limit) {
            val page = fetch(projects, cursor)
            if (page.isEmpty() || page.last().id <= cursor) break
            cursor = page.last().id
            for (record in page) {
                if (projects.isEmpty() && record.projectId in priority) continue
                if (eligible(record)) selected.add(record)
                if (selected.size == limit) return selected
            }
        }
    }
    return selected
}
