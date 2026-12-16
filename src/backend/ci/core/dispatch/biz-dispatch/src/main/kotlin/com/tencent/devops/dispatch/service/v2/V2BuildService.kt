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

import com.tencent.devops.common.api.enums.AgentStatus
import com.tencent.devops.common.api.exception.RemoteServiceException
import com.tencent.devops.common.api.util.HashUtil
import com.tencent.devops.common.client.Client
import com.tencent.devops.common.event.dispatcher.SampleEventDispatcher
import com.tencent.devops.common.event.enums.ActionType
import com.tencent.devops.common.event.enums.PipelineBuildStatusBroadCastEventType
import com.tencent.devops.common.event.pojo.pipeline.PipelineBuildStatusBroadCastEvent
import com.tencent.devops.common.pipeline.enums.BuildStatus
import com.tencent.devops.dispatch.pojo.thirdpartyagent.ThirdPartyBuildInfo
import com.tencent.devops.environment.api.thirdpartyagent.ServiceThirdPartyAgentResource
import com.tencent.devops.environment.pojo.AgentDockerConfig
import com.tencent.devops.environment.pojo.enums.AgentTransportMode
import com.tencent.devops.model.dispatch.tables.records.TDispatchThirdpartyAgentBuildRecord
import jakarta.annotation.PreDestroy
import java.util.concurrent.ExecutionException
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.RejectedExecutionException
import java.util.concurrent.ThreadPoolExecutor
import java.util.concurrent.TimeUnit
import java.util.concurrent.TimeoutException
import org.slf4j.LoggerFactory
import org.springframework.stereotype.Service

@Service
class V2BuildService(
    private val client: Client,
    private val dockerService: V2DockerService,
    private val pipelineEventDispatcher: SampleEventDispatcher
) {
    // 仅在 Agent 明确 ACCEPTED 且释放认领锁后通知 environment 和引擎。
    fun emitBuildClaimedSideEffects(build: TDispatchThirdpartyAgentBuildRecord) {
        try {
            client.get(ServiceThirdPartyAgentResource::class)
                .agentTaskStarted(
                    build.projectId,
                    build.pipelineId,
                    build.buildId,
                    build.vmSeqId,
                    build.agentId
                )
        } catch (e: RemoteServiceException) {
            logger.warn(
                "notify agent task[${build.projectId}|${build.buildId}|${build.vmSeqId}|${build.agentId}]" +
                    " claim failed, cause: ${e.message}"
            )
        }
        broadcastBuildStarted(
            PipelineBuildStatusBroadCastEvent(
                source = "third-party-agent-start-${build.agentId}",
                projectId = build.projectId,
                pipelineId = build.pipelineId,
                userId = "",
                buildId = build.buildId,
                taskId = null,
                actionType = ActionType.START,
                containerHashId = build.containerHashId,
                jobId = build.jobId,
                stageId = null,
                stepId = null,
                atomCode = null,
                executeCount = build.executeCount,
                buildStatus = BuildStatus.RUNNING.name,
                type = PipelineBuildStatusBroadCastEventType.BUILD_AGENT_START,
                labels = mapOf(
                    PipelineBuildStatusBroadCastEvent.Labels::nodeType.name to "SELF_HOST",
                    PipelineBuildStatusBroadCastEvent.Labels::agentId.name to build.agentId,
                    PipelineBuildStatusBroadCastEvent.Labels::envHashId.name to
                        (build.envId?.let { HashUtil.encodeLongId(it) } ?: ""),
                    PipelineBuildStatusBroadCastEvent.Labels::nodeHashId.name to
                        (build.nodeId?.let { HashUtil.encodeLongId(it) } ?: ""),
                    PipelineBuildStatusBroadCastEvent.Labels::hostIp.name to build.agentIp
                )
            )
        )
    }

    // RabbitMQ 断连时 StreamBridge 重连可阻塞数十秒。隔离广播与 V2 领取线程，避免任务已认领却无法返回。
    private val startEventExecutor = ThreadPoolExecutor(
        4, 4, 0L, TimeUnit.MILLISECONDS, LinkedBlockingQueue(256),
        { task -> Thread(task, "agent-v2-build-start-event").apply { isDaemon = true } }
    )

    @PreDestroy
    fun shutdown() {
        startEventExecutor.shutdown()
    }

    private fun broadcastBuildStarted(event: PipelineBuildStatusBroadCastEvent) {
        try {
            // 正常情况下维持先广播再返回的顺序。超时后让原发送继续，不重复投递或回退已认领的任务。
            startEventExecutor.submit { pipelineEventDispatcher.dispatch(event) }
                .get(START_EVENT_WAIT_SECONDS, TimeUnit.SECONDS)
        } catch (e: TimeoutException) {
            logger.warn("Build start broadcast still pending|buildId=${event.buildId}")
        } catch (e: RejectedExecutionException) {
            logger.error("Build start broadcast queue full or stopped|buildId=${event.buildId}", e)
        } catch (e: ExecutionException) {
            logger.warn("Build start broadcast failed|buildId=${event.buildId}", e.cause)
        } catch (e: InterruptedException) {
            Thread.currentThread().interrupt()
            logger.warn("Interrupted waiting for build start broadcast|buildId=${event.buildId}")
        }
    }

    fun prepareBuildPayload(owner: String, build: TDispatchThirdpartyAgentBuildRecord): ThirdPartyBuildInfo? {
        // 共享任务使用任务项目取凭据。取完后复核机器归属，同时读取节点当前的容器引擎。
        val docker = build.dockerInfo?.let { dockerService.prepareDockerInfo(build.projectId, it.data()) }
        val result = client.get(ServiceThirdPartyAgentResource::class).getAgentById(owner, build.agentId)
        val agent = result.data ?: return null
        if (result.isNotOk() || agent.status != AgentStatus.IMPORT_OK ||
            agent.transportMode != AgentTransportMode.WS_V2 || (agent.ownerProjectId ?: agent.projectId) != owner
        ) return null
        return ThirdPartyBuildInfo(
            projectId = build.projectId,
            buildId = build.buildId,
            vmSeqId = build.vmSeqId,
            workspace = build.workspace,
            pipelineId = build.pipelineId,
            dockerBuildInfo = docker?.copy(
                containerRuntime = agent.dockerConfig?.containerRuntime ?: AgentDockerConfig.DEFAULT_CONTAINER_RUNTIME
            ),
            executeCount = build.executeCount,
            containerHashId = build.containerHashId
        )
    }

    companion object {
        private const val START_EVENT_WAIT_SECONDS = 1L
        private val logger = LoggerFactory.getLogger(V2BuildService::class.java)
    }
}
