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

import com.tencent.devops.common.api.util.JsonUtil
import com.tencent.devops.common.redis.RedisOperation
import java.util.concurrent.TimeUnit
import org.slf4j.LoggerFactory
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.stereotype.Component

/**
 * 升级失败熔断与重试控制（对应 RFC §4.4）：
 * - 计时起点为升级指令实际被端侧接受（V1 轮询拉走 / V2 返回 ACCEPTED）；
 * - 实际下发 15 分钟后版本仍未到达目标版本，计失败 +1；
 * - 同一目标版本累计失败 2 次，暂停向该机器重复推送该版本并输出告警日志；
 * - 若机器正在构建跳过（V1 finishUpgrade(false) / V2 BUSY_BUILDING），清理待确认时间戳且不计失败。
 */
@Component
class AgentUpgradeAttemptTracker @Autowired constructor(
    private val redisOperation: RedisOperation
) {
    data class AttemptState(
        val targetAgentVersion: String = "",
        val targetWorkerVersion: String = "",
        val failCount: Int = 0,
        val dispatchedAtMs: Long = 0L,
        val paused: Boolean = false
    )

    fun evaluateBeforeUpgrade(
        agentHashId: String,
        currentAgentVer: String?,
        currentWorkerVer: String?,
        targetAgentVer: String,
        targetWorkerVer: String
    ): Boolean {
        val state = load(agentHashId) ?: return true
        // 服务端发布新目标版本后自动解除上一问题版本的暂停状态
        if ((state.targetAgentVersion.isNotBlank() && state.targetAgentVersion != targetAgentVer) ||
            (state.targetWorkerVersion.isNotBlank() && state.targetWorkerVersion != targetWorkerVer)
        ) {
            clear(agentHashId)
            return true
        }
        val reachedAgent = state.targetAgentVersion.isBlank() ||
            currentAgentVer?.trim() == state.targetAgentVersion.trim()
        val reachedWorker = state.targetWorkerVersion.isBlank() ||
            currentWorkerVer?.trim() == state.targetWorkerVersion.trim()
        if (reachedAgent && reachedWorker) {
            clear(agentHashId)
            return true
        }
        if (state.paused) {
            return false
        }
        val now = System.currentTimeMillis()
        if (state.dispatchedAtMs > 0L) {
            if (now - state.dispatchedAtMs < DISPATCH_TIMEOUT_MS) {
                // 仍在 15 分钟升级窗口内，避免每 30s 重复轰炸下发
                return false
            }
            val nextFail = state.failCount + 1
            val shouldPause = nextFail >= MAX_FAIL_COUNT
            save(
                agentHashId,
                state.copy(
                    failCount = nextFail,
                    dispatchedAtMs = 0L,
                    paused = shouldPause
                )
            )
            if (shouldPause) {
                logger.error(
                    "AGENT_UPGRADE_CIRCUIT_OPEN|agentId=$agentHashId|targetAgent=$targetAgentVer|" +
                        "targetWorker=$targetWorkerVer|failCount=$nextFail, upgrade paused for this target version"
                )
                return false
            }
        }
        return true
    }

    fun recordDispatched(agentHashId: String, targetAgentVer: String, targetWorkerVer: String) {
        val prev = load(agentHashId)
        val sameTarget = prev != null &&
            prev.targetAgentVersion == targetAgentVer &&
            prev.targetWorkerVersion == targetWorkerVer
        val next = AttemptState(
            targetAgentVersion = targetAgentVer,
            targetWorkerVersion = targetWorkerVer,
            failCount = if (sameTarget) prev!!.failCount else 0,
            // 同一轮名单刷新前 V1 可能重复拉取，不允许重复回报推迟窗口。
            dispatchedAtMs = if (sameTarget && prev!!.dispatchedAtMs > 0L) {
                prev.dispatchedAtMs
            } else {
                System.currentTimeMillis()
            },
            paused = if (sameTarget) prev!!.paused else false
        )
        save(agentHashId, next)
    }

    fun onUpgradeReported(agentHashId: String, success: Boolean) {
        // V1 在文件内容未改变时也会报告成功；仅以实际版本或发布目标变更为准。
        if (success) return
        // 因领到构建或拿不到锁跳过升级，清理本次计时起点且不计失败
        val prev = load(agentHashId) ?: return
        if (prev.dispatchedAtMs > 0L) {
            save(agentHashId, prev.copy(dispatchedAtMs = 0L))
        }
    }

    fun onVersionReported(agentHashId: String, reportedAgentVer: String?, reportedWorkerVer: String?) {
        val prev = load(agentHashId) ?: return
        val agentOk = prev.targetAgentVersion.isBlank() ||
            prev.targetAgentVersion.trim() == reportedAgentVer?.trim()
        val workerOk = prev.targetWorkerVersion.isBlank() ||
            prev.targetWorkerVersion.trim() == reportedWorkerVer?.trim()
        if (agentOk && workerOk) {
            clear(agentHashId)
        }
    }

    private fun load(agentHashId: String): AttemptState? {
        val raw = redisOperation.get(key(agentHashId)) ?: return null
        return try {
            JsonUtil.to(raw, AttemptState::class.java)
        } catch (_: Exception) {
            null
        }
    }

    private fun save(agentHashId: String, state: AttemptState) {
        redisOperation.set(
            key = key(agentHashId),
            value = JsonUtil.toJson(state, false),
            expired = true,
            expiredInSecond = TTL_SECONDS
        )
    }

    private fun clear(agentHashId: String) {
        redisOperation.delete(key(agentHashId))
    }

    private fun key(agentHashId: String) = "agent:upgrade:attempt:$agentHashId"

    companion object {
        private val logger = LoggerFactory.getLogger(AgentUpgradeAttemptTracker::class.java)
        private val DISPATCH_TIMEOUT_MS = TimeUnit.MINUTES.toMillis(15)
        private val TTL_SECONDS = TimeUnit.DAYS.toSeconds(7)
        private const val MAX_FAIL_COUNT = 2
    }
}
