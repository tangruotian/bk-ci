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

import com.tencent.devops.common.redis.RedisLock
import com.tencent.devops.common.redis.RedisOperation
import com.tencent.devops.dispatch.dao.ThirdPartyAgentBuildDao
import com.tencent.devops.dispatch.pojo.thirdpartyagent.BuildJobType
import com.tencent.devops.dispatch.pojo.thirdpartyagent.ThirdPartyBuildInfo
import com.tencent.devops.dispatch.service.ThirdPartyAgentService
import com.tencent.devops.model.dispatch.tables.records.TDispatchThirdpartyAgentBuildRecord
import jakarta.annotation.PreDestroy
import java.util.UUID
import java.util.concurrent.Executors
import java.util.concurrent.atomic.AtomicBoolean
import org.springframework.data.redis.core.script.DefaultRedisScript
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.ThreadFactory
import java.util.concurrent.ThreadPoolExecutor
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger
import org.jooq.DSLContext
import org.slf4j.LoggerFactory
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.context.annotation.Lazy
import org.springframework.stereotype.Service

/**
 * V2 构建直接派发引擎（对应 RFC §4.2）：
 * - 按 (agentId, buildType) 单机串行 FIFO 派发，普通任务与 Docker 任务队列独立互不阻塞；
 * - 推送前取最早 QUEUE，与 V1 共用带 Agent ID 和队列状态校验的原子认领；
 * - 端侧返回 `ACCEPTED` 时发出 `agentTaskStarted` + `BUILD_AGENT_START` 认领广播，并继续排空下一条 QUEUE；
 * - 端侧返回 `BUSY` / `RETRY_LATER` 或网关 `1001` 离线时，条件 SQL `WHERE ID=? AND AGENT_ID=? AND STATUS=RUNNING` 安全退回 QUEUE
 *   （保留原 UPDATED_TIME 确保 FIFO 队头顺序不变），并写入 30s `busy_hint`；
 * - 网关 `1006` 超时不立即回退，交由 `tryRollBackQueue`（3m / Docker 10m）与端侧 15 分钟幂等表兜底防双跑。
 */
@Service
@Suppress("ReturnCount", "NestedBlockDepth")
class V2BuildDispatcher @Autowired constructor(
    private val dslContext: DSLContext,
    private val thirdPartyAgentBuildDao: ThirdPartyAgentBuildDao,
    private val redisOperation: RedisOperation,
    private val gatewayClient: DispatchGatewayClient,
    @Lazy
    private val thirdPartyAgentService: ThirdPartyAgentService
) {
    private val threadSeq = AtomicInteger(0)
    private val executor = ThreadPoolExecutor(
        32,
        32,
        60L,
        TimeUnit.SECONDS,
        LinkedBlockingQueue(4096),
        ThreadFactory { r ->
            Thread(r, "v2-agent-dispatch-${threadSeq.incrementAndGet()}").apply { isDaemon = true }
        },
        { _, pool ->
            logger.warn("V2 dispatch saturated, queued builds remain eligible for scan|size={}", pool.queue.size)
        }
    )

    private val renewals = Executors.newScheduledThreadPool(2) { task ->
        Thread(task, "v2-dispatch-lock-renewal").apply { isDaemon = true }
    }

    @PreDestroy
    fun shutdown() {
        executor.shutdown()
        renewals.shutdown()
    }

    fun submitAsync(projectId: String, agentId: String, isDocker: Boolean) =
        scheduleDrain(projectId, agentId, isDocker, releaseSlot = false)

    fun resumeAsync(projectId: String, agentId: String, isDocker: Boolean) =
        scheduleDrain(projectId, agentId, isDocker, releaseSlot = true)

    private fun scheduleDrain(projectId: String, agentId: String, isDocker: Boolean, releaseSlot: Boolean) {
        if (!gatewayClient.isConfigured()) {
            return
        }
        val buildType = if (isDocker) BuildJobType.DOCKER else BuildJobType.BINARY
        executor.execute {
            try {
                if (releaseSlot) clearBusyHint(agentId, isDocker)
                drainAgentQueue(projectId, agentId, buildType)
            } catch (ex: Exception) {
                logger.warn("V2BuildDispatcher async drain error|agentId=$agentId|type=$buildType", ex)
            }
        }
    }

    fun submitBothQueuesAsync(projectId: String, agentId: String) {
        submitAsync(projectId, agentId, isDocker = false)
        submitAsync(projectId, agentId, isDocker = true)
    }

    fun clearBusyHint(agentId: String, isDocker: Boolean): Boolean {
        val buildType = if (isDocker) BuildJobType.DOCKER else BuildJobType.BINARY
        return redisOperation.delete(busyHintKey(agentId, buildType))
    }

    fun clearAllBusyHints(agentId: String) {
        redisOperation.delete(busyHintKey(agentId, BuildJobType.BINARY))
        redisOperation.delete(busyHintKey(agentId, BuildJobType.DOCKER))
    }

    fun isBusyHintActive(agentId: String, buildType: BuildJobType): Boolean {
        return !redisOperation.get(busyHintKey(agentId, buildType)).isNullOrBlank()
    }

    /**
     * 在单 (agentId, buildType) 串行锁内按 FIFO 连续排空该构建机队列，直至队列为空或端侧返回满载/离线。
     */
    fun drainAgentQueue(projectId: String, agentId: String, buildType: BuildJobType): Int {
        if (!gatewayClient.isConfigured() || isBusyHintActive(agentId, buildType)) {
            return 0
        }
        val serialKey = "dispatch:v2:push_serial:$agentId:${buildType.name}"
        var acceptedCount = 0
        val token = UUID.randomUUID().toString()
        RedisLock(redisOperation, serialKey, 30L, lockValue = token).use { serialLock ->
            if (!serialLock.tryLock()) {
                return 0
            }
            val owned = AtomicBoolean(true)
            val renewal = renewals.scheduleWithFixedDelay({
                if (owned.get()) {
                    try {
                        val renewed = redisOperation.execute(
                            script = RENEW_LOCK,
                            keys = listOf(serialLock.decorateKey(serialKey)),
                            args = arrayOf(token),
                            isRedisLock = true
                        )
                        if (renewed != 1L) owned.set(false)
                    } catch (ex: Exception) {
                        owned.set(false)
                        logger.warn("V2 dispatch lock renewal failed|agentId=$agentId", ex)
                    }
                }
            }, 10L, 10L, TimeUnit.SECONDS)
            try {
                while (owned.get() && !isBusyHintActive(agentId, buildType)) {
                    val claimed = claimOldestQueueRecord(projectId, agentId, buildType) ?: break
                    val (record, payload) = claimed

                    val resp = gatewayClient.invoke(
                        projectId = projectId,
                        agentId = agentId,
                        method = METHOD_CI_BUILD_START,
                        paramsObj = payload,
                        timeoutMs = BUILD_INVOKE_TIMEOUT_MS
                    )

                    when (resp.code) {
                        DispatchGatewayClient.CODE_OK -> {
                            val decision = resp.data?.path("decision")?.asText("") ?: ""
                            when (decision) {
                                DispatchGatewayClient.DECISION_ACCEPTED -> {
                                    thirdPartyAgentService.emitBuildClaimedSideEffects(record)
                                    acceptedCount++
                                }

                                DispatchGatewayClient.DECISION_BUSY,
                                DispatchGatewayClient.DECISION_RETRY_LATER -> {
                                    rollbackRunningToQueue(record)
                                    markBusyHint(agentId, buildType)
                                    break
                                }

                                else -> {
                                    logger.warn(
                                        "V2 push unexpected decision=$decision|buildId=${record.buildId}" +
                                            "|agentId=$agentId"
                                    )
                                    rollbackRunningToQueue(record)
                                    markBusyHint(agentId, buildType)
                                    break
                                }
                            }
                        }

                        DispatchGatewayClient.CODE_TIMEOUT, DispatchGatewayClient.CODE_UNAVAILABLE, 1007, 1500 -> {
                            // 超时结果未知：保留 RUNNING，由 tryRollBackQueue 与端侧 15 分钟幂等表兜底，避免双跑
                            logger.warn(
                                "V2 push unconfirmed(code=${resp.code})|buildId=${record.buildId}" +
                                    "|vmSeqId=${record.vmSeqId}|" +
                                    "agentId=$agentId, leaving RUNNING for reconciler/idempotency"
                            )
                            break
                        }

                        else -> {
                            // 1001 离线或其他明确未送达错误：安全退回 QUEUE 等待重连或后续补推
                            logger.info(
                                "V2 push rejected(code=${resp.code} msg=${resp.errorMsg})|" +
                                    "buildId=${record.buildId}|agentId=$agentId, rolling back to QUEUE"
                            )
                            rollbackRunningToQueue(record)
                            if (resp.code != DispatchGatewayClient.CODE_OFFLINE) {
                                markBusyHint(agentId, buildType)
                            }
                            break
                        }
                    }
                }
            } finally {
                renewal.cancel(false)
            }
        }
        return acceptedCount
    }

    private fun claimOldestQueueRecord(
        projectId: String,
        agentId: String,
        buildType: BuildJobType
    ): Pair<TDispatchThirdpartyAgentBuildRecord, ThirdPartyBuildInfo>? {
        val build = thirdPartyAgentBuildDao.fetchOneQueueBuild(dslContext, agentId, buildType) ?: return null
        if (!thirdPartyAgentBuildDao.claimQueueBuild(dslContext, build.id, agentId)) {
            logger.debug("V2 claim skipped|projectId=$projectId|agentId=$agentId|id=${build.id}")
            return null
        }
        return build to thirdPartyAgentService.prepareBuildPayload(build.projectId, build)
    }

    private fun rollbackRunningToQueue(record: TDispatchThirdpartyAgentBuildRecord) {
        val rolled = thirdPartyAgentBuildDao.rollbackQueueBuild(
            dslContext = dslContext,
            id = record.id,
            agentId = record.agentId,
            restoreUpdatedTime = record.updatedTime
        )
        if (!rolled) {
            logger.info(
                "V2 rollback skipped(status already changed)|id=${record.id}|buildId=${record.buildId}"
            )
        }
    }

    private fun markBusyHint(agentId: String, buildType: BuildJobType) {
        redisOperation.set(
            key = busyHintKey(agentId, buildType),
            value = "1",
            expired = true,
            expiredInSecond = BUSY_HINT_TTL_SEC
        )
    }

    private fun busyHintKey(agentId: String, buildType: BuildJobType): String {
        return "dispatch:v2:busy_hint:$agentId:${buildType.name}"
    }

    companion object {
        private val RENEW_LOCK = DefaultRedisScript(
            "if redis.call('get',KEYS[1]) == ARGV[1] then return redis.call('expire',KEYS[1],30) else return 0 end",
            Long::class.java
        )
        private val logger = LoggerFactory.getLogger(V2BuildDispatcher::class.java)
        private const val METHOD_CI_BUILD_START = "ci.build.start"
        private const val BUILD_INVOKE_TIMEOUT_MS = 8000L
        private const val BUSY_HINT_TTL_SEC = 30L
    }
}
