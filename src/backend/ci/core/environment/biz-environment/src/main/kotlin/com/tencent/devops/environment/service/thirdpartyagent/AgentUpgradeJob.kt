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
import com.tencent.devops.environment.pojo.enums.AgentTransportMode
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
            val limit = min(agentPropsScope.getMaxParallelUpgradeCount(), MAX_UPGRADE_AGENT_COUNT)
            val routers = mutableMapOf<String, Boolean>()
            fun inRegion(record: TEnvironmentThirdpartyAgentRecord): Boolean =
                record.agentType == AgentType.CREATE.name ||
                    routers.getOrPut(record.projectId) {
                        client.get(ServiceProjectTagResource::class).checkProjectRouter(record.projectId).data ?: false
                    }
            val candidates = if (limit > 0) listCanUpdateAgents(limit, ::inRegion).orEmpty() else emptyList()
            // V1 轮询和 V2 推送分别检查同一份资格名单，推送前先发布本轮名单。
            agentScope.setCanUpgradeAgents(candidates.map { it.id })
            // 即使普通升级暂停，仍按原有分组件规则处理显式强升。
            agentV2Hooks.pushUpgrades(candidates, ::inRegion)
        } catch (ignore: Throwable) {
            logger.warn("update can upgrade agent list failed", ignore)
        } finally {
            lock.unlock()
            logger.info("updateCanUpgradeAgentList| $watcher")
        }
    }

    @Suppress("NestedBlockDepth", "LongMethod")
    private fun listCanUpdateAgents(
        maxParallelCount: Int,
        inRegion: (TEnvironmentThirdpartyAgentRecord) -> Boolean
    ): Collection<TEnvironmentThirdpartyAgentRecord>? {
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
        // 先扫优先项目，再补普通项目。游标始终随原始页推进。
        return selectUpgradeCandidates(maxParallelCount, priority, { projects, cursor ->
            thirdPartyAgentDao.listByStatusAndProjectGtId(
                dslContext, okStatus, projects, cursor, min(PageUtil.MAX_PAGE_SIZE, MAX_UPGRADE_AGENT_COUNT), null
            )
        }) { record ->
            // 两个协议只共享一次扫描和一份灰度额度，组件选择各自判断。
            inRegion(record) && if (AgentTransportMode.isV2(record.transportMode)) {
                agentV2Hooks.canSelectUpgrade(record, currentMasterVersion, currentVersion, agentMasterUpgradeExceed)
            } else {
                checkV1Upgrade(currentMasterVersion, currentVersion, agentMasterUpgradeExceed, record)
            }
        }
    }

    @Suppress("ComplexMethod")
    private fun checkV1Upgrade(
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
            if (projectScope.checkDenyUpgradeProject(record.projectId, type) ||
                !projectScope.checkInPriorityUpgradeProjectOrEmpty(record.projectId, type)
            ) {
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
                        // checkUpgradeNew 使用第三段 JDK 版本。
                        currentJdkVersion.trim() != props.jdkVersion[2].trim()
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
                    props.dockerInitFileInfo.fileMd5.isNotBlank() &&
                        props.dockerInitFileInfo.fileMd5.trim() != currentDockerInitFileMd5.trim()
                }
            }
            // 两种协议共用有限的候选名单。只检查需要更新的组件，锁住 Go 时仍可升级 Worker。
            if (res && !agentScope.checkLockUpgrade(HashUtil.encodeLongId(record.id), type)) {
                return true
            }
        }
        return false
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
