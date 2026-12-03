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

import com.tencent.devops.common.api.pojo.agent.UpgradeItem
import com.tencent.devops.common.api.util.HashUtil
import com.tencent.devops.environment.dao.thirdpartyagent.ThirdPartyAgentDao
import com.tencent.devops.environment.pojo.enums.AgentTransportMode
import com.tencent.devops.environment.pojo.thirdpartyagent.ThirdPartyAgentPipeline
import com.tencent.devops.model.environment.tables.records.TEnvironmentThirdpartyAgentRecord
import com.tencent.devops.environment.dao.thirdpartyagent.ThirdPartyAgentPipelineDao
import com.tencent.devops.environment.pojo.thirdpartyagent.pipeline.PipelineStatus
import jakarta.annotation.PreDestroy
import java.util.concurrent.ArrayBlockingQueue
import java.util.concurrent.ThreadPoolExecutor
import java.util.concurrent.TimeUnit
import java.util.concurrent.ConcurrentHashMap
import org.jooq.DSLContext
import org.slf4j.LoggerFactory
import org.springframework.boot.autoconfigure.condition.ConditionalOnProperty
import org.springframework.stereotype.Component

/**
 * environment 微服务对存量代码暴露的极薄钩子接口（对应 RFC §4.5）。
 * 当 `agent.v2.enabled=false` 时注入空实现，确保老链路 0 影响、一键退回。
 */
interface AgentV2Hooks {
    fun onV1VersionReported(record: TEnvironmentThirdpartyAgentRecord) = Unit
    fun shouldSkipV1HeartbeatCheck(record: TEnvironmentThirdpartyAgentRecord): Boolean
    fun onV1AgentStartup(record: TEnvironmentThirdpartyAgentRecord)
    fun pushConfigUpdate(records: Collection<TEnvironmentThirdpartyAgentRecord>)
    fun pushConfigUpdateByAgentIds(projectId: String, agentIds: Set<Long>)
    fun onAgentsDeleted(records: Collection<TEnvironmentThirdpartyAgentRecord>)
    fun pushPipelineIfV2(record: TEnvironmentThirdpartyAgentRecord, pipeline: ThirdPartyAgentPipeline)
    fun canSelectUpgrade(
        record: TEnvironmentThirdpartyAgentRecord,
        agentVersion: String,
        workerVersion: String
    ): Boolean = true
    fun handleUpgradeSelection(
        candidates: Collection<TEnvironmentThirdpartyAgentRecord>,
        targetAgentVer: String,
        targetWorkerVer: String,
        upgradeItemResolver: (TEnvironmentThirdpartyAgentRecord) -> UpgradeItem
    ): List<Long>
}

@Component
@ConditionalOnProperty(prefix = "agent.v2", name = ["enabled"], havingValue = "false")
class NoopAgentV2Hooks : AgentV2Hooks {
    override fun shouldSkipV1HeartbeatCheck(record: TEnvironmentThirdpartyAgentRecord): Boolean = false
    override fun onV1AgentStartup(record: TEnvironmentThirdpartyAgentRecord) {
        record.transportMode = AgentTransportMode.HTTP_V1.name
    }
    override fun pushConfigUpdate(records: Collection<TEnvironmentThirdpartyAgentRecord>) = Unit
    override fun pushConfigUpdateByAgentIds(projectId: String, agentIds: Set<Long>) = Unit
    override fun onAgentsDeleted(records: Collection<TEnvironmentThirdpartyAgentRecord>) = Unit
    override fun pushPipelineIfV2(record: TEnvironmentThirdpartyAgentRecord, pipeline: ThirdPartyAgentPipeline) = Unit
    override fun handleUpgradeSelection(
        candidates: Collection<TEnvironmentThirdpartyAgentRecord>,
        targetAgentVer: String,
        targetWorkerVer: String,
        upgradeItemResolver: (TEnvironmentThirdpartyAgentRecord) -> UpgradeItem
    ): List<Long> = candidates.map { it.id }
}

@Component
@ConditionalOnProperty(prefix = "agent.v2", name = ["enabled"], havingValue = "true", matchIfMissing = true)
class DefaultAgentV2Hooks(
    private val dslContext: DSLContext,
    private val thirdPartyAgentDao: ThirdPartyAgentDao,
    private val gatewayClient: AgentGatewayClient,
    private val controlService: AgentV2ControlService,
    private val pipelineDao: ThirdPartyAgentPipelineDao,
    private val upgradeAttemptTracker: AgentUpgradeAttemptTracker
) : AgentV2Hooks {

    // 仅保留一批待发送的任务，慢网关不会阻塞 V1 名单刷新。
    private val inFlight = ConcurrentHashMap.newKeySet<String>()

    override fun canSelectUpgrade(
        record: TEnvironmentThirdpartyAgentRecord,
        agentVersion: String,
        workerVersion: String
    ): Boolean {
        val agentId = HashUtil.encodeLongId(record.id)
        if (AgentTransportMode.isV2(record.transportMode) &&
            (!gatewayClient.isConfigured() || agentId in inFlight)
        ) return false
        return upgradeAttemptTracker.evaluateBeforeUpgrade(
            agentId, record.masterVersion, record.version, agentVersion, workerVersion
        )
    }

    private val executor = ThreadPoolExecutor(8, 8, 0L, TimeUnit.SECONDS, ArrayBlockingQueue(500))

    @PreDestroy
    fun shutdown() {
        executor.shutdown()
    }

    override fun shouldSkipV1HeartbeatCheck(record: TEnvironmentThirdpartyAgentRecord): Boolean {
        return AgentTransportMode.isV2(record.transportMode)
    }

    override fun onV1AgentStartup(record: TEnvironmentThirdpartyAgentRecord) {
        onV1VersionReported(record)
        if (AgentTransportMode.isV2(record.transportMode)) {
            record.transportMode = AgentTransportMode.HTTP_V1.name
        }
    }

    override fun onV1VersionReported(record: TEnvironmentThirdpartyAgentRecord) {
        runCatching {
            upgradeAttemptTracker.onVersionReported(
                HashUtil.encodeLongId(record.id), record.masterVersion, record.version
            )
        }.onFailure { logger.warn("Cannot confirm V1 upgrade version for agent {}", record.id, it) }
    }

    override fun pushConfigUpdate(records: Collection<TEnvironmentThirdpartyAgentRecord>) {
        if (!gatewayClient.isConfigured()) {
            return
        }
        val items = records.filter { AgentTransportMode.isV2(it.transportMode) }.map { rec ->
            AgentGatewayClient.GatewayPushItem(
                projectId = rec.projectId,
                agentId = HashUtil.encodeLongId(rec.id),
                method = METHOD_SYS_CONFIG_UPDATE,
                params = controlService.buildConfigPayload(rec)
            )
        }
        if (items.isNotEmpty()) {
            gatewayClient.pushBatch(items)
        }
    }

    override fun pushConfigUpdateByAgentIds(projectId: String, agentIds: Set<Long>) {
        if (agentIds.isEmpty() || !gatewayClient.isConfigured()) {
            return
        }
        val records = thirdPartyAgentDao.getAgentByAgentIds(dslContext, agentIds, projectId)
        pushConfigUpdate(records)
    }

    override fun onAgentsDeleted(records: Collection<TEnvironmentThirdpartyAgentRecord>) {
        if (!gatewayClient.isConfigured()) {
            return
        }
        records.forEach { rec ->
            val agentId = HashUtil.encodeLongId(rec.id)
            try {
                if (AgentTransportMode.isV2(rec.transportMode)) {
                    val resp = gatewayClient.invoke(
                        rec.projectId, agentId, METHOD_SYS_UNINSTALL, emptyMap<String, Any>(), 3000L
                    )
                    if (resp.code != AgentGatewayClient.CODE_OK) {
                        logger.warn("uninstall unconfirmed agentId={} code={}", agentId, resp.code)
                    }
                }
            } finally {
                gatewayClient.revokeAgent(agentId, "agent_deleted")
            }
        }
    }

    override fun pushPipelineIfV2(record: TEnvironmentThirdpartyAgentRecord, pipeline: ThirdPartyAgentPipeline) {
        if (!AgentTransportMode.isV2(record.transportMode) || !gatewayClient.isConfigured()) {
            return
        }
        val agentHashId = HashUtil.encodeLongId(record.id)
        val resp = gatewayClient.invoke(
            projectId = record.projectId,
            agentId = agentHashId,
            method = METHOD_CI_PIPELINE_EXEC,
            paramsObj = pipeline,
            timeoutMs = 10000L
        )
        if (resp.code != AgentGatewayClient.CODE_OK) {
            // 只结束尚未执行的记录，防止覆盖已到达的 Worker 回调。
            pipelineDao.failPending(dslContext, HashUtil.decodeIdToLong(pipeline.seqId), resp.errorMsg.orEmpty())
            logger.warn("V2 push pipeline to agent($agentHashId) returned code=${resp.code} msg=${resp.errorMsg}")
        }
    }

    override fun handleUpgradeSelection(
        candidates: Collection<TEnvironmentThirdpartyAgentRecord>,
        targetAgentVer: String,
        targetWorkerVer: String,
        upgradeItemResolver: (TEnvironmentThirdpartyAgentRecord) -> UpgradeItem
    ): List<Long> {
        val v1Ids = mutableListOf<Long>()
        candidates.forEach { rec ->
            val agentHashId = HashUtil.encodeLongId(rec.id)
            if (!AgentTransportMode.isV2(rec.transportMode)) {
                v1Ids.add(rec.id)
                return@forEach
            }
            if (!gatewayClient.isConfigured()) {
                return@forEach
            }
            val item = upgradeItemResolver(rec)
            if (!item.agent && !item.worker && !item.jdk && !item.dockerInitFile) {
                return@forEach
            }
            if (!inFlight.add(agentHashId)) return@forEach
            try {
                executor.execute {
                    try {
                        val resp = gatewayClient.invoke(
                            rec.projectId, agentHashId, METHOD_CI_UPGRADE_START, item, 10000L
                        )
                        if (resp.code == AgentGatewayClient.CODE_OK &&
                            resp.data?.path("status")?.asText() == "ACCEPTED" &&
                            (item.agent || item.worker)
                        ) {
                            upgradeAttemptTracker.recordDispatched(
                                agentHashId,
                                if (item.agent) targetAgentVer else "",
                                if (item.worker) targetWorkerVer else ""
                            )
                        }
                    } catch (ex: Exception) {
                        logger.warn("V2 upgrade failed agentId={}", agentHashId, ex)
                    } finally {
                        inFlight.remove(agentHashId)
                    }
                }
            } catch (ex: java.util.concurrent.RejectedExecutionException) {
                inFlight.remove(agentHashId)
                logger.warn("V2 upgrade queue full, retry next scan")
            }
        }
        return v1Ids
    }

    companion object {
        private val logger = LoggerFactory.getLogger(DefaultAgentV2Hooks::class.java)
        private const val METHOD_SYS_CONFIG_UPDATE = "sys.config_update"
        private const val METHOD_SYS_UNINSTALL = "sys.uninstall"
        private const val METHOD_CI_PIPELINE_EXEC = "ci.pipeline.exec"
        private const val METHOD_CI_UPGRADE_START = "ci.upgrade.start"
    }
}
