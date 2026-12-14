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
import com.tencent.devops.common.api.enums.AgentStatus
import com.tencent.devops.common.api.util.HashUtil
import com.tencent.devops.common.redis.RedisOperation
import com.tencent.devops.environment.dao.thirdpartyagent.v2.AgentV2Dao
import com.tencent.devops.environment.dao.thirdpartyagent.v2.AgentV2PipelineDao
import com.tencent.devops.environment.pojo.AgentUpgradeType
import com.tencent.devops.environment.pojo.enums.AgentTransportMode
import com.tencent.devops.environment.pojo.thirdpartyagent.ThirdPartyAgentUpgradeByVersionInfo
import com.tencent.devops.environment.pojo.thirdpartyagent.pipeline.CommandPipeline
import com.tencent.devops.environment.pojo.thirdpartyagent.pipeline.CommandPipelineCreate
import com.tencent.devops.environment.pojo.thirdpartyagent.pipeline.FilePipeline
import com.tencent.devops.environment.pojo.thirdpartyagent.pipeline.FilePipelineCreate
import com.tencent.devops.environment.pojo.thirdpartyagent.pipeline.PipelineCreate
import com.tencent.devops.environment.pojo.thirdpartyagent.pipeline.PipelineType
import com.tencent.devops.environment.pojo.v2.AgentUpgradeMarker
import com.tencent.devops.environment.service.thirdpartyagent.upgrade.AgentPropsScope
import com.tencent.devops.environment.service.thirdpartyagent.upgrade.AgentScope
import com.tencent.devops.model.environment.tables.records.TEnvironmentThirdpartyAgentRecord
import jakarta.annotation.PreDestroy
import java.util.concurrent.ArrayBlockingQueue
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.ThreadPoolExecutor
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger
import org.jooq.DSLContext
import org.slf4j.LoggerFactory
import org.springframework.boot.autoconfigure.condition.ConditionalOnProperty
import org.springframework.stereotype.Component

/**
 * environment 微服务对存量代码暴露的极薄钩子接口（对应 RFC §4.5）。
 * 关闭 V2 钩子仅停止相应后台动作，已安装的 V2 Agent 不会自动恢复 HTTP 轮询。
 */
interface AgentV2Hooks {
    fun excludeV2FromHeartbeat(): Boolean = false
    fun pushConfigUpdateByNode(projectId: String, nodeId: Long) = Unit
    fun pushGatewayConfig(agentIds: List<Long>) = Unit
    fun pushConfigUpdateByAgentIds(projectId: String, agentIds: Set<Long>)
    fun onAgentsDeleted(records: Collection<TEnvironmentThirdpartyAgentRecord>)
    fun pushPipelineIfV2(record: TEnvironmentThirdpartyAgentRecord, seqId: Long, create: PipelineCreate)
    fun canSelectUpgrade(
        record: TEnvironmentThirdpartyAgentRecord,
        agentVersion: String,
        workerVersion: String,
        limitReached: Boolean
    ): Boolean = false
    fun pushUpgrades(
        candidates: Collection<TEnvironmentThirdpartyAgentRecord>,
        inRegion: (TEnvironmentThirdpartyAgentRecord) -> Boolean
    ) = Unit
}

@Component
@ConditionalOnProperty(prefix = "agent.v2", name = ["enabled"], havingValue = "false")
class NoopAgentV2Hooks : AgentV2Hooks {
    override fun pushConfigUpdateByAgentIds(projectId: String, agentIds: Set<Long>) = Unit
    override fun onAgentsDeleted(records: Collection<TEnvironmentThirdpartyAgentRecord>) = Unit
    override fun pushPipelineIfV2(record: TEnvironmentThirdpartyAgentRecord, seqId: Long, create: PipelineCreate) = Unit
}

@Component
@ConditionalOnProperty(prefix = "agent.v2", name = ["enabled"], havingValue = "true", matchIfMissing = true)
class DefaultAgentV2Hooks(
    private val dslContext: DSLContext,
    private val agentV2Dao: AgentV2Dao,
    private val gatewayClient: AgentGatewayClient,
    private val controlService: AgentV2ControlService,
    private val pipelineDao: AgentV2PipelineDao,
    private val upgradePolicy: V2UpgradePolicy,
    private val agentPropsScope: AgentPropsScope,
    private val agentScope: AgentScope,
    private val redisOperation: RedisOperation
) : AgentV2Hooks {

    // 仅保留一批待发送的任务，慢网关不会阻塞 V1 名单刷新。
    private val inFlight = ConcurrentHashMap.newKeySet<String>()

    // 让上一轮忙碌或投递失败的机器跳过一次普通选机，避免一直堵在队首。
    private val busy = Caffeine.newBuilder().maximumSize(1000).expireAfterWrite(45, TimeUnit.SECONDS)
        .build<Long, Boolean>()

    override fun canSelectUpgrade(
        record: TEnvironmentThirdpartyAgentRecord,
        agentVersion: String,
        workerVersion: String,
        limitReached: Boolean
    ): Boolean = gatewayClient.isConfigured() && busy.getIfPresent(record.id) == null &&
        HashUtil.encodeLongId(record.id) !in inFlight &&
        upgradePolicy.isCandidate(record, agentVersion, workerVersion, limitReached)

    private val executor = ThreadPoolExecutor(8, 8, 0L, TimeUnit.SECONDS, ArrayBlockingQueue(500))

    @PreDestroy
    fun shutdown() {
        executor.shutdown()
    }

    override fun excludeV2FromHeartbeat(): Boolean = true

    override fun pushConfigUpdateByNode(projectId: String, nodeId: Long) {
        if (!gatewayClient.isConfigured()) return
        agentV2Dao.getAgentByNodeId(dslContext, nodeId, projectId)?.let { pushConfigUpdate(listOf(it)) }
    }

    override fun pushGatewayConfig(agentIds: List<Long>) {
        if (!gatewayClient.isConfigured()) return
        agentIds.chunked(GATEWAY_PUSH_BATCH_SIZE).forEach { batch ->
            pushConfigUpdate(agentV2Dao.listByIds(dslContext, batch))
        }
    }

    private fun pushConfigUpdate(records: Collection<TEnvironmentThirdpartyAgentRecord>) {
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
        val records = agentV2Dao.getAgentByAgentIds(dslContext, agentIds, projectId)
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

    override fun pushPipelineIfV2(record: TEnvironmentThirdpartyAgentRecord, seqId: Long, create: PipelineCreate) {
        if (!AgentTransportMode.isV2(record.transportMode)) return
        if (!gatewayClient.isConfigured()) {
            pipelineDao.failPending(dslContext, seqId, "Agent gateway not configured")
            return
        }
        val agentHashId = HashUtil.encodeLongId(record.id)
        val hashId = HashUtil.encodeLongId(seqId)
        val pipeline = when (create.type) {
            PipelineType.COMMAND -> CommandPipeline((create as CommandPipelineCreate).command, hashId)
            PipelineType.FILE -> {
                create as FilePipelineCreate
                FilePipeline(create.operation, create.file, hashId)
            }
        }
        val resp = gatewayClient.invoke(
            projectId = record.projectId,
            agentId = agentHashId,
            method = METHOD_CI_PIPELINE_EXEC,
            paramsObj = pipeline,
            timeoutMs = 10000L
        )
        if (resp.code != AgentGatewayClient.CODE_OK) {
            // 只结束尚未执行的记录，防止覆盖已到达的 Worker 回调。
            pipelineDao.failPending(dslContext, seqId, resp.errorMsg.orEmpty())
            logger.warn("V2 push pipeline to agent($agentHashId) returned code=${resp.code} msg=${resp.errorMsg}")
        }
    }

    override fun pushUpgrades(
        candidates: Collection<TEnvironmentThirdpartyAgentRecord>,
        inRegion: (TEnvironmentThirdpartyAgentRecord) -> Boolean
    ) {
        if (!gatewayClient.isConfigured()) return
        // 强升可独立于普通名单。只批量查询额外指定的机器，不遍历所有在线 Agent。
        val forced = AgentUpgradeType.entries.flatMap {
            agentScope.getAllUpgradeAgents(AgentScope.UpgradeKey.FORCE_UPGRADE, it)
        }.toSet() - candidates.map { it.id }.toSet()
        val targets = candidates.filter { AgentTransportMode.isV2(it.transportMode) }.toMutableList()
        forced.chunked(500).forEach { ids ->
            targets.addAll(agentV2Dao.listByIds(dslContext, ids).filter {
                it.status == AgentStatus.IMPORT_OK.status && AgentTransportMode.isV2(it.transportMode) && inRegion(it)
            })
        }
        if (targets.isEmpty()) return

        val target = agentPropsScope.getAgentVersion()
        val worker = agentPropsScope.getWorkerVersion()
        val remaining = agentScope.getAgentMaxUpgradeCount()?.let { limit ->
            val v1 = candidates.count {
                !AgentTransportMode.isV2(it.transportMode) && upgradePolicy.reservesGoUpgradeSlot(it, target)
            }
            AtomicInteger(remainingAgentSlots(limit, upgradePolicy.refreshVersionCount(target), v1))
        }
        targets.forEach { record ->
            val id = HashUtil.encodeLongId(record.id)
            if (!inFlight.add(id)) return@forEach
            try {
                executor.execute {
                    try {
                        // 不执行已经过期的异步指令，真正发送时再按当前策略判定。
                        if (target == agentPropsScope.getAgentVersion() && worker == agentPropsScope.getWorkerVersion()) {
                            pushUpgrade(record, id, remaining)
                        }
                    } catch (ex: Exception) {
                        busy.put(record.id, true)
                        logger.warn("V2 upgrade failed agentId={}", id, ex)
                    } finally {
                        inFlight.remove(id)
                    }
                }
            } catch (ex: java.util.concurrent.RejectedExecutionException) {
                inFlight.remove(id)
                logger.warn("V2 upgrade queue full, retry next scan")
            }
        }
    }

    // 在投递前按 V2 规则和最新的灰度配置重新评估组件。
    private fun pushUpgrade(record: TEnvironmentThirdpartyAgentRecord, id: String, remaining: AtomicInteger?) {
        val props = agentPropsScope.parseAgentProps(record.agentProps)
        val item = upgradePolicy.components(record, id, props)
        val paused = agentPropsScope.getMaxParallelUpgradeCount() < 1
        fun allowed(type: AgentUpgradeType) = !paused || agentScope.checkForceUpgrade(id, type)
        val agent = item.agent && (agentScope.checkForceUpgrade(id, AgentUpgradeType.GO_AGENT) ||
            (!paused && (remaining == null || remaining.getAndDecrement() > 0)))
        val worker = item.worker && allowed(AgentUpgradeType.WORKER)
        val jdk = item.jdk && allowed(AgentUpgradeType.JDK)
        val docker = item.dockerInitFile && allowed(AgentUpgradeType.DOCKER_INIT_FILE)
        if (!agent && !worker && !jdk && !docker) return

        val marker = AgentUpgradeMarker.key(record.projectId, id)
        val mark = agent || worker || jdk
        // 上一轮已被接受的升级还未结束时，不能用下一次 BUSY 响应清掉它的标记。
        if (mark && !redisOperation.setNxEx(marker, "true", AgentUpgradeMarker.TTL_SECONDS)) {
            busy.put(record.id, true)
            return
        }
        // 附带决策依据，避免旧快照导致同一组件重复下载。完工仍由原 FinishUpgrade 清标记。
        val info = ThirdPartyAgentUpgradeByVersionInfo(
            record.version, record.masterVersion, props?.jdkVersion, props?.dockerInitFileInfo
        )
        val payload = mapOf(
            "agent" to agent, "worker" to worker, "jdk" to jdk, "dockerInitFile" to docker, "expected" to info
        )
        val reply = gatewayClient.invoke(record.projectId, id, METHOD_CI_UPGRADE_START, payload, 10000L)
        val status = reply.data?.path("status")?.asText()
        if (reply.code != AgentGatewayClient.CODE_OK || status != "ACCEPTED") {
            busy.put(record.id, true)
            val declined = reply.code == AgentGatewayClient.CODE_OK &&
                status in setOf("BUSY_BUILDING", "NO_CHANGE", "STALE_VERSION")
            if (mark && (declined || reply.definitelyRejected())) redisOperation.delete(marker)
        }
    }

    companion object {
        private val logger = LoggerFactory.getLogger(DefaultAgentV2Hooks::class.java)
        private const val GATEWAY_PUSH_BATCH_SIZE = 100
        private const val METHOD_SYS_CONFIG_UPDATE = "sys.config_update"
        private const val METHOD_SYS_UNINSTALL = "sys.uninstall"
        private const val METHOD_CI_PIPELINE_EXEC = "ci.pipeline.exec"
        private const val METHOD_CI_UPGRADE_START = "ci.upgrade.start"
    }
}

// 仅限制本轮普通 Agent 升级；V1 在途和跨轮统计沿用原有的近似语义。
internal fun remainingAgentSlots(limit: Long, upgraded: Long, v1Candidates: Int): Int =
    (limit - upgraded - v1Candidates).coerceIn(0L, Int.MAX_VALUE.toLong()).toInt()
