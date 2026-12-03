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
import com.tencent.devops.common.api.util.JsonUtil
import com.tencent.devops.common.redis.RedisOperation
import com.tencent.devops.environment.dao.NodeDao
import com.tencent.devops.environment.dao.thirdpartyagent.ThirdPartyAgentDao
import com.tencent.devops.environment.pojo.enums.AgentTransportMode
import com.tencent.devops.environment.pojo.enums.AgentType
import com.tencent.devops.environment.pojo.v2.AgentV2RegisterReq
import com.tencent.devops.environment.service.NodeWebsocketService
import com.tencent.devops.environment.service.thirdpartyagent.selectUpgradeCandidates
import com.tencent.devops.environment.utils.ThirdPartyAgentHeartbeatUtils
import com.tencent.devops.model.environment.tables.records.TEnvironmentThirdpartyAgentRecord
import com.tencent.devops.model.environment.tables.records.TNodeRecord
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

class AgentV2EnvironmentTest {

    private val kv = mutableMapOf<String, String>()
    private val redisOperation: RedisOperation = mockk()
    private val thirdPartyAgentDao: ThirdPartyAgentDao = mockk()
    private val gatewayClient: AgentGatewayClient = mockk()
    private val controlService: AgentV2ControlService = mockk(relaxed = true)

    @BeforeEach
    fun setUp() {
        kv.clear()
        every { redisOperation.get(any()) } answers { kv[firstArg()] }
        every { redisOperation.set(any(), any(), any(), any()) } answers {
            kv[firstArg()] = secondArg()
        }
        every { redisOperation.delete(any<String>()) } answers {
            kv.remove(firstArg()) != null
        }
    }

    private fun registrationService(): AgentV2ControlService {
        every { redisOperation.setNxEx(any(), any(), any(), false) } answers {
            kv.putIfAbsent(firstArg(), secondArg()) == null
        }
        val record = TEnvironmentThirdpartyAgentRecord().apply {
            id = 101L
            projectId = "project"
            agentType = "BUILD"
            status = AgentStatus.IMPORT_OK.status
        }
        every { thirdPartyAgentDao.getAgent(any(), 101L) } returns record
        every { thirdPartyAgentDao.saveAgent(any(), record, preserveSource = false) } just runs
        return AgentV2ControlService(
            dslContext = mockk(),
            thirdPartyAgentDao = thirdPartyAgentDao,
            nodeDao = mockk(),
            thirdPartAgentService = mockk(),
            importService = mockk(),
            agentInstallSessionRuntimeService = mockk(relaxed = true),
            slaveGatewayService = mockk(relaxed = true),
            thirdPartyAgentHeartbeatUtils = ThirdPartyAgentHeartbeatUtils(redisOperation),
            agentMetricService = mockk(),
            upgradeAttemptTracker = mockk(relaxUnitFun = true),
            gatewayClient = gatewayClient,
            webSocketDispatcher = mockk(),
            nodeWebsocketService = mockk(),
            commonConfig = mockk(relaxed = true),
            objectMapper = JsonUtil.getObjectMapper()
        )
    }

    @Test
    fun `重连使用真实任务数且旧网关缺失快照时不覆盖心跳`() {
        val service = registrationService()
        val req = AgentV2RegisterReq(projectId = "project", agentId = HashUtil.encodeLongId(101L))
        val normal = (1..12).joinToString(",") {
            """{"projectId":"p","buildId":"b-$it","vmSeqId":"1","workspace":"ws"}"""
        }
        val snapshot = """{"normalTasks":[$normal],"dockerTasks":[{"projectId":"p","buildId":"d","vmSeqId":"2"}]}"""
        val heartbeat = ThirdPartyAgentHeartbeatUtils(redisOperation)
        service.registerAgent(req.copy(runningBuildsJson = snapshot))
        val busy = heartbeat.getNewHeartbeat("project", 101L)!!
        assertEquals(12, busy.busyTaskSize)
        assertEquals(10, busy.taskList?.size)
        assertEquals(1, busy.dockerBusyTaskSize)
        assertEquals("d", busy.dockerTaskList?.single()?.buildId)
        for (missing in listOf(null, "{", "{}", """{"normalTasks":{},"dockerTasks":[]}""")) {
            service.registerAgent(req.copy(runningBuildsJson = missing))
            assertEquals(busy, heartbeat.getNewHeartbeat("project", 101L))
        }
        service.registerAgent(req.copy(runningBuildsJson = """{"normalTasks":null,"dockerTasks":[]}"""))
        val idle = heartbeat.getNewHeartbeat("project", 101L)!!
        assertEquals(0, idle.busyTaskSize)
        assertEquals(0, idle.dockerBusyTaskSize)
    }

    @Test
    fun `同步注册成功不重复回查和写库而降级或旧网关仍核对会话`() {
        val service = registrationService()
        val agent = HashUtil.encodeLongId(101L)
        service.registerAgent(AgentV2RegisterReq(projectId = "project", agentId = agent))
        fun online(session: String, payload: String) = service.handleGatewayMqMessage(
            """{"kind":"AGENT_ONLINE","agentId":"$agent","sessionId":"$session","payload":$payload}"""
        )
        online("active", """{"registrationApplied":true}""")
        verify(exactly = 0) { gatewayClient.onlineBatch(any()) }
        verify(exactly = 1) { thirdPartyAgentDao.saveAgent(any(), any(), false) }
        every { gatewayClient.onlineBatch(listOf(agent)) } returns AgentGatewayClient.GatewayOnlineBatchResp(
            states = mapOf(agent to AgentGatewayClient.GatewayOnlineItem("online", sessionId = "active"))
        )
        online("stale", """{"registrationApplied":false}""")
        verify(exactly = 1) { thirdPartyAgentDao.saveAgent(any(), any(), false) }
        online("active", """{"registrationApplied":false}""")
        online("active", "{}")
        verify(exactly = 3) { gatewayClient.onlineBatch(any()) }
        verify(exactly = 3) { thirdPartyAgentDao.saveAgent(any(), any(), false) }
    }

    @ParameterizedTest
    @ValueSource(strings = ["CREATE", "BUILD"])
    fun `V2 注册与异常上报仅对创作型 Agent 保护数据库中的来源`(type: String) {
        val nodes = mockk<NodeDao>(relaxUnitFun = true)
        val messages = mockk<NodeWebsocketService>(relaxed = true)
        val node = TNodeRecord().apply {
            nodeId = 201L
            createdUser = "creator"
            lastModifyUser = null
        }
        every { nodes.get(any(), "project", 201L) } returns node
        val service = AgentV2ControlService(
            dslContext = mockk(),
            thirdPartyAgentDao = thirdPartyAgentDao,
            nodeDao = nodes,
            thirdPartAgentService = mockk(),
            importService = mockk(),
            agentInstallSessionRuntimeService = mockk(relaxed = true),
            slaveGatewayService = mockk(relaxed = true),
            thirdPartyAgentHeartbeatUtils = mockk(relaxUnitFun = true),
            agentMetricService = mockk(),
            upgradeAttemptTracker = mockk(relaxUnitFun = true),
            gatewayClient = gatewayClient,
            webSocketDispatcher = mockk(relaxed = true),
            nodeWebsocketService = messages,
            commonConfig = mockk(relaxed = true),
            objectMapper = JsonUtil.getObjectMapper()
        )
        val record = TEnvironmentThirdpartyAgentRecord().apply {
            id = 101L
            nodeId = 201L
            projectId = "project"
            agentType = type
            status = AgentStatus.IMPORT_OK.status
        }
        val agentId = HashUtil.encodeLongId(record.id)
        val preserve = type == AgentType.CREATE.name
        every { thirdPartyAgentDao.getAgent(any(), 101L) } returns record
        every { thirdPartyAgentDao.saveAgent(any(), record, preserveSource = preserve) } just runs

        service.registerAgent(AgentV2RegisterReq(projectId = "project", agentId = agentId, arch = "arm64"))
        // 首次注册时最近修改人可为空，此时向创建人发送节点详情更新。
        verify(exactly = 1) { messages.buildDetailMessage("project", "creator") }
        verify(exactly = 1) { thirdPartyAgentDao.saveAgent(any(), record, preserveSource = preserve) }
        service.handleGatewayMqMessage(
            """{"kind":"AGENT_STATE_REPORT","agentId":"$agentId",
               "payload":{"eventType":"exit_error","body":{"errorEnum":"exit","message":"test"}}}"""
        )
        verify(exactly = 2) { thirdPartyAgentDao.saveAgent(any(), record, preserveSource = preserve) }
    }

    @Test
    fun `优先项目和普通项目跳过整页暂停机器后仍可填满升级额度`() {
        val all = (1L..9L).map { num ->
            TEnvironmentThirdpartyAgentRecord().apply {
                id = num
                projectId = if (num in listOf(1L, 2L, 8L)) "first" else "other"
            }
        }
        val selected = selectUpgradeCandidates(3, setOf("first"), { projects, cursor ->
            all.filter { it.id > cursor && (projects.isEmpty() || it.projectId in projects) }.take(2)
        }) { it.id >= 5L }
        org.junit.jupiter.api.Assertions.assertEquals(listOf(8L, 5L, 6L), selected.map { it.id })
    }

    @Test
    fun `V1 报告成功但版本未改变时保留防重试窗口`() {
        val tracker = AgentUpgradeAttemptTracker(redisOperation)
        tracker.recordDispatched("a", "v2", "")
        tracker.onUpgradeReported("a", true)
        assertFalse(tracker.evaluateBeforeUpgrade("a", "v1", null, "v2", "w"))
        tracker.onVersionReported("a", "v2", null)
        assertTrue(kv.isEmpty())
    }

    @Test
    fun `upgrade tracker pauses after 2 timeouts and resets on new target version`() {
        val tracker = AgentUpgradeAttemptTracker(redisOperation)
        val agentId = "ag_hash_1"

        assertTrue(tracker.evaluateBeforeUpgrade(agentId, "v1.0", "w1.0", "v2.0", "w1.0"))
        tracker.recordDispatched(agentId, "v2.0", "w1.0")
        // 15 分钟窗口内不重复下发
        assertFalse(tracker.evaluateBeforeUpgrade(agentId, "v1.0", "w1.0", "v2.0", "w1.0"))

        // 正在构建跳过时不计入失败次数
        tracker.onUpgradeReported(agentId, success = false)
        assertTrue(tracker.evaluateBeforeUpgrade(agentId, "v1.0", "w1.0", "v2.0", "w1.0"))

        // 模拟连续两次下发满 15 分钟仍未变更为目标版本 -> 触发暂停熔断
        kv["agent:upgrade:attempt:$agentId"] = JsonUtil.toJson(
            AgentUpgradeAttemptTracker.AttemptState(
                targetAgentVersion = "v2.0",
                targetWorkerVersion = "w1.0",
                failCount = 1,
                dispatchedAtMs = System.currentTimeMillis() - 16 * 60 * 1000L,
                paused = false
            ),
            false
        )
        assertFalse(tracker.evaluateBeforeUpgrade(agentId, "v1.0", "w1.0", "v2.0", "w1.0"))
        assertFalse(tracker.evaluateBeforeUpgrade(agentId, "v1.0", "w1.0", "v2.0", "w1.0"))

        // 服务端发布修复版 v2.1 后自动解除暂停
        assertTrue(tracker.evaluateBeforeUpgrade(agentId, "v1.0", "w1.0", "v2.1", "w1.0"))
    }

    @Test
    fun `reconcile job requires 2 offline strikes and trips 20 percent circuit breaker`() {
        val job = V2OnlineReconcileJob(
            dslContext = mockk(),
            thirdPartyAgentDao = thirdPartyAgentDao,
            gatewayClient = gatewayClient,
            controlService = controlService,
            redisOperation = redisOperation
        )

        val records = (1L..10L).map { idx ->
            TEnvironmentThirdpartyAgentRecord().apply {
                id = idx
                projectId = "proj-1"
                status = AgentStatus.IMPORT_OK.status
                transportMode = AgentTransportMode.WS_V2.name
            }
        }
        every {
            thirdPartyAgentDao.listByTransportModeAndStatusGtId(any(), AgentTransportMode.WS_V2, any(), 0L, any())
        } returns records
        every {
            thirdPartyAgentDao.listByTransportModeAndStatusGtId(any(), AgentTransportMode.WS_V2, any(), 10L, any())
        } returns emptyList()
        every { controlService.markV2AgentOffline(any(), any()) } just runs

        // 单机第 1 次 offline 仅计数不离线；第 2 次 offline 触发离线修正
        val firstHash = HashUtil.encodeLongId(1L)
        val statesOneOffline = records.associate { rec ->
            val h = HashUtil.encodeLongId(rec.id)
            val st = if (rec.id == 1L) AgentGatewayClient.STATE_OFFLINE else AgentGatewayClient.STATE_ONLINE
            h to AgentGatewayClient.GatewayOnlineItem(state = st)
        }
        every { gatewayClient.onlineBatch(any()) } returns
            AgentGatewayClient.GatewayOnlineBatchResp(degraded = false, states = statesOneOffline)

        job.runReconcileUnderLock()
        verify(exactly = 0) { controlService.markV2AgentOffline(any(), any()) }

        job.runReconcileUnderLock()
        verify(exactly = 1) { controlService.markV2AgentOffline(any(), firstHash) }

        // 已达离线阈值，写库前重查发现重连，不能再执行离线动作。
        job.runReconcileUnderLock()
        every { gatewayClient.onlineBatch(listOf(firstHash)) } returns AgentGatewayClient.GatewayOnlineBatchResp(
            degraded = false,
            states = mapOf(firstHash to AgentGatewayClient.GatewayOnlineItem(AgentGatewayClient.STATE_ONLINE))
        )
        job.runReconcileUnderLock()
        verify(exactly = 1) { controlService.markV2AgentOffline(any(), any()) }

        // 当 3/10 (30% > 20%) 同时满 2 次 offline 时触发熔断，拒绝批量标记离线
        val massOfflineStates = records.associate { rec ->
            val h = HashUtil.encodeLongId(rec.id)
            val st = if (rec.id in 2L..4L) AgentGatewayClient.STATE_OFFLINE else AgentGatewayClient.STATE_ONLINE
            h to AgentGatewayClient.GatewayOnlineItem(state = st)
        }
        every { gatewayClient.onlineBatch(any()) } returns
            AgentGatewayClient.GatewayOnlineBatchResp(degraded = false, states = massOfflineStates)

        job.runReconcileUnderLock()
        job.runReconcileUnderLock()
        verify(exactly = 1) { controlService.markV2AgentOffline(any(), any()) }
    }
}
