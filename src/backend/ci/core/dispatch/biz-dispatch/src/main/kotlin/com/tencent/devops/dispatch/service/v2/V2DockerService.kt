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

import com.fasterxml.jackson.core.type.TypeReference
import com.tencent.devops.common.api.enums.AgentStatus
import com.tencent.devops.common.api.exception.ErrorCodeException
import com.tencent.devops.common.api.util.JsonUtil
import com.tencent.devops.common.client.Client
import com.tencent.devops.common.pipeline.type.agent.Credential
import com.tencent.devops.common.pipeline.type.agent.ThirdPartyAgentDockerInfoDispatch
import com.tencent.devops.dispatch.dao.v2.V2DockerDebugDao
import com.tencent.devops.dispatch.exception.ErrorCodeEnum
import com.tencent.devops.dispatch.pojo.enums.PipelineTaskStatus
import com.tencent.devops.dispatch.pojo.thirdpartyagent.ThirdPartyBuildDockerInfo
import com.tencent.devops.dispatch.pojo.thirdpartyagent.ThirdPartyDockerDebugInfo
import com.tencent.devops.dispatch.utils.DispatchCommonUtils
import com.tencent.devops.environment.api.thirdpartyagent.ServiceThirdPartyAgentResource
import com.tencent.devops.environment.pojo.AgentDockerConfig
import com.tencent.devops.environment.pojo.enums.AgentTransportMode
import com.tencent.devops.model.dispatch.tables.records.TDispatchThirdpartyAgentDockerDebugRecord
import com.tencent.devops.process.api.service.ServiceTemplateAcrossResource
import com.tencent.devops.process.pojo.TemplateAcrossInfoType
import com.tencent.devops.ticket.pojo.enums.CredentialType
import org.jooq.DSLContext
import org.slf4j.LoggerFactory
import org.springframework.beans.factory.annotation.Value
import org.springframework.stereotype.Service

@Service
class V2DockerService(
    private val client: Client,
    private val dslContext: DSLContext,
    private val debugDao: V2DockerDebugDao,
    private val gatewayClient: DispatchGatewayClient,
    @Value("\${agent.v2.enabled:true}") private val v2Enabled: Boolean
) {
    // 入口只传任务标识。确认是 V2 后再读取调试参数和凭据，V1 仍由 ask 领取。
    fun dispatchDebug(projectId: String, agentId: String, debugId: Long): String? {
        if (!v2Enabled || !gatewayClient.isConfigured()) return null
        val (owner, payload) = try {
            val resource = client.get(ServiceThirdPartyAgentResource::class)
            val first = resource.getAgentById(projectId, agentId)
            val agent = checkNotNull(first.data) { "debug agent not accessible" }
            if (agent.transportMode != AgentTransportMode.WS_V2) return null // V1 由 ask 领取
            check(!first.isNotOk() && agent.status == AgentStatus.IMPORT_OK) { "debug agent not ready" }
            val ownerId = agent.ownerProjectId ?: agent.projectId
            val debug = checkNotNull(debugDao.getDebugById(dslContext, debugId)) { "missing debug record" }
            val info = checkNotNull(prepareDockerDebugPayload(projectId, agentId, debug)) { "missing debug payload" }
            val current = resource.getAgentById(projectId, agentId)
            val active = current.data
            check(!current.isNotOk() && active != null && active.status == AgentStatus.IMPORT_OK &&
                active.transportMode == AgentTransportMode.WS_V2 &&
                (active.ownerProjectId ?: active.projectId) == ownerId
            ) { "debug agent no longer accessible" }
            ownerId to info.copy(
                containerRuntime = active.dockerConfig?.containerRuntime ?: AgentDockerConfig.DEFAULT_CONTAINER_RUNTIME
            )
        } catch (e: Exception) {
            // 还未发送。仅结束本次排队，不能覆盖并发领取或已到达的回调。
            logger.warn(
                "Failed to prepare docker debug id={} agent={} cause={}", debugId, agentId, e.javaClass.simpleName
            )
            val reason = "Failed to prepare docker debug. Check agent status and permissions."
            val failed = debugDao.updateStatusById(
                dslContext, debugId, PipelineTaskStatus.FAILURE, reason, queuedOnly = true
            )
            if (!failed) return null
            throw ErrorCodeException(
                errorCode = "${ErrorCodeEnum.DEBUG_CONTAINER_URL_ERROR.errorCode}",
                defaultMessage = "Get debug container url error.",
                params = arrayOf(reason)
            )
        }

        val claimed = debugDao.updateStatusById(
            dslContext = dslContext,
            id = debugId,
            status = PipelineTaskStatus.RUNNING,
            errMsg = null
        )
        if (!claimed) return null
        val resp = gatewayClient.invoke(
            projectId = owner,
            agentId = agentId,
            method = "ci.docker_debug.start",
            paramsObj = payload,
            timeoutMs = 28000L
        )
        val success = resp.code == DispatchGatewayClient.CODE_OK &&
            (resp.data?.path("success")?.asBoolean(false) == true)
        val debugUrl = resp.data?.path("debugUrl")?.asText("").orEmpty()
        val errMsg = resp.data?.path("message")?.asText("")?.ifBlank { resp.errorMsg } ?: resp.errorMsg

        // RPC 超时后启动仍可继续，调用方的 loopWait 会等待最终回调。
        if (!resp.notSent && (resp.code == DispatchGatewayClient.CODE_TIMEOUT ||
            resp.code == DispatchGatewayClient.CODE_UNAVAILABLE ||
            (success && debugUrl.isBlank() && errMsg == "container_starting_async"))
        ) return null
        if (success && debugUrl.isNotBlank()) {
            val done = debugDao.updateStatus(
                dslContext = dslContext,
                id = debugId,
                debugUrl = debugUrl,
                errMsg = null,
                status = PipelineTaskStatus.DONE
            )
            return if (done) debugUrl else null
        }
        val finalErr = errMsg ?: "v2 docker debug invoke failed(code=${resp.code})"
        val failed = debugDao.updateStatusById(
            dslContext = dslContext,
            id = debugId,
            status = PipelineTaskStatus.FAILURE,
            errMsg = finalErr
        )
        if (!failed) return null
        throw ErrorCodeException(
            errorCode = "${ErrorCodeEnum.DEBUG_CONTAINER_URL_ERROR.errorCode}",
            defaultMessage = "Get debug container url error.",
            params = arrayOf(finalErr)
        )
    }

    internal fun prepareDockerInfo(projectId: String, json: String): ThirdPartyBuildDockerInfo {
        val dockerInfo = JsonUtil.getObjectMapper().readValue(
            json, object : TypeReference<ThirdPartyAgentDockerInfoDispatch>() {}
        )
        var errMsg: String? = null
        val credential = dockerInfo.credential
        if (credential != null && credential.user.isNullOrBlank() && credential.password.isNullOrBlank() &&
            !credential.credentialId.isNullOrBlank()
        ) {
            val (userName, password) = try {
                getTicket(projectId, credential)
            } catch (e: Exception) {
                logger.error("$projectId agent docker get ticket error", e)
                errMsg = e.message
                null to null
            }
            credential.user = userName
            credential.password = password
        }
        val buildDockerInfo = ThirdPartyBuildDockerInfo(dockerInfo)
        buildDockerInfo.credential?.errMsg = errMsg
        return buildDockerInfo
    }

    // 构建和调试都按任务项目解析凭据，不能使用共享机器的归属项目替代它。
    private fun getTicket(projectId: String, credential: Credential): Pair<String?, String?> {
        val id = credential.credentialId ?: return null to null
        val templateId = credential.acrossTemplateId?.takeIf { it.isNotBlank() && !credential.jobId.isNullOrBlank() }
        val tickets = try {
            DispatchCommonUtils.getCredential(
                client, credential.credentialProjectId ?: projectId, id, CredentialType.USERNAME_PASSWORD
            )
        } catch (e: Exception) {
            if (templateId == null) throw e
            emptyMap()
        }
        if (!tickets["v1"].isNullOrBlank() && !tickets["v2"].isNullOrBlank()) {
            return tickets["v1"] to tickets["v2"]
        }

        // 只有当前任务确属跨项目 JOB 模板实例时，才允许去模板项目查找可跨项目使用的凭据。
        if (templateId == null) return null to null
        val templates = client.get(ServiceTemplateAcrossResource::class)
            .getBuildAcrossTemplateInfo(projectId, templateId).data
        val across = templates?.firstOrNull {
            it.templateType == TemplateAcrossInfoType.JOB && it.templateInstancesIds.contains(credential.jobId)
        } ?: return null to null
        val result = DispatchCommonUtils.getCredential(
            client, across.targetProjectId, id, CredentialType.USERNAME_PASSWORD, acrossProject = true
        )
        return result["v1"] to result["v2"]
    }

    private fun prepareDockerDebugPayload(
        projectId: String,
        agentId: String,
        debug: TDispatchThirdpartyAgentDockerDebugRecord
    ): ThirdPartyDockerDebugInfo? {
        val docker = debug.dockerInfo ?: run {
            logger.warn("There is no docker info debug by agent($agentId) project($projectId)")
            return null
        }
        val buildDockerInfo = prepareDockerInfo(projectId, docker.data())
        return ThirdPartyDockerDebugInfo(
            projectId = debug.projectId,
            buildId = debug.buildId,
            vmSeqId = debug.vmSeqId,
            workspace = debug.workspace,
            pipelineId = debug.pipelineId,
            debugUserId = debug.userId,
            debugId = debug.id,
            image = buildDockerInfo.image,
            credential = buildDockerInfo.credential,
            options = buildDockerInfo.options
        )
    }

    companion object {
        private val logger = LoggerFactory.getLogger(V2DockerService::class.java)
    }
}
