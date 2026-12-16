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

import com.tencent.devops.common.api.enums.AgentStatus
import com.tencent.devops.common.api.util.HashUtil
import com.tencent.devops.common.redis.RedisLock
import com.tencent.devops.common.redis.RedisOperation
import com.tencent.devops.environment.dao.thirdpartyagent.v2.AgentV2Dao
import com.tencent.devops.environment.pojo.enums.AgentTransportMode
import com.tencent.devops.model.environment.tables.records.TEnvironmentThirdpartyAgentRecord
import java.util.concurrent.TimeUnit
import org.jooq.DSLContext
import org.slf4j.LoggerFactory
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.autoconfigure.condition.ConditionalOnProperty
import org.springframework.context.annotation.Conditional
import org.springframework.scheduling.annotation.Scheduled
import org.springframework.stereotype.Component

/**
 * V2 网关在线态定期兜底对账任务（对应 RFC §4.3）：
 * - 每 5 分钟批量查询网关 `/internal/v1/agents/online:batch`（三态：online / offline / unknown）；
 * - 网关 degraded 或单机返回 unknown 时直接跳过离线标记，绝不误杀；
 * - 连续 2 个对账周期确认 offline 才将 DB 中仍为 IMPORT_OK 的机器修正为离线；
 * - 单轮拟标记离线数超过当前 V2 在线总数 20%（且基数 >= 10）时触发熔断告警，暂停批量离线。
 */
@Component
@Conditional(EnvironmentGatewayConfigured::class)
@ConditionalOnProperty(prefix = "agent.v2", name = ["enabled"], havingValue = "true", matchIfMissing = true)
class V2OnlineReconcileJob @Autowired constructor(
    private val dslContext: DSLContext,
    private val agentV2Dao: AgentV2Dao,
    private val gatewayClient: AgentGatewayClient,
    private val controlService: AgentV2ControlService,
    private val redisOperation: RedisOperation
) {
    @Scheduled(initialDelay = 60000L, fixedDelay = 300000L)
    fun reconcile() {
        if (!gatewayClient.isConfigured()) {
            return
        }
        RedisLock(redisOperation, LOCK_KEY, 240L).use { lock ->
            if (!lock.tryLock()) {
                return
            }
            runReconcileUnderLock()
        }
    }

    internal fun runReconcileUnderLock(nowMs: Long = System.currentTimeMillis()) {
        val targetStatuses = setOf(
            AgentStatus.IMPORT_OK,
            AgentStatus.IMPORT_EXCEPTION,
            AgentStatus.UN_IMPORT_OK
        )
        var startId = 0L
        var totalOnlineInDb = 0
        val pendingOffline = mutableListOf<Pair<TEnvironmentThirdpartyAgentRecord, String>>()

        while (true) {
            val batch = agentV2Dao.listByTransportModeAndStatusGtId(
                dslContext = dslContext,
                mode = AgentTransportMode.WS_V2,
                status = targetStatuses,
                startId = startId,
                limit = BATCH_SIZE
            )
            if (batch.isEmpty()) {
                break
            }
            startId = batch.maxOf { it.id }

            val idMap = batch.associateBy { HashUtil.encodeLongId(it.id) }
            totalOnlineInDb += batch.count {
                it.status == AgentStatus.IMPORT_OK.status || it.status == AgentStatus.UN_IMPORT_OK.status
            }

            val resp = gatewayClient.onlineBatch(idMap.keys)
            if (resp.degraded) {
                redisOperation.delete(idMap.keys.map { strikeKey(it) })
                logger.warn("V2OnlineReconcileJob skipped: agent-gateway reported degraded=true")
                return
            }

            val unconfirmed = idMap.keys.filter { resp.states[it]?.state != AgentGatewayClient.STATE_OFFLINE }
            if (unconfirmed.isNotEmpty()) redisOperation.delete(unconfirmed.map { strikeKey(it) })
            idMap.forEach { (hashId, record) ->
                val state = resp.states[hashId]?.state ?: AgentGatewayClient.STATE_UNKNOWN
                when (state) {
                    AgentGatewayClient.STATE_ONLINE -> {
                        if (record.status == AgentStatus.IMPORT_EXCEPTION.status) {
                            controlService.markV2AgentRecoveredOnline(record)
                        }
                    }

                    AgentGatewayClient.STATE_OFFLINE -> {
                        val isDbOnline = record.status == AgentStatus.IMPORT_OK.status ||
                            record.status == AgentStatus.UN_IMPORT_OK.status
                        if (isDbOnline) {
                            if (confirmedOffline(hashId, nowMs)) {
                                pendingOffline.add(record to hashId)
                            }
                        }
                    }

                    else -> {
                        // unknown 状态不做离线操作
                    }
                }
            }
        }

        if (pendingOffline.isEmpty()) {
            return
        }
        // 20% 批量离线熔断保护（当在线基数 >= 10 且单轮拟离线比例 > 20% 时触发熔断告警）
        if (totalOnlineInDb >= MIN_CIRCUIT_BASE &&
            pendingOffline.size.toDouble() / totalOnlineInDb.toDouble() > MAX_OFFLINE_RATIO
        ) {
            logger.error(
                "V2_RECONCILE_CIRCUIT_OPEN|pendingOffline=${pendingOffline.size}|totalOnline=$totalOnlineInDb, " +
                    "sample=${pendingOffline.take(10).map { it.second }}|exceeded 20% threshold!"
            )
            return
        }

        // 大批量扫描和熔断判断期间可能已经重连，写入前重新确认。
        pendingOffline.chunked(BATCH_SIZE).forEach { batch ->
            val fresh = gatewayClient.onlineBatch(batch.map { it.second })
            if (fresh.degraded) {
                redisOperation.delete(batch.map { strikeKey(it.second) })
            } else {
                batch.forEach { (record, hashId) ->
                    when (fresh.states[hashId]?.state) {
                        AgentGatewayClient.STATE_OFFLINE -> {
                            controlService.markV2AgentOffline(record, hashId)
                            clearOfflineStrike(hashId)
                        }
                        else -> clearOfflineStrike(hashId)
                    }
                }
            }
        }
    }

    // 多副本可能在几秒内先后拿到锁。首个样本记录时间，后续早到的扫描不能提前确认或顺延窗口。
    private fun confirmedOffline(agentHashId: String, nowMs: Long): Boolean {
        val key = strikeKey(agentHashId)
        val first = redisOperation.get(key)?.toLongOrNull()
        if (first != null && nowMs - first in 0L..TimeUnit.SECONDS.toMillis(STRIKE_TTL_SECONDS)) {
            return nowMs - first >= CONFIRM_INTERVAL_MS
        }
        redisOperation.set(key = key, value = nowMs.toString(), expired = true, expiredInSecond = STRIKE_TTL_SECONDS)
        return false
    }

    private fun clearOfflineStrike(agentHashId: String) {
        redisOperation.delete(strikeKey(agentHashId))
    }

    private fun strikeKey(agentHashId: String) = "agent:v2:reconcile:offline_strike:$agentHashId"

    companion object {
        private val logger = LoggerFactory.getLogger(V2OnlineReconcileJob::class.java)
        private const val LOCK_KEY = "env_cron_v2_online_reconcile"
        private const val BATCH_SIZE = 500
        private val CONFIRM_INTERVAL_MS = TimeUnit.MINUTES.toMillis(5)
        private const val MIN_CIRCUIT_BASE = 10
        private const val MAX_OFFLINE_RATIO = 0.20
        private val STRIKE_TTL_SECONDS = TimeUnit.MINUTES.toSeconds(20)
    }
}
