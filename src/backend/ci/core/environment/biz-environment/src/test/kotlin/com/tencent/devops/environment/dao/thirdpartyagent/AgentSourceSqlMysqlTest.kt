package com.tencent.devops.environment.dao.thirdpartyagent

import com.tencent.devops.common.api.enums.AgentStatus
import com.tencent.devops.common.api.util.HashUtil
import com.tencent.devops.common.api.util.JsonUtil
import com.tencent.devops.common.api.util.SecurityUtil
import com.tencent.devops.common.auth.api.AuthPermission
import com.tencent.devops.environment.dao.thirdpartyagent.v2.AgentV2Dao
import com.tencent.devops.environment.dao.EnvNodeDao
import com.tencent.devops.environment.dao.NodeDao
import com.tencent.devops.environment.dao.NodeTagDao
import com.tencent.devops.environment.model.AgentProps
import com.tencent.devops.environment.permission.EnvironmentPermissionService
import com.tencent.devops.environment.pojo.enums.AgentTransportMode
import com.tencent.devops.environment.pojo.thirdpartyagent.create.AgentPropsSource
import com.tencent.devops.environment.pojo.v2.AgentV2RegisterReq
import com.tencent.devops.environment.pojo.v2.AgentV2VerifyReq
import com.tencent.devops.environment.resources.ServiceNodeResourceImpl
import com.tencent.devops.environment.resources.UserNodeResourceImpl
import com.tencent.devops.environment.service.NodeService
import com.tencent.devops.environment.service.thirdpartyagent.v2.AgentGatewayClient
import com.tencent.devops.environment.service.thirdpartyagent.v2.AgentV2ControlService
import com.tencent.devops.environment.service.thirdpartyagent.v2.DefaultAgentV2Hooks
import com.tencent.devops.model.environment.tables.TEnvironmentThirdpartyAgent
import com.tencent.devops.model.environment.tables.records.TEnvironmentThirdpartyAgentRecord
import io.mockk.every
import io.mockk.mockk
import io.mockk.verify
import org.jooq.DSLContext
import org.jooq.SQLDialect
import org.jooq.conf.Settings
import org.jooq.impl.DSL
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertNotNull
import org.junit.jupiter.api.Assertions.assertNull
import org.junit.jupiter.api.Assertions.assertThrows
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.condition.EnabledIfEnvironmentVariable
import org.junit.jupiter.params.ParameterizedTest
import org.junit.jupiter.params.provider.ValueSource
import java.sql.Connection
import java.sql.DriverManager

/** 本地 MySQL 5.7 校验 Agent 来源、状态变更和节点删除，只写连接私有临时表。 */
@EnabledIfEnvironmentVariable(named = "BK_CI_NODE_ENV_TEST_DB_URL", matches = ".+")
class AgentSourceSqlMysqlTest {
    private lateinit var connection: Connection
    private lateinit var context: DSLContext
    private val dao = ThirdPartyAgentDao()
    private val v2Dao = AgentV2Dao()
    private val table = TEnvironmentThirdpartyAgent.T_ENVIRONMENT_THIRDPARTY_AGENT

    // 覆盖合法来源、大小写不符、未知值、非字符串、缺失、JSON null、空串、非法 JSON 和非对象 JSON
    private val propsCases = AgentPropsSource.values().map { """{"source":"${it.name}"}""" } + listOf(
        """{"source":"remotedev"}""", """{"source":"UNKNOWN"}""", """{"source":1}""", """{"source":null}""",
        """{"source":{"a":1}}""", """{"arch":"x86"}""", "[1]", "", "not-json", null
    )
    // OS 列不允许为空，用空串覆盖无法识别系统的情况
    private val osCases = listOf("LINUX", "WINDOWS", "MACOS", "linux", "")

    @BeforeEach
    fun setUp() {
        val url = System.getenv("BK_CI_NODE_ENV_TEST_DB_URL")
        require(url.startsWith("jdbc:mysql://127.0.0.1:3307/"))
        connection = DriverManager.getConnection(url, "root", "root")
        context = DSL.using(connection, SQLDialect.MYSQL, Settings().withRenderSchema(false))
        require(context.fetchValue("SELECT VERSION()").toString().startsWith("5.7."))
        // 只调整测试连接，允许用例未涉及的必填字段使用隐式默认值
        context.execute("SET SESSION sql_mode = ''")
        val ddl = context.fetchOne("SHOW CREATE TABLE `T_ENVIRONMENT_THIRDPARTY_AGENT`")!!.get(1, String::class.java)
        context.execute(ddl.replaceFirst("CREATE TABLE", "CREATE TEMPORARY TABLE"))
        var id = 1L
        propsCases.forEach { props ->
            osCases.forEach { os ->
                context.execute(
                    "INSERT INTO T_ENVIRONMENT_THIRDPARTY_AGENT " +
                        "(ID, PROJECT_ID, NODE_ID, AGENT_TYPE, AGENT_PROPS, OS, STATUS, CREATED_TIME) " +
                        "VALUES (?, 'project', ?, 'CREATE', ?, ?, ?, NOW())",
                    id, id + 1000, props, os, AgentStatus.IMPORT_OK.status
                )
                id++
            }
        }
    }

    @ParameterizedTest
    @ValueSource(booleans = [false, true])
    fun `registration cannot revive a deleted agent or overwrite a concurrent source change`(v2: Boolean) {
        val mode = if (v2) AgentTransportMode.WS_V2 else AgentTransportMode.HTTP_V1
        val record = if (v2) v2Dao.getAgent(context, 1L)!! else dao.getAgent(context, 1L)!!
        fun save(value: TEnvironmentThirdpartyAgentRecord, preserve: Boolean) =
            if (v2) v2Dao.saveActiveAgent(context, value, preserve) else dao.saveActiveAgent(context, value, preserve)
        record.agentProps = """{"arch":"arm64"}"""
        record.transportMode = mode.name
        context.update(table).set(table.AGENT_PROPS, """{"source":"CLOUD_DESKTOP_NODE"}""")
            .where(table.ID.eq(1L)).execute()
        assertEquals(true, save(record, true))
        val saved = dao.getAgent(context, 1L)!!
        assertEquals(true, saved.agentProps.contains("CLOUD_DESKTOP_NODE"))
        assertEquals(mode.name, saved.transportMode)
        val v1 = dao.listByStatusGtId(
            context, setOf(AgentStatus.IMPORT_OK), 0L, agentType = null, excludeV2 = true
        )
        assertEquals(!v2, v1.any { it.id == 1L })
        val ws = v2Dao.listByTransportModeAndStatusGtId(
            context, AgentTransportMode.WS_V2, setOf(AgentStatus.IMPORT_OK), 0L
        )
        assertEquals(v2, ws.any { it.id == 1L })
        assertEquals(false, ws.any { it.id == 2L })
        assertEquals(true, v1.any { it.id == 2L })
        context.update(table).set(table.STATUS, AgentStatus.DELETE.status).where(table.ID.eq(1L)).execute()
        saved.status = AgentStatus.IMPORT_OK.status
        saved.agentProps = """{"arch":"x86"}"""
        assertEquals(false, save(saved, true))
        assertEquals(false, save(saved, false))
        assertEquals(AgentStatus.DELETE.status, dao.getAgent(context, 1L)!!.status)
    }

    @Test
    fun `同一版本读取的指标和退出原因按任意顺序保存均保留最新字段`() {
        for ((id, type) in listOf(1L to "CREATE", 2L to "BUILD")) {
            for (exitFirst in listOf(true, false)) {
                context.update(table).set(table.AGENT_TYPE, type)
                    .set(table.TRANSPORT_MODE, AgentTransportMode.WS_V2.name)
                    .set(table.AGENT_PROPS, """{"arch":"old","jdkVersion":[]}""")
                    .where(table.ID.eq(id)).execute()
                val metrics = dao.getAgent(context, id)!!
                val exit = dao.getAgent(context, id)!!
                metrics.agentProps = """{"arch":"arm64","jdkVersion":["17"]}"""
                exit.agentProps = """{"arch":"old","jdkVersion":[],"exitError":{"message":"stopped"}}"""
                context.update(table)
                    .set(table.AGENT_PROPS, """{"source":"CLOUD_DESKTOP_NODE","userProps":{"enabled":true}}""")
                    .where(table.ID.eq(id)).execute()
                if (exitFirst) v2Dao.saveV2Report(context, exit, exit = true)
                v2Dao.saveV2Report(context, metrics, exit = false)
                if (!exitFirst) v2Dao.saveV2Report(context, exit, exit = true)
                val props = JsonUtil.getObjectMapper().readTree(dao.getAgent(context, id)!!.agentProps)
                assertEquals("stopped", props.path("exitError").path("message").asText())
                assertEquals("17", props.path("jdkVersion").path(0).asText())
                assertEquals("arm64", props.path("arch").asText())
                assertEquals("CLOUD_DESKTOP_NODE", props.path("source").asText())
                assertEquals(true, props.path("userProps").path("enabled").asBoolean())
            }
        }
    }

    @ParameterizedTest
    @ValueSource(strings = ["user", "service", "agentId", "unbound", "rollback"])
    fun `通用删除只在提交后吊销关联机器，删除后不能验证或重连`(entry: String) {
        for (name in listOf("T_NODE", "T_ENV_NODE", "T_NODE_TAGS")) {
            val ddl = context.fetchOne("SHOW CREATE TABLE `$name`")!!.get(1, String::class.java)
            context.execute(ddl.replaceFirst("CREATE TABLE", "CREATE TEMPORARY TABLE"))
        }
        val nodeId = if (entry == "unbound") 900L else requireNotNull(dao.getAgent(context, 1L)!!.nodeId)
        context.execute("INSERT INTO T_NODE (NODE_ID, PROJECT_ID) VALUES (?, 'project')", nodeId)
        context.update(table).set(table.TRANSPORT_MODE, AgentTransportMode.WS_V2.name)
            .set(table.SECRET_KEY, SecurityUtil.encrypt("fixture")).where(table.ID.eq(1L)).execute()
        val agent = HashUtil.encodeLongId(1L)
        val nodeIds = listOf(HashUtil.encodeLongId(nodeId))
        val control = controlService()
        val auth = AgentV2VerifyReq("project", agent, "fixture")
        assertNotNull(control.verifyAgent(auth))
        val permissions = mockk<EnvironmentPermissionService>(relaxUnitFun = true)
        every { permissions.listNodeByPermission("user", "project", AuthPermission.DELETE) } returns setOf(nodeId)
        val gateway = mockk<AgentGatewayClient>(relaxUnitFun = true)
        every { gateway.isConfigured() } returns true
        every { gateway.invoke("project", agent, "sys.uninstall", any(), any()) } answers {
            assertEquals(true, connection.autoCommit)
            assertEquals(AgentStatus.DELETE.status, dao.getAgent(context, 1L)!!.status)
            AgentGatewayClient.GatewayInvokeResp()
        }
        val hooks = DefaultAgentV2Hooks(context, v2Dao, gateway, control, mockk(), mockk(), mockk(), mockk(), mockk())
        val nodes = NodeDao()
        val service = NodeService(
            client = mockk(),
            dslContext = context,
            nodeDao = nodes,
            dockerConfigDao = mockk(relaxed = true),
            envDao = mockk(),
            envNodeDao = EnvNodeDao(),
            thirdPartyAgentDao = dao,
            thirdPartyAgentActionDao = mockk(),
            slaveGatewayService = mockk(),
            environmentPermissionService = permissions,
            slaveGatewayDao = mockk(),
            nodeTagDao = NodeTagDao(),
            nodeTagService = mockk(),
            authProjectApi = mockk(),
            pipelineAuthServiceCode = mockk(),
            nodeAgentRuntimeService = mockk(relaxUnitFun = true),
            agentV2Hooks = hooks
        )
        val api = ServiceNodeResourceImpl(service, mockk(), mockk())
        try {
            when (entry) {
                "agentId" -> api.deleteThirdPartyNode("user", "project", agent)
                "service" -> api.deleteNodes("user", "project", nodeIds)
                "rollback" -> {
                    every { permissions.deleteNode("project", nodeId) } throws IllegalStateException("rollback")
                    assertThrows(IllegalStateException::class.java) { api.deleteNodes("user", "project", nodeIds) }
                }
                else -> UserNodeResourceImpl(service, mockk()).deleteNodes("user", "project", nodeIds)
            }
        } finally {
            hooks.shutdown()
        }
        val deleted = entry != "unbound" && entry != "rollback"
        assertEquals(entry == "rollback", nodes.get(context, "project", nodeId) != null)
        assertEquals(AgentStatus.IMPORT_OK.status, dao.getAgent(context, 2L)!!.status)
        verify(exactly = if (deleted) 1 else 0) { gateway.invoke("project", agent, "sys.uninstall", any(), any()) }
        verify(exactly = if (deleted) 1 else 0) { gateway.revokeAgent(agent, "agent_deleted") }
        if (deleted) {
            assertNull(control.verifyAgent(auth))
            assertNull(control.registerAgent(AgentV2RegisterReq(projectId = "project", agentId = agent)))
        } else {
            assertNotNull(control.verifyAgent(auth))
        }
    }

    private fun controlService() = AgentV2ControlService(
        dslContext = context,
        agentV2Dao = v2Dao,
        nodeDao = mockk { every { get(any(), any(), any()) } returns null },
        actionService = mockk(),
        importService = mockk(),
        agentInstallSessionRuntimeService = mockk(),
        collectorManifestService = mockk(),
        heartbeatStore = mockk(relaxUnitFun = true),
        nodeSpecService = mockk(relaxUnitFun = true),
        agentMetricService = mockk(),
        gatewayClient = mockk(),
        webSocketDispatcher = mockk(),
        nodeWebsocketService = mockk(),
        commonConfig = mockk(),
        objectMapper = JsonUtil.getObjectMapper()
    )

    @Test
    fun `相同指标经过 MySQL 属性重排后不再写库`() {
        val service = controlService()
        // 只统计本连接的 UPDATE 语句，避免 affected rows 对同值写入返回零而误判。
        fun updates() = context.fetchOne("SHOW SESSION STATUS LIKE 'Com_update'")!!.get(1).toString().toInt()
        for ((id, type) in listOf(1L to "CREATE", 2L to "BUILD")) {
            context.update(table).set(table.AGENT_TYPE, type).set(table.TRANSPORT_MODE, AgentTransportMode.WS_V2.name)
                .set(table.AGENT_PROPS, """{"arch":"arm64","jdkVersion":[],"source":"CLOUD_DESKTOP_NODE"}""")
                .where(table.ID.eq(id)).execute()
            val agent = HashUtil.encodeLongId(id)
            val timestamp = System.currentTimeMillis()
            val event = """{"kind":"AGENT_METRICS_REPORT","agentId":"$agent","projectId":"project",
                "timestampMs":$timestamp,"payload":{"props":{"arch":"arm64","jdkVersion":["17"]}}}"""
            val before = updates()
            service.handleGatewayMqMessage(event)
            assertEquals(before + 1, updates(), type)
            repeat(3) { service.handleGatewayMqMessage(event) }
            assertEquals(before + 1, updates(), type)
        }
    }

    @AfterEach
    fun tearDown() {
        if (::connection.isInitialized) connection.close()
    }

    @Test
    fun `sql source matches kotlin parsing for every row`() {
        val rows = context.select(table.NODE_ID, table.AGENT_PROPS, table.OS, AgentSourceSql.source).from(table).fetch()
        assertEquals(propsCases.size * osCases.size, rows.size)
        rows.forEach {
            val expected = AgentProps.getSourceFromRecord(it.value2()).name
            assertEquals(expected, it.value4(), "props=${it.value2()} os=${it.value3()}")
        }
    }

    @Test
    fun `filtering and grouping in sql agree with kotlin classification`() {
        val all = dao.fetchCreateAgent(context, "project", null)
        val bySource = all.groupBy { AgentProps.getSourceFromRecord(it.agentProps) }
        AgentPropsSource.values().forEach { source ->
            val expectedSources = source.toEnvType()?.toAgentSources() ?: setOf(source)
            val expected = all.filter {
                AgentProps.getSourceFromRecord(it.agentProps) in expectedSources
            }.map { it.nodeId }.toSet()
            assertEquals(expected, dao.fetchCreateNodeIdsBySource(context, "project", source), source.name)
            assertEquals(
                bySource[source].orEmpty().map { it.id }.toSet(),
                dao.fetchCreateAgent(context, "project", null, setOf(source)).map { it.id }.toSet(),
                source.name
            )
        }
        val counts = dao.countCreateNodeBySource(context, "project", all.map { it.nodeId })
        assertEquals(bySource.mapValues { it.value.size }, counts)
        assertEquals(emptyMap<AgentPropsSource, Int>(), dao.countCreateNodeBySource(context, "project", emptyList()))
        assertEquals(emptyList<Long>(), dao.fetchCreateAgent(context, "project", null, emptySet()).map { it.id })
    }
}
