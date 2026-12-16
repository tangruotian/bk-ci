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

import ch.qos.logback.classic.Level
import ch.qos.logback.classic.Logger
import ch.qos.logback.classic.spi.ILoggingEvent
import ch.qos.logback.core.read.ListAppender
import com.fasterxml.jackson.databind.ObjectMapper
import com.tencent.devops.common.api.enums.AgentStatus
import com.tencent.devops.common.api.exception.ErrorCodeException
import com.tencent.devops.common.api.pojo.AgentResult
import com.tencent.devops.common.api.pojo.Result
import com.tencent.devops.common.client.Client
import com.tencent.devops.common.event.dispatcher.SampleEventDispatcher
import com.tencent.devops.common.redis.RedisOperation
import com.tencent.devops.dispatch.dao.v2.V2BuildDao
import com.tencent.devops.dispatch.dao.v2.V2DockerDebugDao
import com.tencent.devops.dispatch.pojo.enums.PipelineTaskStatus
import com.tencent.devops.dispatch.pojo.thirdpartyagent.BuildJobType
import com.tencent.devops.dispatch.pojo.thirdpartyagent.ThirdPartyBuildInfo
import com.tencent.devops.dispatch.pojo.thirdpartyagent.ThirdPartyDockerDebugInfo
import com.tencent.devops.environment.api.thirdpartyagent.ServiceThirdPartyAgentResource
import com.tencent.devops.environment.pojo.AgentDockerConfig
import com.tencent.devops.environment.pojo.enums.AgentTransportMode
import com.tencent.devops.environment.pojo.thirdpartyagent.ThirdPartyAgent
import com.tencent.devops.model.dispatch.tables.records.TDispatchThirdpartyAgentBuildRecord
import com.tencent.devops.model.dispatch.tables.records.TDispatchThirdpartyAgentDockerDebugRecord
import io.mockk.every
import io.mockk.just
import io.mockk.mockk
import io.mockk.runs
import io.mockk.verify
import org.jooq.JSON
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertNull
import org.junit.jupiter.api.Assertions.assertThrows
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.params.ParameterizedTest
import org.junit.jupiter.params.provider.ValueSource
import org.slf4j.LoggerFactory
import org.springframework.amqp.rabbit.connection.ConnectionFactory
import java.util.concurrent.ConcurrentHashMap

class V2BuildDispatcherTest {

    private val buildDao: V2BuildDao = mockk()
    private val gatewayClient: DispatchGatewayClient = mockk()
    private val agentService: V2BuildService = mockk()
    private val objectMapper = ObjectMapper()
    private val claim = BuildClaim("owner", "ag-v2", "s", "claim", false)
    private val locks = ConcurrentHashMap<String, String>()
    private val redis = mockk<RedisOperation>()
    private val dispatcher = V2BuildDispatcher(mockk(), buildDao, gatewayClient, agentService, redis)
    private val rec = buildRecord(302L, "b-1", "1")
    private val payload = ThirdPartyBuildInfo("proj-1", "b-1", "1", "/ws", "p-1", null, 1, "c-1")

    @BeforeEach
    fun setUp() {
        every { redis.getKeyByRedisName(any()) } answers { firstArg() }
        every { redis.setNxEx(any(), any(), any(), true) } answers {
            locks.putIfAbsent(firstArg(), secondArg()) == null
        }
        every { redis.execute<Long>(any(), any(), *anyVararg(), isRedisLock = true) } answers {
            val key = secondArg<List<String>>().single()
            if (locks.remove(key, arg<Array<Any?>>(2).single() as String)) 1L else 0L
        }
        every { gatewayClient.isConfigured() } returns true
        every { buildDao.fetchOneQueueBuild(any(), "ag-v2", any()) } returns rec
        every { buildDao.claimQueueBuild(any(), rec.id, "ag-v2") } returns true
        every { buildDao.rollbackQueueBuild(any(), rec.id, "ag-v2", any()) } returns true
        every { agentService.prepareBuildPayload("owner", rec) } returns payload
        every { buildDao.isCurrentClaim(any(), rec) } returns true
        every { agentService.emitBuildClaimedSideEffects(rec) } just runs
    }

    @Test
    fun `跨消费者慢队首不被后单抢先且不同类型可以独立领取`() {
        val other = V2BuildDispatcher(mockk(), buildDao, gatewayClient, agentService, redis)
        every { buildDao.fetchOneQueueBuild(any(), "ag-v2", BuildJobType.DOCKER) } returns null
        every { agentService.prepareBuildPayload("owner", rec) } answers {
            other.dispatchOne(claim)
            other.dispatchOne(claim.copy(projectId = "other", sessionId = "new", claimId = "new"))
            other.dispatchOne(claim.copy(docker = true))
            payload
        }
        every { gatewayClient.invoke("owner", "ag-v2", "ci.build.start", payload, claim = claim) } answers {
            other.dispatchOne(claim)
            DispatchGatewayClient.InvokeResp(data = objectMapper.readTree("""{"decision":"ACCEPTED"}"""))
        }
        every { agentService.emitBuildClaimedSideEffects(rec) } answers { assertTrue(locks.isEmpty()) }
        dispatcher.dispatchOne(claim)
        verify(exactly = 1) { buildDao.fetchOneQueueBuild(any(), "ag-v2", BuildJobType.BINARY) }
        verify(exactly = 1) { buildDao.fetchOneQueueBuild(any(), "ag-v2", BuildJobType.DOCKER) }
        verify(exactly = 1) { agentService.emitBuildClaimedSideEffects(rec) }
    }

    @Test
    fun `明确拒绝先回队再释放互斥，下一条意向能继续领取`() {
        val other = V2BuildDispatcher(mockk(), buildDao, gatewayClient, agentService, redis)
        respond(DispatchGatewayClient.InvokeResp(code = 1010, notSent = true))
        every { buildDao.rollbackQueueBuild(any(), rec.id, "ag-v2", any()) } answers {
            other.dispatchOne(claim)
            true
        }
        dispatcher.dispatchOne(claim)
        assertTrue(locks.isEmpty())
        every { buildDao.fetchOneQueueBuild(any(), "ag-v2", BuildJobType.BINARY) } returns null
        other.dispatchOne(claim)
        verify(exactly = 2) { buildDao.fetchOneQueueBuild(any(), "ag-v2", BuildJobType.BINARY) }
    }

    private fun respond(response: DispatchGatewayClient.InvokeResp) {
        every { gatewayClient.invoke("owner", "ag-v2", "ci.build.start", payload, claim = any()) } returns response
    }

    @Test
    fun `镜像调试仍区分建连失败和响应超时`() {
        listOf(java.net.ConnectException(), java.net.UnknownHostException(), java.net.NoRouteToHostException())
            .forEach { assertEquals(DispatchGatewayClient.CODE_OFFLINE, DispatchGatewayClient.transportErrorCode(it)) }
        assertEquals(
            DispatchGatewayClient.CODE_TIMEOUT,
            DispatchGatewayClient.transportErrorCode(java.net.SocketTimeoutException())
        )
    }

    @Test
    fun `空或畸形成功应答不能按接单成功或明确拒绝处理`() {
        val client = DispatchGatewayClient(objectMapper, mockk())
        val invalid = listOf("bad reply", "", "{}", """{"code":null}""", """{"code":"0"}""", """{"code":4294967296}""")
        for (body in invalid) {
            assertEquals(DispatchGatewayClient.CODE_UNAVAILABLE, client.decodeInvokeResponse(body).code)
        }
    }

    @ParameterizedTest
    @ValueSource(booleans = [true, false])
    fun `凭据查询期间机器迁移或任务取消均不能下发`(moved: Boolean) {
        every { agentService.prepareBuildPayload("owner", rec) } returns if (moved) null else payload
        every { buildDao.isCurrentClaim(any(), rec) } returns false
        dispatcher.dispatchOne(claim)
        verify(exactly = if (moved) 1 else 0) { buildDao.rollbackQueueBuild(any(), rec.id, "ag-v2", any()) }
    }

    @ParameterizedTest
    @ValueSource(booleans = [true, false])
    fun `每份领取意向只取一条且按共享项目读取任务按注册项目投递`(docker: Boolean) {
        respond(DispatchGatewayClient.InvokeResp(data = objectMapper.readTree("""{"decision":"ACCEPTED"}""")))
        val request = claim.copy(docker = docker)
        dispatcher.dispatchOne(request)
        val type = if (docker) BuildJobType.DOCKER else BuildJobType.BINARY
        verify(exactly = 1) { buildDao.fetchOneQueueBuild(any(), "ag-v2", type) }
        verify(exactly = 1) { agentService.prepareBuildPayload("owner", rec) }
        verify(exactly = 0) { agentService.prepareBuildPayload("proj-1", rec) }
        verify(exactly = 1) { gatewayClient.invoke("owner", "ag-v2", "ci.build.start", payload, claim = request) }
        verify(exactly = 1) { agentService.emitBuildClaimedSideEffects(rec) }
        verify(exactly = 0) { buildDao.rollbackQueueBuild(any(), any(), any(), any()) }
    }

    @Test
    fun `旧快照已无任务或被其他消费者抢先认领`() {
        every { buildDao.fetchOneQueueBuild(any(), "ag-v2", any()) } returns null andThen rec
        every { buildDao.claimQueueBuild(any(), rec.id, "ag-v2") } returns false
        repeat(2) { dispatcher.dispatchOne(claim) }
        verify(exactly = 0) { agentService.prepareBuildPayload(any(), any()) }
    }

    @ParameterizedTest
    @ValueSource(booleans = [false, true])
    fun `组装或投递抛出异常时记录错误并按原时间回队`(invoke: Boolean) {
        if (invoke) {
            every { gatewayClient.invoke("owner", "ag-v2", "ci.build.start", payload, claim = claim) } throws
                IllegalStateException()
        } else {
            every { agentService.prepareBuildPayload(any(), rec) } throws IllegalStateException()
        }
        val errors = deliveryErrors {
            assertThrows(IllegalStateException::class.java) { dispatcher.dispatchOne(claim) }
        }
        assertTrue("V2 build delivery failed" in errors.single())
        verify(exactly = 1) { buildDao.rollbackQueueBuild(any(), rec.id, "ag-v2", rec.updatedTime) }
        verify(exactly = 0) { agentService.emitBuildClaimedSideEffects(any()) }
        assertTrue(locks.isEmpty())
    }

    @ParameterizedTest
    @ValueSource(strings = ["BUSY", "RETRY_LATER", "STALE", "OFFLINE", "UNKNOWN", "NOT_SENT", "TRUNCATED", "ERROR"])
    fun `只有明确接单才保留认领，其余按原时间回队`(decision: String) {
        val accepted = objectMapper.readTree("""{"decision":"ACCEPTED"}""")
        val result = when (decision) {
            "STALE" -> DispatchGatewayClient.InvokeResp(code = 1010, notSent = true)
            "OFFLINE" -> DispatchGatewayClient.InvokeResp(code = 1001)
            "NOT_SENT" -> DispatchGatewayClient.InvokeResp(data = accepted, notSent = true)
            "TRUNCATED" -> DispatchGatewayClient.InvokeResp(data = accepted, truncated = true)
            "ERROR" -> DispatchGatewayClient.InvokeResp(code = 1500, data = accepted)
            else -> DispatchGatewayClient.InvokeResp(data = objectMapper.readTree("""{"decision":"$decision"}"""))
        }
        respond(result)
        val errors = deliveryErrors { dispatcher.dispatchOne(claim) }
        assertEquals(decision in setOf("BUSY", "RETRY_LATER", "STALE"), errors.isEmpty())
        verify(exactly = 1) { buildDao.rollbackQueueBuild(any(), rec.id, "ag-v2", rec.updatedTime) }
        verify(exactly = 0) { agentService.emitBuildClaimedSideEffects(any()) }
    }

    @ParameterizedTest
    @ValueSource(ints = [0, 1006, 1007, 1500, 1503, 1999])
    fun `缺失接单确认时记录错误并回队，恢复后同一领取请求可继续`(code: Int) {
        val attempts = if (code == 1503) 4 else 1
        respond(DispatchGatewayClient.InvokeResp(code, httpStatus = if (code == 1503) 503 else null))
        val errors = deliveryErrors {
            repeat(attempts) { dispatcher.dispatchOne(claim) }
            verify(exactly = attempts) { buildDao.rollbackQueueBuild(any(), rec.id, rec.agentId, rec.updatedTime) }
            verify(exactly = 0) { agentService.emitBuildClaimedSideEffects(any()) }
            respond(DispatchGatewayClient.InvokeResp(data = objectMapper.readTree("""{"decision":"ACCEPTED"}""")))
            dispatcher.dispatchOne(claim)
        }
        assertEquals(attempts, errors.size)
        errors.forEach { message ->
            assertTrue("V2 build delivery failed" in message)
            assertTrue("agentId=ag-v2|buildId=b-1|vmSeqId=1|executeCount=1|code=$code" in message)
            if (code == 1503) assertTrue("httpStatus=503" in message)
        }
        verify(exactly = attempts) { buildDao.rollbackQueueBuild(any(), any(), any(), any()) }
        verify(exactly = 1) { agentService.emitBuildClaimedSideEffects(rec) }
    }

    private fun deliveryErrors(block: () -> Unit): List<String> {
        val logger = LoggerFactory.getLogger(V2BuildDispatcher::class.java) as Logger
        val appender = ListAppender<ILoggingEvent>().apply { start() }
        logger.addAppender(appender)
        try {
            block()
            return appender.list.filter { it.level == Level.ERROR }.map { it.formattedMessage }
        } finally {
            logger.detachAppender(appender)
            appender.stop()
        }
    }

    @ParameterizedTest
    @ValueSource(booleans = [false, true])
    fun `仅网关配置完整的实例自动领取`(configured: Boolean) {
        val broker = mockk<ConnectionFactory>(relaxed = true)
        every { gatewayClient.isConfigured() } returns configured
        val config = DispatchV2MqConfiguration(mockk(), buildDao, gatewayClient, redis, objectMapper, broker)
        val listener = config.dispatchAgentV2ListenerContainer(
            broker, mockk(), config.dispatchAgentV2Queue(), dispatcher
        )
        assertEquals(configured, listener.isAutoStartup)
    }

    @ParameterizedTest
    @ValueSource(strings = ["lookup", "missing", "payload", "recheck", "revoked", "claimed", "v1", "timeout"])
    fun `镜像调试只在明确未发送且仍在排队时置失败`(scenario: String) {
        val client = mockk<Client>()
        val agents = mockk<ServiceThirdPartyAgentResource>()
        val dao = mockk<V2DockerDebugDao>()
        every { client.get(ServiceThirdPartyAgentResource::class) } returns agents
        val service = V2DockerService(client, mockk(), dao, gatewayClient, true)
        val agent = mockk<ThirdPartyAgent>()
        every { agent.status } returns AgentStatus.IMPORT_OK
        every { agent.transportMode } returns
            if (scenario == "v1") AgentTransportMode.HTTP_V1 else AgentTransportMode.WS_V2
        every { agent.ownerProjectId } returns "owner"
        every { agent.dockerConfig } returns AgentDockerConfig(containerRuntime = "podman")
        var accesses = 0
        every { agents.getAgentById("shared", "a") } answers {
            accesses++
            when {
                scenario == "lookup" || (scenario == "recheck" && accesses == 2) -> error("lookup failed")
                scenario == "missing" || (scenario == "revoked" && accesses == 2) ->
                    AgentResult(AgentStatus.DELETE, null)
                else -> AgentResult(AgentStatus.IMPORT_OK, agent)
            }
        }
        every { dao.updateStatusById(any(), 100L, PipelineTaskStatus.FAILURE, any(), true) } returns
            (scenario != "claimed")
        every { dao.updateStatusById(any(), 100L, PipelineTaskStatus.RUNNING, null) } returns true
        every { gatewayClient.invoke("owner", "a", "ci.docker_debug.start", any(), 28000L) } answers {
            assertEquals("podman", arg<ThirdPartyDockerDebugInfo>(3).containerRuntime)
            DispatchGatewayClient.InvokeResp(DispatchGatewayClient.CODE_TIMEOUT)
        }
        every { dao.getDebugById(any(), 100L) } answers {
            if (scenario == "payload" || scenario == "claimed") error("payload failed")
            TDispatchThirdpartyAgentDockerDebugRecord().apply {
                id = 100L
                projectId = "shared"
                agentId = "a"
                pipelineId = "p"
                buildId = "b"
                vmSeqId = "1"
                userId = "tester"
                workspace = "/ws"
                dockerInfo = JSON.valueOf("""{"agentId":"a","secretKey":"s","image":"img"}""")
            }
        }
        fun start() = service.dispatchDebug("shared", "a", 100L)
        when (scenario) {
            "v1", "timeout", "claimed" -> assertNull(start())
            else -> assertThrows(ErrorCodeException::class.java) { start() }
        }
        verify(exactly = if (scenario == "v1" || scenario == "timeout") 0 else 1) {
            dao.updateStatusById(any(), 100L, PipelineTaskStatus.FAILURE, any(), true)
        }
        verify(exactly = if (scenario == "timeout") 1 else 0) {
            gatewayClient.invoke("owner", "a", "ci.docker_debug.start", any(), 28000L)
        }
        if (scenario == "revoked") assertEquals(2, accesses)
        if (scenario == "v1") verify(exactly = 0) { dao.getDebugById(any(), any()) }
    }

    @Test
    fun `镜像构建和调试复用同一份凭据及参数转换`() {
        val service = V2DockerService(mockk(), mockk(), mockk(), gatewayClient, true)
        val info = service.prepareDockerInfo(
            "shared",
            """{"agentId":"a","secretKey":"s","image":"img","credential":{"user":"u","password":"p"}}"""
        )
        assertEquals("img", info.image)
        assertEquals("u", info.credential?.user)
        assertEquals("p", info.credential?.password)
        assertNull(info.credential?.errMsg)
    }

    @Test
    fun `共享 Docker 任务保留入队资源限制并在领取时使用节点的容器引擎`() {
        val client = mockk<Client>()
        val resource = mockk<ServiceThirdPartyAgentResource>()
        val agent = mockk<ThirdPartyAgent>()
        every { client.get(ServiceThirdPartyAgentResource::class) } returns resource
        every { resource.getAgentById("owner", "ag-v2") } returns AgentResult(AgentStatus.IMPORT_OK, agent)
        every { agent.status } returns AgentStatus.IMPORT_OK
        every { agent.transportMode } returns AgentTransportMode.WS_V2
        every { agent.ownerProjectId } returns "owner"
        every { agent.dockerConfig } returns AgentDockerConfig(containerRuntime = "podman")
        val docker = V2DockerService(client, mockk(), mockk(), gatewayClient, true)
        val service = V2BuildService(client, docker, mockk())
        rec.dockerInfo = JSON.valueOf(
            """{"agentId":"ag-v2","secretKey":"s","image":"img","options":{"cpus":"2","memory":"1g"}}"""
        )
        val info = service.prepareBuildPayload("owner", rec)!!
        assertEquals("proj-1", info.projectId)
        assertEquals("podman", info.dockerBuildInfo?.containerRuntime)
        assertEquals("2", info.dockerBuildInfo?.options?.cpus)
        assertEquals("1g", info.dockerBuildInfo?.options?.memory)
        verify(exactly = 1) { resource.getAgentById(any(), any(), any()) }
    }

    @Test
    fun `真实 V2 组装走任务项目，明确接单后才通知并广播`() {
        val client = mockk<Client>()
        val resource = mockk<ServiceThirdPartyAgentResource>()
        val events = mockk<SampleEventDispatcher>(relaxed = true)
        val agent = mockk<ThirdPartyAgent>()
        every { client.get(ServiceThirdPartyAgentResource::class) } returns resource
        every { resource.getAgentById("owner", "ag-v2") } returns AgentResult(AgentStatus.IMPORT_OK, agent)
        every { agent.status } returns AgentStatus.IMPORT_OK
        every { agent.ownerProjectId } returns "owner"
        every { resource.agentTaskStarted("proj-1", "p-1", "b-1", "1", "ag-v2") } returns Result(true)
        val service = V2BuildService(client, mockk(), events)
        val real = V2BuildDispatcher(mockk(), buildDao, gatewayClient, service, redis)
        try {
            every { gatewayClient.invoke("owner", "ag-v2", "ci.build.start", any(), claim = claim) } answers {
                assertEquals(payload, arg<ThirdPartyBuildInfo>(3))
                DispatchGatewayClient.InvokeResp(0, data = objectMapper.readTree("""{"decision":"ACCEPTED"}"""))
            }
            every { agent.transportMode } returns AgentTransportMode.HTTP_V1
            real.dispatchOne(claim)
            verify(exactly = 0) { resource.agentTaskStarted(any(), any(), any(), any(), any()) }
            verify(exactly = 0) { events.dispatch(*anyVararg()) }
            every { agent.transportMode } returns AgentTransportMode.WS_V2
            real.dispatchOne(claim)
            verify(exactly = 1) { resource.agentTaskStarted("proj-1", "p-1", "b-1", "1", "ag-v2") }
            verify(exactly = 1) { events.dispatch(*anyVararg()) }
            verify(exactly = 1) { buildDao.rollbackQueueBuild(any(), rec.id, rec.agentId, rec.updatedTime) }
        } finally {
            service.shutdown()
        }
    }

    private fun buildRecord(idVal: Long, buildIdVal: String, seqVal: String): TDispatchThirdpartyAgentBuildRecord {
        return TDispatchThirdpartyAgentBuildRecord().apply {
            id = idVal
            updatedTime = java.time.LocalDateTime.now()
            projectId = "proj-1"
            agentId = "ag-v2"
            pipelineId = "p-1"
            buildId = buildIdVal
            vmSeqId = seqVal
            workspace = "/ws"
            executeCount = 1
            containerHashId = "c-1"
            agentIp = "127.0.0.1"
            status = PipelineTaskStatus.QUEUE.status
        }
    }
}
