package com.tencent.devops.environment.service.thirdpartyagent

import com.tencent.devops.common.api.util.HashUtil
import com.tencent.devops.common.auth.api.AuthPermission
import com.tencent.devops.environment.dao.thirdpartyagent.ThirdPartyAgentDao
import com.tencent.devops.environment.permission.EnvironmentPermissionService
import com.tencent.devops.environment.service.thirdpartyagent.v2.AgentV2Hooks
import com.tencent.devops.model.environment.tables.TEnvironmentThirdpartyAgent
import com.tencent.devops.model.environment.tables.records.TEnvironmentThirdpartyAgentRecord
import io.mockk.every
import io.mockk.mockk
import io.mockk.verify
import org.jooq.DSLContext
import org.jooq.SQLDialect
import org.jooq.TransactionalCallable
import org.jooq.impl.DSL
import org.jooq.impl.DefaultConfiguration
import org.junit.jupiter.api.Assertions.assertThrows
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.params.ParameterizedTest
import org.junit.jupiter.params.provider.ValueSource

class AgentParallelCountTest {
    @ParameterizedTest
    @ValueSource(booleans = [true, false])
    fun `批量修改只查询一次节点并在提交成功后通知实际更新的机器`(commit: Boolean) {
        val context = mockk<DSLContext>()
        val agents = mockk<ThirdPartyAgentDao>(relaxUnitFun = true)
        val permissions = mockk<EnvironmentPermissionService>()
        val hooks = mockk<AgentV2Hooks>()
        val service = ThirdPartAgentService(
            mockk(), mockk(), context, mockk(), agents, mockk(), mockk(), permissions, hooks
        )
        val nodes = setOf(10L, 11L)
        val ids = setOf(110L, 111L)
        val records = DSL.using(SQLDialect.MYSQL).newResult(TEnvironmentThirdpartyAgent.T_ENVIRONMENT_THIRDPARTY_AGENT)
        nodes.forEach { node ->
            records.add(TEnvironmentThirdpartyAgentRecord().apply {
                nodeId = node
                id = node + 100
            })
        }
        every { permissions.listNodeByPermission("u", "p", AuthPermission.EDIT) } returns nodes
        every { agents.getAgentsByNodeIds(any(), nodes, "p") } returns records
        var committed = false
        every { context.transactionResult(any<TransactionalCallable<Set<Long>>>()) } answers {
            val result = firstArg<TransactionalCallable<Set<Long>>>().run(DefaultConfiguration().set(SQLDialect.MYSQL))
            check(commit)
            committed = true
            result
        }
        every { hooks.pushConfigUpdateByAgentIds("p", ids) } answers { assertTrue(committed) }
        fun update() = service.batchSetParallelTaskCount("u", "p", nodes.map { HashUtil.encodeLongId(it) }, 3, 2)
        if (commit) update() else assertThrows(IllegalStateException::class.java) { update() }
        verify(exactly = 1) { agents.getAgentsByNodeIds(any(), any(), any()) }
        verify(exactly = 1) { agents.batchUpdateParallelTaskCount(any(), "p", ids, 3, 2) }
        verify(exactly = if (commit) 1 else 0) { hooks.pushConfigUpdateByAgentIds(any(), any()) }
    }
}
