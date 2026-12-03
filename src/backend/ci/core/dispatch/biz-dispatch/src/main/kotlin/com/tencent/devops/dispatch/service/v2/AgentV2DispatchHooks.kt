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

import com.tencent.devops.common.api.exception.ErrorCodeException
import com.tencent.devops.common.client.Client
import com.tencent.devops.dispatch.dao.ThirdPartyAgentDockerDebugDao
import com.tencent.devops.dispatch.exception.ErrorCodeEnum
import com.tencent.devops.dispatch.pojo.ThirdPartyAgentDispatchData
import com.tencent.devops.dispatch.pojo.enums.PipelineTaskStatus
import com.tencent.devops.dispatch.pojo.thirdpartyagent.ThirdPartyDockerDebugInfo
import com.tencent.devops.environment.api.thirdpartyagent.ServiceThirdPartyAgentV2Resource
import com.tencent.devops.environment.pojo.enums.AgentTransportMode
import com.tencent.devops.environment.pojo.thirdpartyagent.ThirdPartyAgent
import com.tencent.devops.environment.pojo.v2.AgentV2UpgradeAttemptReq
import org.jooq.DSLContext
import org.slf4j.LoggerFactory
import org.springframework.boot.autoconfigure.condition.ConditionalOnProperty
import org.springframework.stereotype.Component

/**
 * dispatch 微服务对存量代码暴露的极薄钩子接口（对应 RFC §4.5）。
 * `agent.v2.enabled=false` 时注入空实现，V2 机器构建安全停留在 QUEUE 不丢，重新打开后自动由兜底扫描恢复。
 */
interface AgentV2DispatchHooks {
    fun onBuildEnqueued(data: ThirdPartyAgentDispatchData, agent: ThirdPartyAgent)
    fun onBuildSlotReleased(agent: ThirdPartyAgent, isDocker: Boolean)
    fun onQueueRolledBack(projectId: String, agentId: String, isDocker: Boolean)
    fun onV1UpgradeDispatched(projectId: String, agentId: String, agent: Boolean, worker: Boolean)
    fun onV1UpgradeFinished(projectId: String, agentId: String, success: Boolean)
    fun tryDirectDockerDebug(
        projectId: String,
        agentId: String,
        debugId: Long,
        payloadSupplier: () -> ThirdPartyDockerDebugInfo?
    ): String?
}

@Component
@ConditionalOnProperty(prefix = "agent.v2", name = ["enabled"], havingValue = "false")
class NoopAgentV2DispatchHooks : AgentV2DispatchHooks {
    override fun onBuildEnqueued(data: ThirdPartyAgentDispatchData, agent: ThirdPartyAgent) = Unit
    override fun onBuildSlotReleased(agent: ThirdPartyAgent, isDocker: Boolean) = Unit
    override fun onQueueRolledBack(projectId: String, agentId: String, isDocker: Boolean) = Unit
    override fun onV1UpgradeDispatched(projectId: String, agentId: String, agent: Boolean, worker: Boolean) = Unit
    override fun onV1UpgradeFinished(projectId: String, agentId: String, success: Boolean) = Unit
    override fun tryDirectDockerDebug(
        projectId: String,
        agentId: String,
        debugId: Long,
        payloadSupplier: () -> ThirdPartyDockerDebugInfo?
    ): String? = null
}

@Component
@ConditionalOnProperty(prefix = "agent.v2", name = ["enabled"], havingValue = "true", matchIfMissing = true)
class DefaultAgentV2DispatchHooks(
    private val dslContext: DSLContext,
    private val dispatcher: V2BuildDispatcher,
    private val reconciler: V2BuildReconciler,
    private val gatewayClient: DispatchGatewayClient,
    private val thirdPartyAgentDockerDebugDao: ThirdPartyAgentDockerDebugDao,
    private val client: Client
) : AgentV2DispatchHooks {

    override fun onBuildEnqueued(data: ThirdPartyAgentDispatchData, agent: ThirdPartyAgent) {
        val owner = agent.ownerProjectId ?: agent.projectId
        reconciler.cacheTransportMode(data.projectId, agent.agentId, agent.transportMode, owner)
        if (agent.transportMode != AgentTransportMode.WS_V2) {
            return
        }
        val isDocker = data.dispatchType.dockerInfo != null
        dispatcher.submitAsync(owner, agent.agentId, isDocker)
    }

    override fun onBuildSlotReleased(agent: ThirdPartyAgent, isDocker: Boolean) {
        // 完工已取得 Agent，直接复用模式与归属项目。Redis 操作由派发线程执行。
        if (agent.transportMode != AgentTransportMode.WS_V2) return
        dispatcher.resumeAsync(agent.ownerProjectId ?: agent.projectId, agent.agentId, isDocker)
    }

    override fun onQueueRolledBack(projectId: String, agentId: String, isDocker: Boolean) {
        if (!gatewayClient.isConfigured()) return
        try {
            reconciler.ownerIfV2(projectId, agentId)?.let { owner ->
                dispatcher.resumeAsync(owner, agentId, isDocker)
            }
        } catch (ex: Exception) {
            logger.warn("V2 resume failed agentId={}", agentId, ex)
        }
    }

    override fun onV1UpgradeDispatched(projectId: String, agentId: String, agent: Boolean, worker: Boolean) {
        try {
            client.get(ServiceThirdPartyAgentV2Resource::class).recordUpgradeDispatched(
                projectId = projectId,
                agentId = agentId,
                req = AgentV2UpgradeAttemptReq(agent = agent, worker = worker)
            )
        } catch (ex: Exception) {
            logger.debug("recordUpgradeDispatched($agentId) ignored: ${ex.message}")
        }
    }

    override fun onV1UpgradeFinished(projectId: String, agentId: String, success: Boolean) {
        try {
            client.get(ServiceThirdPartyAgentV2Resource::class).recordUpgradeFinished(
                projectId = projectId,
                agentId = agentId,
                success = success
            )
        } catch (ex: Exception) {
            logger.debug("recordUpgradeFinished($agentId) ignored: ${ex.message}")
        }
    }

    override fun tryDirectDockerDebug(
        projectId: String,
        agentId: String,
        debugId: Long,
        payloadSupplier: () -> ThirdPartyDockerDebugInfo?
    ): String? {
        if (!gatewayClient.isConfigured()) return null
        val owner = reconciler.ownerIfV2(projectId, agentId) ?: return null
        val payload = payloadSupplier() ?: return null
        thirdPartyAgentDockerDebugDao.updateStatusById(
            dslContext = dslContext,
            id = debugId,
            status = PipelineTaskStatus.RUNNING,
            errMsg = null
        )
        val resp = gatewayClient.invoke(
            projectId = owner,
            agentId = agentId,
            method = METHOD_DOCKER_DEBUG_START,
            paramsObj = payload,
            timeoutMs = 28000L
        )
        val success = resp.code == DispatchGatewayClient.CODE_OK &&
            (resp.data?.path("success")?.asBoolean(false) == true)
        val debugUrl = resp.data?.path("debugUrl")?.asText("").orEmpty()
        val errMsg = resp.data?.path("message")?.asText("")?.ifBlank { resp.errorMsg } ?: resp.errorMsg

        // RPC 超时后启动仍可继续，调用方的 loopWait 会等待最终回调。
        if (resp.code == DispatchGatewayClient.CODE_TIMEOUT || resp.code == DispatchGatewayClient.CODE_UNAVAILABLE ||
            (success && debugUrl.isBlank() && errMsg == "container_starting_async")
        ) return null
        if (success && debugUrl.isNotBlank()) {
            thirdPartyAgentDockerDebugDao.updateStatus(
                dslContext = dslContext,
                id = debugId,
                debugUrl = debugUrl,
                errMsg = null,
                status = PipelineTaskStatus.DONE
            )
            return debugUrl
        }
        val finalErr = errMsg ?: "v2 docker debug invoke failed(code=${resp.code})"
        thirdPartyAgentDockerDebugDao.updateStatusById(
            dslContext = dslContext,
            id = debugId,
            status = PipelineTaskStatus.FAILURE,
            errMsg = finalErr
        )
        throw ErrorCodeException(
            errorCode = "${ErrorCodeEnum.DEBUG_CONTAINER_URL_ERROR.errorCode}",
            defaultMessage = "Get debug container url error.",
            params = arrayOf(finalErr)
        )
    }

    companion object {
        private val logger = LoggerFactory.getLogger(DefaultAgentV2DispatchHooks::class.java)
        private const val METHOD_DOCKER_DEBUG_START = "ci.docker_debug.start"
    }
}
