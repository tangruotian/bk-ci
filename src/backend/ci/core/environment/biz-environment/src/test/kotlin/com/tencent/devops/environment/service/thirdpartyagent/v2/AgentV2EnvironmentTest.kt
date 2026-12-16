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

import com.github.benmanes.caffeine.cache.Cache
import com.tencent.devops.common.api.enums.AgentStatus
import com.tencent.devops.common.api.util.HashUtil
import com.tencent.devops.common.api.util.JsonUtil
import com.tencent.devops.common.redis.RedisOperation
import com.tencent.devops.environment.dao.NodeDao
import com.tencent.devops.environment.dao.thirdpartyagent.ThirdPartyAgentDao
import com.tencent.devops.environment.dao.thirdpartyagent.v2.AgentV2Dao
import com.tencent.devops.environment.model.AgentProps
import com.tencent.devops.environment.pojo.AgentUpgradeType
import com.tencent.devops.environment.pojo.enums.AgentTransportMode
import com.tencent.devops.environment.pojo.enums.AgentType
import com.tencent.devops.environment.pojo.v2.AgentUpgradeMarker
import com.tencent.devops.environment.pojo.v2.AgentV2RegisterReq
import com.tencent.devops.environment.service.NodeSpecService
import com.tencent.devops.environment.service.NodeWebsocketService
import com.tencent.devops.environment.service.thirdpartyagent.AgentUpgradeJob
import com.tencent.devops.environment.service.thirdpartyagent.selectUpgradeCandidates
import com.tencent.devops.environment.service.thirdpartyagent.upgrade.AgentPropsScope
import com.tencent.devops.environment.service.thirdpartyagent.upgrade.AgentScope
import com.tencent.devops.environment.service.thirdpartyagent.upgrade.ProjectScope
import com.tencent.devops.environment.utils.ThirdPartyAgentHeartbeatUtils
import com.tencent.devops.model.environment.tables.records.TEnvironmentThirdpartyAgentRecord
import com.tencent.devops.model.environment.tables.records.TNodeRecord
import io.mockk.every
import io.mockk.just
import io.mockk.mockk
import io.mockk.runs
import io.mockk.verify
import java.util.concurrent.ExecutorService
import java.util.concurrent.TimeUnit
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertFalse
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.params.ParameterizedTest
import org.junit.jupiter.params.provider.ValueSource
import org.springframework.test.util.ReflectionTestUtils

class AgentV2EnvironmentTest {

    private val kv = mutableMapOf<String, String>()
    private val redisOperation: RedisOperation = mockk()
    private val agentV2Dao: AgentV2Dao = mockk()
    private val gatewayClient: AgentGatewayClient = mockk()
    private val nodeSpecService = mockk<NodeSpecService>(relaxUnitFun = true)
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
        every { redisOperation.delete(any<Collection<String>>()) } answers {
            firstArg<Collection<String>>().forEach { kv.remove(it) }
        }
    }

    @Test
    fun `网关配置变更只向 V2 推送且关闭时不回查数据库`() {
        val hooks = DefaultAgentV2Hooks(
            mockk(), agentV2Dao, gatewayClient, controlService, mockk(), mockk(), mockk(), mockk(), redisOperation
        )
        fun agent(key: Long, mode: AgentTransportMode) = TEnvironmentThirdpartyAgentRecord().apply {
            id = key
            projectId = "project"
            transportMode = mode.name
        }
        val v1 = agent(1L, AgentTransportMode.HTTP_V1)
        val v2 = agent(2L, AgentTransportMode.WS_V2)
        val ids = listOf(v1.id, v2.id)
        try {
            every { gatewayClient.isConfigured() } returns false
            hooks.pushGatewayConfig(ids)
            verify(exactly = 0) { agentV2Dao.listByIds(any(), any()) }

            every { gatewayClient.isConfigured() } returns true
            every { agentV2Dao.listByIds(any(), ids) } returns listOf(v1, v2)
            every { gatewayClient.pushBatch(any()) } returns emptyList()
            hooks.pushGatewayConfig(ids)
            verify(exactly = 0) { controlService.buildConfigPayload(v1) }
            verify(exactly = 1) {
                gatewayClient.pushBatch(match { it.singleOrNull()?.agentId == HashUtil.encodeLongId(v2.id) })
            }
        } finally {
            hooks.shutdown()
        }
    }

    @ParameterizedTest
    @ValueSource(strings = ["HTTP_V1", "WS_V2"])
    fun `locked components do not reserve the last upgrade slot for either protocol`(mode: String) {
        val props = mockk<AgentPropsScope>(relaxed = true)
        val scope = mockk<AgentScope>(relaxed = true)
        val projects = mockk<ProjectScope>(relaxed = true)
        val hooks = mockk<AgentV2Hooks>(relaxed = true)
        every { redisOperation.getKeyByRedisName(any()) } answers { firstArg() }
        every { redisOperation.setNxEx(any(), any(), any(), true) } returns true
        every { redisOperation.execute<Long>(any(), any(), any(), isRedisLock = true) } returns 1L
        every { props.getMaxParallelUpgradeCount() } returns 1
        every { props.getAgentVersion() } returns "target"
        every { props.getWorkerVersion() } returns "worker"
        every { props.parseAgentProps(null) } returns null
        every { scope.getAgentMaxUpgradeCount() } returns null
        every { scope.checkLockUpgrade(HashUtil.encodeLongId(1L), AgentUpgradeType.GO_AGENT) } returns true
        every { projects.fetchInPriorityUpgradeProject(any()) } returns emptySet()
        every { projects.checkInPriorityUpgradeProjectOrEmpty(any(), any()) } returns true
        val sharedDao = mockk<ThirdPartyAgentDao>()
        val policy = V2UpgradePolicy(mockk(), agentV2Dao, props, scope, projects)
        every { hooks.canSelectUpgrade(any(), any(), any(), any()) } answers {
            policy.isCandidate(firstArg(), secondArg(), thirdArg(), arg(3))
        }
        fun candidate(agentId: Long, protocol: String) = TEnvironmentThirdpartyAgentRecord().apply {
            id = agentId
            projectId = "project"
            agentType = AgentType.CREATE.name
            status = AgentStatus.IMPORT_OK.status
            masterVersion = "old"
            version = "worker"
            transportMode = protocol
        }
        val first = candidate(1L, mode)
        val second = candidate(2L, AgentTransportMode.WS_V2.name)
        every {
            sharedDao.listByStatusAndProjectGtId(any(), any(), any(), 0L, any(), null)
        } returns listOf(first, second)
        val job = AgentUpgradeJob(redisOperation, props, scope, mockk(), sharedDao, mockk(), projects, hooks)
        job.updateCanUpgradeAgentList()
        verify(exactly = 1) { scope.setCanUpgradeAgents(listOf(2L)) }

        first.version = "old-worker"
        job.updateCanUpgradeAgentList()
        verify(exactly = 1) { scope.setCanUpgradeAgents(listOf(1L)) }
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
        every { agentV2Dao.getAgent(any(), 101L) } returns record
        every { agentV2Dao.saveActiveAgent(any(), record, preserveSource = false) } returns true
        every { agentV2Dao.saveV2Report(any(), record, any()) } just runs
        return AgentV2ControlService(
            dslContext = mockk(),
            agentV2Dao = agentV2Dao,
            nodeDao = mockk { every { get(any(), any(), any()) } returns null },
            actionService = mockk(),
            importService = mockk(relaxed = true),
            agentInstallSessionRuntimeService = mockk(relaxed = true),
            collectorManifestService = mockk(relaxed = true),
            heartbeatStore = AgentV2HeartbeatStore(redisOperation),
            nodeSpecService = nodeSpecService,
            agentMetricService = mockk(),
            gatewayClient = gatewayClient,
            webSocketDispatcher = mockk(),
            nodeWebsocketService = mockk(),
            commonConfig = mockk(relaxed = true),
            objectMapper = JsonUtil.getObjectMapper()
        )
    }

    @Test
    fun `导入未完成不能切换协议，注册中删除也不能成功`() {
        val service = registrationService()
        val record = agentV2Dao.getAgent(mockk(), 101L)!!
        val req = AgentV2RegisterReq(projectId = "project", agentId = HashUtil.encodeLongId(101L))
        record.status = AgentStatus.UN_IMPORT_OK.status
        record.transportMode = AgentTransportMode.HTTP_V1.name
        record.createdUser = "creator"
        assertTrue(runCatching { service.registerAgent(req) }.exceptionOrNull() is IllegalStateException)
        assertEquals(AgentTransportMode.HTTP_V1.name, record.transportMode)
        record.status = AgentStatus.IMPORT_OK.status
        every { agentV2Dao.saveActiveAgent(any(), record, false) } returns false
        every { agentV2Dao.getAgent(any(), 101L) } returnsMany listOf(record, null)
        assertEquals(null, service.registerAgent(req))
    }

    @Test
    fun `安装会话刚写入的并发优先于注册快照`() {
        val service = registrationService()
        val before = agentV2Dao.getAgent(mockk(), 101L)!!
        val after = TEnvironmentThirdpartyAgentRecord().apply {
            id = 101L
            projectId = "project"
            status = AgentStatus.IMPORT_OK.status
            parallelTaskCount = 6
        }
        every { agentV2Dao.getAgent(any(), 101L) } returnsMany listOf(before, after)
        every { agentV2Dao.saveActiveAgent(any(), after, false) } returns true
        val config = service.registerAgent(
            AgentV2RegisterReq(
                projectId = "project", agentId = HashUtil.encodeLongId(101L),
                runningBuildsJson = """{"normalTasks":[],"dockerTasks":[],"parallelTaskCount":2}"""
            )
        )
        assertEquals(6, config?.parallelTaskCount)
    }

    @Test
    fun `首次并发沿用本地配置且不覆盖后台值，明确空版本会清除旧值`() {
        val service = registrationService()
        val record = agentV2Dao.getAgent(mockk(), 101L)!!
        record.dockerParallelTaskCount = 3
        record.version = "old"
        val req = AgentV2RegisterReq(
            projectId = "project", agentId = HashUtil.encodeLongId(101L), workerVersion = "",
            runningBuildsJson = """{"normalTasks":[],"dockerTasks":[],"parallelTaskCount":0,"dockerParallelTaskCount":9}"""
        )
        val config = service.registerAgent(req)!!
        assertEquals(0, config.parallelTaskCount)
        assertEquals(3, config.dockerParallelTaskCount)
        assertEquals(false, config.enablePipeline)
        assertEquals("", record.version)
    }

    @Test
    fun `节点占用跟随 V2 注册和指标快照更新，缺失快照不清空占用`() {
        val service = registrationService()
        val id = HashUtil.encodeLongId(101L)
        agentV2Dao.getAgent(mockk(), 101L)!!.nodeId = 201L
        val req = AgentV2RegisterReq(projectId = "project", agentId = id)
        service.registerAgent(req)
        verify(exactly = 0) { nodeSpecService.saveBusyIfChanged(any(), any(), any(), any(), any(), any()) }
        val tasks = """{"normalTasks":[],"normalTaskCount":12,"dockerTasks":[],"dockerTaskCount":2}"""
        service.registerAgent(req.copy(runningBuildsJson = tasks))
        verify(exactly = 1) { nodeSpecService.saveBusyIfChanged("project", 201L, 101L, 12, 2, any()) }
        val now = System.currentTimeMillis()
        service.handleGatewayMqMessage(
            """{"kind":"AGENT_METRICS_REPORT","agentId":"$id","projectId":"project",
                "timestampMs":$now,"payload":{"normalTaskCount":0,"dockerTaskCount":1}}"""
        )
        verify(exactly = 1) { nodeSpecService.saveBusyIfChanged("project", 201L, 101L, 0, 1, false) }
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
        val partial = """{"normalTasks":[],"normalTaskCount":256,"dockerTasks":[],"dockerTaskCount":25}"""
        service.registerAgent(req.copy(runningBuildsJson = partial))
        val large = heartbeat.getNewHeartbeat("project", 101L)!!
        assertEquals(256, large.busyTaskSize)
        assertEquals(25, large.dockerBusyTaskSize)
        service.registerAgent(req.copy(runningBuildsJson = """{"normalTasks":null,"dockerTasks":[]}"""))
        val idle = heartbeat.getNewHeartbeat("project", 101L)!!
        assertEquals(0, idle.busyTaskSize)
        assertEquals(0, idle.dockerBusyTaskSize)
    }

    @Test
    fun `同步注册成功后忽略迟到的上线事件`() {
        val service = registrationService()
        val agent = HashUtil.encodeLongId(101L)
        service.registerAgent(AgentV2RegisterReq(projectId = "project", agentId = agent))
        fun online(session: String, payload: String) = service.handleGatewayMqMessage(
            """{"kind":"AGENT_ONLINE","agentId":"$agent","sessionId":"$session","payload":$payload}"""
        )
        online("active", """{"registrationApplied":true}""")
        verify(exactly = 0) { gatewayClient.onlineBatch(any()) }
        verify(exactly = 1) { agentV2Dao.saveActiveAgent(any(), any(), false) }
        online("stale", "{}")
        verify(exactly = 0) { gatewayClient.onlineBatch(any()) }
        verify(exactly = 1) { agentV2Dao.saveActiveAgent(any(), any(), false) }
    }

    @ParameterizedTest
    @ValueSource(strings = ["CREATE", "BUILD"])
    fun `V2 注册按机器类型保留来源，退出上报独立更新退出字段`(type: String) {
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
            agentV2Dao = agentV2Dao,
            nodeDao = nodes,
            actionService = mockk(),
            importService = mockk(),
            agentInstallSessionRuntimeService = mockk(relaxed = true),
            collectorManifestService = mockk(relaxed = true),
            heartbeatStore = mockk(relaxUnitFun = true),
            nodeSpecService = nodeSpecService,
            agentMetricService = mockk(),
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
        every { agentV2Dao.getAgent(any(), 101L) } returns record
        every { agentV2Dao.saveActiveAgent(any(), record, preserveSource = preserve) } returns true
        every { agentV2Dao.saveV2Report(any(), record, exit = true) } just runs

        service.registerAgent(AgentV2RegisterReq(projectId = "project", agentId = agentId, arch = "arm64"))
        // 首次注册时最近修改人可为空，此时向创建人发送节点详情更新。
        verify(exactly = 1) { messages.buildDetailMessage("project", "creator") }
        verify(exactly = 1) { agentV2Dao.saveActiveAgent(any(), record, preserveSource = preserve) }
        service.handleGatewayMqMessage(
            """{"kind":"AGENT_STATE_REPORT","agentId":"$agentId","projectId":"project",
               "payload":{"eventType":"exit_error","body":{"errorEnum":"exit","message":"test"}}}"""
        )
        verify(exactly = 1) { agentV2Dao.saveV2Report(any(), record, exit = true) }
    }

    @Test
    fun `只有确认新会话在线才丢弃旧退出事件`() {
        val service = registrationService()
        val id = HashUtil.encodeLongId(101L)
        val req = AgentV2RegisterReq(projectId = "project", agentId = id)
        service.registerAgent(req)
        val record = agentV2Dao.getAgent(mockk(), 101L)!!
        fun report(state: String, current: String?, reason: String) {
            every { gatewayClient.onlineBatch(listOf(id)) } returns AgentGatewayClient.GatewayOnlineBatchResp(
                states = mapOf(id to AgentGatewayClient.GatewayOnlineItem(state, current))
            )
            service.handleGatewayMqMessage(
                """{"kind":"AGENT_STATE_REPORT","agentId":"$id","projectId":"project","sessionId":"old",
                    "payload":{"eventType":"exit_error","body":{"errorEnum":"exit","message":"$reason"}}}"""
            )
        }
        report("online", "new", "delayed-exit")
        assertFalse(record.agentProps.orEmpty().contains("delayed-exit"))
        report("online", "old", "same-exit")
        assertTrue(record.agentProps.contains("same-exit"))
        report("offline", null, "offline-exit")
        assertTrue(record.agentProps.contains("offline-exit"))
        report("unknown", null, "unknown-exit")
        assertTrue(record.agentProps.contains("unknown-exit"))
        report("online", null, "legacy-exit")
        assertTrue(record.agentProps.contains("legacy-exit"))
    }

    @Test
    fun `启动失败不查库且迟到指标保留退出原因直到新注册`() {
        val service = registrationService()
        val id = HashUtil.encodeLongId(101L)
        fun state(type: String) {
            service.handleGatewayMqMessage(
                """{"kind":"AGENT_STATE_REPORT","agentId":"$id","projectId":"project",
                   "payload":{"eventType":"$type","body":{"errorEnum":"exit","message":"fixture-exit"}}}"""
            )
        }
        state("build_start_failed")
        verify(exactly = 0) { agentV2Dao.getAgent(any(), any<Long>()) }

        val req = AgentV2RegisterReq(projectId = "project", agentId = id)
        service.registerAgent(req)
        val record = agentV2Dao.getAgent(mockk(), 101L)!!
        state("exit_error")
        assertTrue(record.agentProps.contains("fixture-exit"))
        val now = System.currentTimeMillis()
        service.handleGatewayMqMessage(
            """{"kind":"AGENT_METRICS_REPORT","agentId":"$id","projectId":"project",
                "timestampMs":$now,"payload":{"props":{"arch":"arm64","jdkVersion":[]}}}"""
        )
        assertTrue(record.agentProps.contains("arm64"))
        assertTrue(record.agentProps.contains("fixture-exit"))
        service.registerAgent(req)
        assertFalse(record.agentProps.contains("fixture-exit"))
    }

    @Test
    fun `创作机忽略 JSON 键序差异且拒绝过期和旧项目的指标`() {
        val service = registrationService()
        val id = HashUtil.encodeLongId(101L)
        service.registerAgent(AgentV2RegisterReq(projectId = "project", agentId = id))
        val record = agentV2Dao.getAgent(mockk(), 101L)!!
        record.agentType = "CREATE"
        record.agentProps = """{"arch": "arm64", "source": "CLOUD_DESKTOP_NODE", "jdkVersion": []}"""
        fun report(project: String, ms: Long, arch: String) {
            service.handleGatewayMqMessage(
                """{"kind":"AGENT_METRICS_REPORT","agentId":"$id","projectId":"$project",
                    "timestampMs":$ms,"payload":{"props":{"arch":"$arch","jdkVersion":[]}}}"""
            )
        }
        val now = System.currentTimeMillis()
        repeat(3) { report("project", now, "arm64") }
        report("previous", now, "old")
        report("project", now - 360_000L, "expired")
        verify(exactly = 0) { agentV2Dao.saveV2Report(any(), record, exit = false) }
        report("project", now, "amd64")
        verify(exactly = 1) { agentV2Dao.saveV2Report(any(), record, exit = false) }
    }

    @Test
    fun `忽略 IP 未托管与显式清空可以区分`() {
        val service = registrationService()
        val record = agentV2Dao.getAgent(mockk(), 101L)!!
        assertEquals(null, service.buildConfigPayload(record).ignoreLocalIps)
        for (ips in listOf("", "192.0.2.12")) {
            record.agentProps = """{"arch":"arm64","jdkVersion":[],"userProps":{"ignoreLocalIps":"$ips"}}"""
            val json = JsonUtil.getObjectMapper().readTree(JsonUtil.toJson(service.buildConfigPayload(record)))
            assertEquals(ips, json.get("ignoreLocalIps")?.asText())
        }
    }

    @Test
    fun `配置摘要稳定且在并发环境和网关变化后按需推送`() {
        val service = registrationService()
        val id = HashUtil.encodeLongId(101L)
        val cfg = service.registerAgent(AgentV2RegisterReq(projectId = "project", agentId = id))!!
        val record = agentV2Dao.getAgent(mockk(), 101L)!!
        assertTrue(cfg.configHash.isNotBlank())
        assertEquals(cfg.configHash, service.buildConfigPayload(record).configHash)
        every { gatewayClient.isConfigured() } returns true
        every { gatewayClient.pushBatch(any()) } returns emptyList()
        fun metrics(hash: String) {
            service.handleGatewayMqMessage(
                """{"kind":"AGENT_METRICS_REPORT","agentId":"$id","projectId":"project",
                "timestampMs":${System.currentTimeMillis()},"payload":{"appliedConfigHash":"$hash"}}"""
            )
        }
        metrics(cfg.configHash)
        verify(exactly = 0) { gatewayClient.pushBatch(any()) }
        record.parallelTaskCount = 8
        val next = service.buildConfigPayload(record)
        assertTrue(next.configHash != cfg.configHash)
        metrics(cfg.configHash)
        metrics(next.configHash)
        verify(exactly = 1) {
            gatewayClient.pushBatch(match { it.single().params == next && it.single().agentId == id })
        }
        val a = """{"name":"a","value":"1","secure":false}"""
        val b = """{"name":"b","value":"2","secure":false}"""
        record.agentEnvs = "[$a,$b]"
        val withEnv = service.buildConfigPayload(record)
        assertTrue(withEnv.configHash != next.configHash)
        record.agentEnvs = "[$b,$a]"
        assertEquals(withEnv.configHash, service.buildConfigPayload(record).configHash)
        record.gateway = "https://new.example"
        assertTrue(withEnv.configHash != service.buildConfigPayload(record).configHash)
    }

    @Test
    fun `指标更新组件信息且保留用户配置，相同状态不重复写库`() {
        val service = registrationService()
        val id = HashUtil.encodeLongId(101L)
        service.registerAgent(AgentV2RegisterReq(projectId = "project", agentId = id))
        val record = agentV2Dao.getAgent(mockk(), 101L)!!
        record.agentProps = """{"arch":"arm64","jdkVersion":[],"userProps":{"enablePipeline":true}}"""
        val metrics = """{"kind":"AGENT_METRICS_REPORT","agentId":"$id","projectId":"project",
                "timestampMs":${System.currentTimeMillis()},"payload":{
            "workerVersion":"w2","props":{"arch":"arm64","jdkVersion":["17"],
            "dockerInitFileMd5":{"fileMd5":"changed","needUpgrade":true}}}}"""
        repeat(2) { service.handleGatewayMqMessage(metrics) }
        val updated = JsonUtil.to(record.agentProps, AgentProps::class.java)
        assertEquals("w2", record.version)
        assertEquals(listOf("17"), updated.jdkVersion)
        assertEquals("changed", updated.dockerInitFileInfo?.fileMd5)
        assertEquals(true, updated.userProps?.get("enablePipeline"))
        verify(exactly = 1) { agentV2Dao.saveV2Report(any(), record, exit = false) }
    }

    @Test
    fun `受保护或锁定的 V1 不预占 Go 升级名额`() {
        val props = mockk<AgentPropsScope>(relaxed = true)
        val scope = mockk<AgentScope>(relaxed = true)
        val projects = mockk<ProjectScope>(relaxed = true)
        val decision = V2UpgradePolicy(mockk(), agentV2Dao, props, scope, projects)
        val agent = TEnvironmentThirdpartyAgentRecord().apply {
            id = 101L
            projectId = "project"
            masterVersion = "stable"
        }
        every { projects.checkInPriorityUpgradeProjectOrEmpty(any(), any()) } returns true
        every { props.checkInReleaseVersion("stable") } returns true
        assertFalse(decision.reservesGoUpgradeSlot(agent, "target"))
        agent.masterVersion = "old"
        assertTrue(decision.reservesGoUpgradeSlot(agent, "target"))
        every { scope.checkLockUpgrade(any(), AgentUpgradeType.GO_AGENT) } returns true
        assertFalse(decision.reservesGoUpgradeSlot(agent, "target"))
    }

    @Test
    fun `控制调用的缺省 code 不能释放升级标记`() {
        val client = AgentGatewayClient(JsonUtil.getObjectMapper(), mockk())
        for (raw in listOf("{}", """{"code":null}""", """{"code":1503}""", """{"code":1006}""")) {
            val reply = client.decodeInvokeResponse(raw)
            assertFalse(reply.definitelyRejected())
            assertTrue(reply.code != 0)
        }
        assertTrue(client.decodeInvokeResponse("""{"code":1500,"notSent":true}""").definitelyRejected())
        assertTrue(client.decodeInvokeResponse("""{"code":1004}""").definitelyRejected())
    }

    @ParameterizedTest
    @ValueSource(booleans = [true, false])
    fun `单组件强升按区域过滤且明确拒绝或忙碌不留标记`(busy: Boolean) {
        val props = mockk<AgentPropsScope>(relaxed = true)
        val scope = mockk<AgentScope>(relaxed = true)
        val id = HashUtil.encodeLongId(101L)
        val record = TEnvironmentThirdpartyAgentRecord().apply {
            this.id = 101L
            projectId = "project"
            status = AgentStatus.IMPORT_OK.status
            transportMode = AgentTransportMode.WS_V2.name
            version = "old"
            masterVersion = "old"
        }
        every { gatewayClient.isConfigured() } returns true
        every { props.getAgentVersion() } returns ""
        every { props.getWorkerVersion() } returns "new"
        every { props.getMaxParallelUpgradeCount() } returns 0
        every { props.parseAgentProps(any()) } returns null
        every { scope.getAgentMaxUpgradeCount() } returns null
        every { scope.getAllUpgradeAgents(any(), any()) } returns emptySet()
        every { scope.getAllUpgradeAgents(any(), AgentUpgradeType.WORKER) } returns setOf(101L)
        every { scope.checkForceUpgrade(id, AgentUpgradeType.WORKER) } returns true
        every { agentV2Dao.listByIds(any(), listOf(101L)) } returns listOf(record)
        val projects = mockk<ProjectScope>(relaxed = true)
        every { projects.checkInPriorityUpgradeProjectOrEmpty("project", AgentUpgradeType.WORKER) } returns true
        val decision = V2UpgradePolicy(mockk(), agentV2Dao, props, scope, projects)
        val hooks = DefaultAgentV2Hooks(
            mockk(), agentV2Dao, gatewayClient, controlService, mockk(), decision, props, scope, redisOperation
        )
        val marker = AgentUpgradeMarker.key("project", id)
        val sent = java.util.concurrent.atomic.AtomicReference<Map<*, *>>()
        every { redisOperation.setNxEx(marker, "true", any(), any()) } answers {
            kv.putIfAbsent(marker, "true") == null
        }
        every { redisOperation.delete(marker) } answers {
            kv.remove(marker)
            true
        }
        every { gatewayClient.invoke("project", id, "ci.upgrade.start", any(), any(), any()) } answers {
            if (kv[marker] == "true") sent.set(arg(3))
            if (busy) {
                AgentGatewayClient.GatewayInvokeResp(
                    data = JsonUtil.getObjectMapper().readTree("""{"status":"BUSY_BUILDING"}""")
                )
            } else {
                AgentGatewayClient.GatewayInvokeResp(code = 1004)
            }
        }
        try {
            fun canSelect() = hooks.canSelectUpgrade(record, "", "new", false)
            assertTrue(canSelect())
            hooks.pushUpgrades(emptyList()) { false }
            verify(exactly = 0) { gatewayClient.invoke(any(), any(), any(), any(), any(), any()) }
            hooks.pushUpgrades(emptyList()) { true }
            // 清标记早于移出 inFlight，等待整个异步任务结束后再单独验证退避。
            hooks.shutdown()
            val executor = ReflectionTestUtils.getField(hooks, "executor") as ExecutorService
            assertTrue(executor.awaitTermination(5, TimeUnit.SECONDS))
            assertEquals(true, sent.get()["worker"])
            assertEquals(false, sent.get()["agent"])
            assertTrue(sent.get()["expected"] != null)
            assertFalse(kv.containsKey(marker))
            assertFalse(canSelect())
            val cache = ReflectionTestUtils.getField(hooks, "busy") as Cache<*, *>
            val expiration = cache.policy().expireAfterWrite().get()
            assertEquals(45L, expiration.getExpiresAfter(TimeUnit.SECONDS))
            expiration.setExpiresAfter(0, TimeUnit.SECONDS)
            assertTrue(canSelect())
        } finally {
            hooks.shutdown()
        }
    }

    @Test
    fun `Agent 总量限制扣除已升级数量和本轮 V1 候选且不出现负值`() {
        assertEquals(1, remainingAgentSlots(10, 7, 2))
        assertEquals(0, remainingAgentSlots(10, 9, 2))
        assertEquals(0, remainingAgentSlots(0, 1, 0))
        assertEquals(Int.MAX_VALUE, remainingAgentSlots(Long.MAX_VALUE, 0, 0))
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
    fun `reconcile job requires 2 offline strikes and trips 20 percent circuit breaker`() {
        val job = V2OnlineReconcileJob(
            dslContext = mockk(),
            agentV2Dao = agentV2Dao,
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
            agentV2Dao.listByTransportModeAndStatusGtId(any(), AgentTransportMode.WS_V2, any(), 0L, any())
        } returns records
        every {
            agentV2Dao.listByTransportModeAndStatusGtId(any(), AgentTransportMode.WS_V2, any(), 10L, any())
        } returns emptyList()
        every { controlService.markV2AgentOffline(any(), any()) } just runs

        var now = System.currentTimeMillis()
        fun scan() {
            job.runReconcileUnderLock(now)
            now += 300_000L
        }
        val firstHash = HashUtil.encodeLongId(1L)
        val statesOneOffline = records.associate { rec ->
            val h = HashUtil.encodeLongId(rec.id)
            val st = if (rec.id == 1L) AgentGatewayClient.STATE_OFFLINE else AgentGatewayClient.STATE_ONLINE
            h to AgentGatewayClient.GatewayOnlineItem(state = st)
        }
        every { gatewayClient.onlineBatch(any()) } returns
            AgentGatewayClient.GatewayOnlineBatchResp(degraded = false, states = statesOneOffline)

        // 两个副本错峰执行不能缩短确认时间，未知样本打断连续离线。
        job.runReconcileUnderLock(now - 301_000L)
        job.runReconcileUnderLock(now - 300_000L)
        every { gatewayClient.onlineBatch(any()) } returns
            AgentGatewayClient.GatewayOnlineBatchResp(degraded = false, states = emptyMap())
        job.runReconcileUnderLock(now - 1L)
        every { gatewayClient.onlineBatch(any()) } returns
            AgentGatewayClient.GatewayOnlineBatchResp(degraded = false, states = statesOneOffline)
        scan()
        verify(exactly = 0) { controlService.markV2AgentOffline(any(), any()) }

        scan()
        verify(exactly = 1) { controlService.markV2AgentOffline(any(), firstHash) }

        // 已达离线阈值，写库前重查发现重连，不能再执行离线动作。
        scan()
        every { gatewayClient.onlineBatch(listOf(firstHash)) } returns AgentGatewayClient.GatewayOnlineBatchResp(
            degraded = false,
            states = mapOf(firstHash to AgentGatewayClient.GatewayOnlineItem(AgentGatewayClient.STATE_ONLINE))
        )
        scan()
        verify(exactly = 1) { controlService.markV2AgentOffline(any(), any()) }

        // 当 3/10 (30% > 20%) 同时满 2 次 offline 时触发熔断，拒绝批量标记离线
        val massOfflineStates = records.associate { rec ->
            val h = HashUtil.encodeLongId(rec.id)
            val st = if (rec.id in 2L..4L) AgentGatewayClient.STATE_OFFLINE else AgentGatewayClient.STATE_ONLINE
            h to AgentGatewayClient.GatewayOnlineItem(state = st)
        }
        every { gatewayClient.onlineBatch(any()) } returns
            AgentGatewayClient.GatewayOnlineBatchResp(degraded = false, states = massOfflineStates)

        scan()
        scan()
        verify(exactly = 1) { controlService.markV2AgentOffline(any(), any()) }
    }
}
