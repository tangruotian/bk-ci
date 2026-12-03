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
import com.tencent.devops.common.client.Client
import com.tencent.devops.common.redis.RedisOperation
import com.tencent.devops.dispatch.dao.ThirdPartyAgentBuildDao
import com.tencent.devops.dispatch.pojo.enums.PipelineTaskStatus
import com.tencent.devops.dispatch.pojo.thirdpartyagent.BuildJobType
import com.tencent.devops.dispatch.pojo.thirdpartyagent.ThirdPartyBuildInfo
import com.tencent.devops.dispatch.service.ThirdPartyAgentService
import com.tencent.devops.environment.api.thirdpartyagent.ServiceThirdPartyAgentResource
import com.tencent.devops.environment.pojo.enums.AgentTransportMode
import com.tencent.devops.environment.pojo.thirdpartyagent.ThirdPartyAgent
import com.tencent.devops.model.dispatch.tables.records.TDispatchThirdpartyAgentBuildRecord
import io.mockk.every
import io.mockk.just
import io.mockk.mockk
import io.mockk.runs
import io.mockk.verify
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertFalse
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.params.ParameterizedTest
import org.junit.jupiter.params.provider.ValueSource

class V2BuildDispatcherTest {

    private val kv = mutableMapOf<String, String>()
    private val redisOperation: RedisOperation = mockk(relaxed = true)
    private val buildDao: ThirdPartyAgentBuildDao = mockk()
    private val gatewayClient: DispatchGatewayClient = mockk()
    private val agentService: ThirdPartyAgentService = mockk()
    private val objectMapper = ObjectMapper()

    @Test
    fun `only failures before connecting are safe to retry immediately`() {
        listOf(java.net.ConnectException(), java.net.UnknownHostException(), java.net.NoRouteToHostException())
            .forEach { assertEquals(DispatchGatewayClient.CODE_OFFLINE, DispatchGatewayClient.transportErrorCode(it)) }
        assertEquals(
            DispatchGatewayClient.CODE_TIMEOUT,
            DispatchGatewayClient.transportErrorCode(java.net.SocketTimeoutException())
        )
    }

    @BeforeEach
    fun setUp() {
        kv.clear()
        every { redisOperation.getKeyByRedisName(any()) } answers { firstArg() }
        every { redisOperation.get(any()) } answers { kv[firstArg()] }
        every { redisOperation.set(any(), any(), any(), any()) } answers {
            kv[firstArg()] = secondArg()
        }
        every { redisOperation.setNxEx(any(), any(), any(), true) } answers {
            val k = firstArg<String>()
            if (kv.containsKey(k)) {
                false
            } else {
                kv[k] = secondArg()
                true
            }
        }
        every { redisOperation.execute<Long>(any(), any(), *anyVararg(), isRedisLock = true) } answers {
            val key = secondArg<List<String>>().single()
            kv.remove(key)
            1L
        }
        every { redisOperation.delete(any<String>()) } answers {
            kv.remove(firstArg()) != null
        }
        every { gatewayClient.isConfigured() } returns true
        every { agentService.emitBuildClaimedSideEffects(any()) } just runs
    }

    @Test
    fun `accepted task drains FIFO and busy task rolls back with busy hint`() {
        val dispatcher = V2BuildDispatcher(
            dslContext = mockk(),
            thirdPartyAgentBuildDao = buildDao,
            redisOperation = redisOperation,
            gatewayClient = gatewayClient,
            thirdPartyAgentService = agentService
        )

        val rec1 = buildRecord(101L, "b-1", "1")
        val rec2 = buildRecord(102L, "b-2", "1")
        val queue = ArrayDeque(listOf(rec1, rec2))

        every { buildDao.fetchOneQueueBuild(any(), "ag-v2", BuildJobType.BINARY) } answers {
            queue.firstOrNull()
        }
        every { buildDao.claimQueueBuild(any(), any(), "ag-v2") } answers {
            queue.removeFirst()
            true
        }
        every {
            buildDao.rollbackQueueBuild(any(), 102L, "ag-v2", rec2.updatedTime)
        } answers {
            queue.addFirst(rec2)
            true
        }
        every { agentService.prepareBuildPayload(any(), any()) } answers {
            val r = secondArg<TDispatchThirdpartyAgentBuildRecord>()
            ThirdPartyBuildInfo(r.projectId, r.buildId, r.vmSeqId, "/ws", r.pipelineId, null, 1, "c-1")
        }

        val acceptedJson = objectMapper.readTree("""{"decision":"ACCEPTED"}""")
        val busyJson = objectMapper.readTree("""{"decision":"BUSY","reason":"slot_full"}""")
        every { gatewayClient.invoke("owner", "ag-v2", "ci.build.start", any(), any(), any()) } returnsMany listOf(
            DispatchGatewayClient.InvokeResp(code = 0, data = acceptedJson),
            DispatchGatewayClient.InvokeResp(code = 0, data = busyJson),
            DispatchGatewayClient.InvokeResp(code = 0, data = acceptedJson)
        )

        val firstAccepted = dispatcher.drainAgentQueue("owner", "ag-v2", BuildJobType.BINARY)
        assertEquals(1, firstAccepted)
        verify(exactly = 2) { agentService.prepareBuildPayload("proj-1", any()) }
        assertTrue(dispatcher.isBusyHintActive("ag-v2", BuildJobType.BINARY))
        assertEquals(1, queue.size)
        assertEquals(102L, queue.first().id)
        verify(exactly = 1) { agentService.emitBuildClaimedSideEffects(rec1) }
        verify(exactly = 0) { agentService.emitBuildClaimedSideEffects(rec2) }

        // busy_hint 生效期间不会无谓重推
        assertEquals(0, dispatcher.drainAgentQueue("owner", "ag-v2", BuildJobType.BINARY))

        // 构建完成释放槽位：清除 busy_hint 后立即推出第二条任务
        dispatcher.clearBusyHint("ag-v2", isDocker = false)
        assertFalse(dispatcher.isBusyHintActive("ag-v2", BuildJobType.BINARY))
        val secondAccepted = dispatcher.drainAgentQueue("owner", "ag-v2", BuildJobType.BINARY)
        assertEquals(1, secondAccepted)
        assertTrue(queue.isEmpty())
        verify(exactly = 1) { agentService.emitBuildClaimedSideEffects(rec2) }
    }

    @Test
    fun `改派或被 V1 抢先认领后不再推送旧任务`() {
        val dispatcher = V2BuildDispatcher(mockk(), buildDao, redisOperation, gatewayClient, agentService)
        val rec = buildRecord(301L, "b-reassigned", "1")
        every { buildDao.fetchOneQueueBuild(any(), "ag-v2", BuildJobType.BINARY) } returns rec
        every { buildDao.claimQueueBuild(any(), 301L, "ag-v2") } returns false

        assertEquals(0, dispatcher.drainAgentQueue("proj-1", "ag-v2", BuildJobType.BINARY))
        verify(exactly = 1) { buildDao.claimQueueBuild(any(), 301L, "ag-v2") }
        verify(exactly = 0) { agentService.prepareBuildPayload(any(), any()) }
        verify(exactly = 0) { gatewayClient.invoke(any(), any(), any(), any(), any(), any()) }
        verify(exactly = 0) { agentService.emitBuildClaimedSideEffects(any()) }
    }

    @ParameterizedTest
    @ValueSource(ints = [1006, 1007, 1500, 1503])
    fun `unconfirmed delivery leaves build RUNNING without immediate rollback`(code: Int) {
        val dispatcher = V2BuildDispatcher(
            dslContext = mockk(),
            thirdPartyAgentBuildDao = buildDao,
            redisOperation = redisOperation,
            gatewayClient = gatewayClient,
            thirdPartyAgentService = agentService
        )

        val rec = buildRecord(201L, "b-timeout", "1")
        every { buildDao.fetchOneQueueBuild(any(), "ag-v2", BuildJobType.BINARY) } returns rec
        every { buildDao.claimQueueBuild(any(), 201L, "ag-v2") } returns true
        every { agentService.prepareBuildPayload(any(), any()) } returns
            ThirdPartyBuildInfo("proj-1", "b-timeout", "1", "/ws", "p-1", null, 1, "c-1")
        every { gatewayClient.invoke("proj-1", "ag-v2", "ci.build.start", any(), any(), any()) } returns
            DispatchGatewayClient.InvokeResp(code = code, errorMsg = "deadline exceeded")

        val count = dispatcher.drainAgentQueue("proj-1", "ag-v2", BuildJobType.BINARY)
        assertEquals(0, count)
        verify(exactly = 0) {
            buildDao.rollbackQueueBuild(any(), 201L, any(), any())
        }
    }

    @Test
    fun `单台机器查询异常不跳过同页其他目标且游标继续前进`() {
        val dispatcher = mockk<V2BuildDispatcher>(relaxUnitFun = true)
        val client = mockk<Client>()
        val agents = mockk<ServiceThirdPartyAgentResource>()
        every { client.get(ServiceThirdPartyAgentResource::class) } returns agents
        every { agents.getAgentByIdGlobal("shared", "bad-owner") } throws IllegalStateException("unavailable")
        val reconciler = V2BuildReconciler(
            mockk(), buildDao, dispatcher, gatewayClient, client, redisOperation, objectMapper
        )
        reconciler.cacheTransportMode("shared", "healthy", AgentTransportMode.WS_V2, "owner")
        every { dispatcher.isBusyHintActive(any(), any()) } returns false
        every { dispatcher.isBusyHintActive("bad-hint", any()) } throws IllegalStateException("redis")
        every { buildDao.listStaleQueueTargets(any(), any(), 200, 0L) } returns (1L..200L).map { id ->
            val agent = when (id) {
                1L -> "bad-owner"
                2L -> "bad-hint"
                else -> "healthy"
            }
            ThirdPartyAgentBuildDao.StaleTarget(id, "shared", agent, true)
        }
        reconciler.runScanOnce()
        verify(exactly = 1) { agents.getAgentByIdGlobal("shared", "bad-owner") }
        verify(exactly = 1) { dispatcher.submitAsync("owner", "healthy", true) }
        assertEquals("200", kv["dispatch:v2:queue:cursor"])
    }

    @Test
    fun `完工复用节点归属与模式并跳过 V1 的远程调用`() {
        val dispatcher = mockk<V2BuildDispatcher>(relaxUnitFun = true)
        val reconciler = mockk<V2BuildReconciler>()
        val hooks = DefaultAgentV2DispatchHooks(mockk(), dispatcher, reconciler, gatewayClient, mockk(), mockk())
        val agent = mockk<ThirdPartyAgent>()
        every { agent.agentId } returns "a"
        every { agent.transportMode } returns AgentTransportMode.HTTP_V1
        hooks.onBuildSlotReleased(agent, false)
        verify(exactly = 0) { dispatcher.resumeAsync(any(), any(), any()) }
        every { agent.transportMode } returns AgentTransportMode.WS_V2
        every { agent.ownerProjectId } returns "owner"
        hooks.onBuildSlotReleased(agent, true)
        verify(exactly = 1) { dispatcher.resumeAsync("owner", "a", true) }
        verify(exactly = 0) { reconciler.ownerIfV2(any(), any()) }
    }

    private fun buildRecord(idVal: Long, buildIdVal: String, seqVal: String): TDispatchThirdpartyAgentBuildRecord {
        return TDispatchThirdpartyAgentBuildRecord().apply {
            id = idVal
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
