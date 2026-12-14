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
import com.tencent.devops.dispatch.dao.v2.V2BuildDao
import com.tencent.devops.dispatch.pojo.thirdpartyagent.BuildJobType
import com.tencent.devops.dispatch.utils.DispatchLockCleanup
import com.tencent.devops.model.dispatch.tables.records.TDispatchThirdpartyAgentBuildRecord
import java.util.concurrent.TimeUnit
import org.jooq.DSLContext
import org.slf4j.LoggerFactory
import org.springframework.stereotype.Service

data class BuildClaim(
    val projectId: String,
    val agentId: String,
    val sessionId: String,
    val claimId: String,
    val docker: Boolean
)

@Service
class V2BuildDispatcher(
    private val dslContext: DSLContext,
    private val buildDao: V2BuildDao,
    private val gatewayClient: DispatchGatewayClient,
    private val buildService: V2BuildService,
    private val redis: RedisOperation
) {
    // 一次 WAIT 只领取一条。共享机器按任务项目组装负载，按注册项目路由。
    fun dispatchOne(claim: BuildClaim) {
        if (!gatewayClient.isConfigured()) return
        val type = if (claim.docker) BuildJobType.DOCKER else BuildJobType.BINARY
        // 快照重发可能落到另一消费者。必须在查队首之前互斥，不能让第二条先消费同一空位。
        val key = "dispatch:v2:claim:${claim.agentId}:$type"
        val lock = RedisLock(redis, key, CLAIM_LEASE_SECONDS)
        val start = System.nanoTime()
        if (!lock.tryLock()) return
        val accepted = DispatchLockCleanup.run(
            description = key,
            unlock = { lock.unlock() },
            isQueued = { it != null }
        ) { claimAndSend(claim, type, start) } ?: return
        buildService.emitBuildClaimedSideEffects(accepted)
    }

    private fun claimAndSend(
        claim: BuildClaim,
        type: BuildJobType,
        start: Long
    ): TDispatchThirdpartyAgentBuildRecord? {
        val build = buildDao.fetchOneQueueBuild(dslContext, claim.agentId, type) ?: return null
        if (!buildDao.claimQueueBuild(dslContext, build.id, claim.agentId)) return null
        val resp = try {
            // 共享使用权在入队时确定。撤销只影响后续入队，已排队构建仍按任务项目取凭据、按归属项目投递。
            val payload = buildService.prepareBuildPayload(build.projectId, build)
            when {
                !buildService.canDispatchV2(claim.projectId, claim.agentId) -> null
                !buildDao.isCurrentClaim(dslContext, build) -> return null
                // 给发送、应答和条件回退留出时间。
                System.nanoTime() - start >= TimeUnit.SECONDS.toNanos(PREPARE_TIMEOUT_SECONDS) -> null
                else -> gatewayClient.invoke(
                    projectId = claim.projectId,
                    agentId = claim.agentId,
                    method = "ci.build.start",
                    paramsObj = payload,
                    claim = claim
                )
            }
        } catch (ex: Exception) {
            logger.error(
                "V2 build delivery failed|agentId={}|buildId={}|vmSeqId={}|executeCount={}",
                build.agentId, build.buildId, build.vmSeqId, build.executeCount, ex
            )
            rollback(build)
            throw ex
        }

        if (resp != null) {
            val decision = resp.data?.path("decision")?.asText()
            val ok = resp.code == DispatchGatewayClient.CODE_OK && !resp.notSent && !resp.truncated
            if (ok && decision == "ACCEPTED") return build

            // 正常的容量变化和过期领取凭证无需告警。其余投递异常即使能回队也必须可监控。
            val busy = ok && (decision == "BUSY" || decision == "RETRY_LATER")
            if (!busy && resp.code != DispatchGatewayClient.CODE_SLOT_BUSY) {
                logger.error(
                    "V2 build delivery failed|agentId={}|buildId={}|vmSeqId={}|executeCount={}|code={}|httpStatus={}",
                    build.agentId, build.buildId, build.vmSeqId, build.executeCount, resp.code, resp.httpStatus
                )
            }
        }
        // 未收到有效 ACCEPTED 就按原时间退回原机器。ACK 丢失后的重复派发由 Agent 进程内去重。
        rollback(build)
        return null
    }

    private fun rollback(build: TDispatchThirdpartyAgentBuildRecord) {
        buildDao.rollbackQueueBuild(dslContext, build.id, build.agentId, build.updatedTime)
    }

    companion object {
        private const val CLAIM_LEASE_SECONDS = 120L
        private const val PREPARE_TIMEOUT_SECONDS = 60L
        private val logger = LoggerFactory.getLogger(V2BuildDispatcher::class.java)
    }
}
