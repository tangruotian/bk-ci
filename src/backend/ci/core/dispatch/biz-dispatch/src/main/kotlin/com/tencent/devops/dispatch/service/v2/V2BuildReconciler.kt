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

package com.tencent.devops.dispatch.service.v2

import com.fasterxml.jackson.databind.ObjectMapper
import com.github.benmanes.caffeine.cache.Caffeine
import com.tencent.devops.common.client.Client
import com.tencent.devops.common.redis.RedisLock
import com.tencent.devops.common.redis.RedisOperation
import com.tencent.devops.dispatch.dao.ThirdPartyAgentBuildDao
import com.tencent.devops.dispatch.pojo.thirdpartyagent.BuildJobType
import com.tencent.devops.environment.api.thirdpartyagent.ServiceThirdPartyAgentResource
import com.tencent.devops.environment.pojo.enums.AgentTransportMode
import java.util.concurrent.TimeUnit
import org.jooq.DSLContext
import org.slf4j.LoggerFactory
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.autoconfigure.condition.ConditionalOnProperty
import org.springframework.scheduling.annotation.Scheduled
import org.springframework.stereotype.Component

/**
 * V2 构建派发三层补推协调器（对应 RFC §4.2）：
 * 1. 连接恢复驱动：消费 RabbitMQ `AGENT_ONLINE`（及带空闲槽位的 `AGENT_METRICS_REPORT`），清除 busy_hint 立即补推；
 * 2. 槽位释放驱动：由 `finishBuild` / `workerBuildFinish` / `tryRollBackQueue` 实时回调；
 * 3. 定时兜底扫描：每 20s 扫描停留在 QUEUE 超过 10s 的构建，若目标机器为 `WS_V2` 且无有效 busy_hint，自动触发派发。
 */
@Component
@ConditionalOnProperty(prefix = "agent.v2", name = ["enabled"], havingValue = "true", matchIfMissing = true)
class V2BuildReconciler @Autowired constructor(
    private val dslContext: DSLContext,
    private val thirdPartyAgentBuildDao: ThirdPartyAgentBuildDao,
    private val dispatcher: V2BuildDispatcher,
    private val gatewayClient: DispatchGatewayClient,
    private val client: Client,
    private val redisOperation: RedisOperation,
    private val objectMapper: ObjectMapper
) {
    private data class Target(val mode: AgentTransportMode, val owner: String)
    private val transportModeCache = Caffeine.newBuilder()
        .maximumSize(20000)
        .expireAfterWrite(60, TimeUnit.SECONDS)
        .build<String, Target>()

    // 只使用 environment 返回的归属项目路由，构建载荷仍使用流水线项目。
    fun ownerIfV2(projectId: String, agentId: String): String? {
        val target = transportModeCache.get("$projectId:$agentId") {
            val agent = client.get(ServiceThirdPartyAgentResource::class)
                .getAgentByIdGlobal(projectId, agentId).data ?: return@get null
            Target(agent.transportMode, agent.ownerProjectId ?: agent.projectId)
        }
        return target?.takeIf { it.mode == AgentTransportMode.WS_V2 }?.owner
    }

    fun cacheTransportMode(projectId: String, agentId: String, mode: AgentTransportMode, owner: String) {
        transportModeCache.put("$projectId:$agentId", Target(mode, owner))
    }

    fun handleGatewayMqMessage(rawJson: String) {
        if (!gatewayClient.isConfigured()) {
            return
        }
        val root = try {
            objectMapper.readTree(rawJson)
        } catch (_: Exception) {
            return
        }
        val kind = root.path("kind").asText("")
        val projectId = root.path("projectId").asText("")
        val agentId = root.path("agentId").asText("")
        if (projectId.isBlank() || agentId.isBlank()) {
            return
        }
        when (kind) {
            "AGENT_ONLINE" -> {
                transportModeCache.invalidate("$projectId:$agentId")
                val owner = ownerIfV2(projectId, agentId) ?: return
                dispatcher.clearAllBusyHints(agentId)
                dispatcher.submitBothQueuesAsync(owner, agentId)
            }

            "AGENT_METRICS_REPORT" -> {
                val owner = ownerIfV2(projectId, agentId) ?: return
                val payload = root.path("payload")
                val pMax = payload.path("parallelTaskCount").asInt(0)
                val dMax = payload.path("dockerParallelTaskCount").asInt(0)
                val pBusy = payload.path("normalTasks").size()
                val dBusy = payload.path("dockerTasks").size()
                if (pMax == 0 || pBusy < pMax) {
                    if (dispatcher.clearBusyHint(agentId, isDocker = false)) {
                        dispatcher.submitAsync(owner, agentId, false)
                    }
                }
                if (dMax == 0 || dBusy < dMax) {
                    if (dispatcher.clearBusyHint(agentId, isDocker = true)) {
                        dispatcher.submitAsync(owner, agentId, true)
                    }
                }
            }
        }
    }

    @Scheduled(initialDelay = 30000L, fixedDelay = 20000L)
    fun scanStaleQueueBuilds() {
        if (!gatewayClient.isConfigured()) {
            return
        }
        RedisLock(redisOperation, LOCK_KEY, 18L).use { lock ->
            if (!lock.tryLock()) {
                return
            }
            runScanOnce()
        }
    }

    internal fun runScanOnce() {
        val targets = thirdPartyAgentBuildDao.listStaleQueueTargets(
            dslContext = dslContext,
            olderThanSeconds = STALE_QUEUE_SECONDS,
            limit = SCAN_BATCH_LIMIT,
            afterId = redisOperation.get(CURSOR_KEY)?.toLongOrNull() ?: 0L
        )
        // 先推进游标再过滤 V1 或 BUSY，避免整页无法派发时阻塞其他机器。
        val cursor = if (targets.size < SCAN_BATCH_LIMIT) 0L else targets.last().id
        redisOperation.set(CURSOR_KEY, cursor.toString(), expiredInSecond = 3600L)
        val uniqueTargets = targets.distinctBy { Triple(it.projectId, it.agentId, it.docker) }
        uniqueTargets.forEach { (_, projectId, agentId, isDocker) ->
            val buildType = if (isDocker) BuildJobType.DOCKER else BuildJobType.BINARY
            try {
                if (!dispatcher.isBusyHintActive(agentId, buildType)) {
                    ownerIfV2(projectId, agentId)?.let { owner ->
                        dispatcher.submitAsync(owner, agentId, isDocker)
                    }
                }
            } catch (ex: Exception) {
                // 保留失败目标的 QUEUE 记录供下一轮扫描，本页后续目标仍需补推。
                logger.warn("V2 scan failed|projectId=$projectId|agentId=$agentId|type=$buildType", ex)
            }
        }
    }

    companion object {
        private val logger = LoggerFactory.getLogger(V2BuildReconciler::class.java)
        private const val LOCK_KEY = "dispatch_cron_v2_stale_queue_scan"
        private const val CURSOR_KEY = "dispatch:v2:queue:cursor"
        private const val STALE_QUEUE_SECONDS = 10L
        private const val SCAN_BATCH_LIMIT = 200
    }
}
