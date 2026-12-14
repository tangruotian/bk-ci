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

package com.tencent.devops.dispatch.dao.v2

import com.tencent.devops.dispatch.pojo.enums.PipelineTaskStatus
import com.tencent.devops.model.dispatch.tables.TDispatchThirdpartyAgentBuild
import com.tencent.devops.model.dispatch.tables.records.TDispatchThirdpartyAgentBuildRecord
import java.sql.Timestamp
import java.time.LocalDateTime
import org.jooq.SQLDialect
import org.jooq.impl.DSL
import org.jooq.tools.jdbc.MockConnection
import org.jooq.tools.jdbc.MockResult
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertFalse
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.Test
import org.junit.jupiter.params.ParameterizedTest
import org.junit.jupiter.params.provider.NullSource
import org.junit.jupiter.params.provider.ValueSource

class V2BuildDaoTest {
    private val dao = V2BuildDao()

    @Test
    fun queueSnapshot() {
        val table = TDispatchThirdpartyAgentBuild.T_DISPATCH_THIRDPARTY_AGENT_BUILD
        val rows = DSL.using(SQLDialect.MYSQL).newResult(table.PROJECT_ID, table.AGENT_ID, table.DOCKER_INFO.isNotNull)
        val ctx = DSL.using(MockConnection { query ->
            val sql = query.sql().lowercase()
            assertTrue("group by" in sql && "docker_info" in sql && "is not null" in sql)
            assertFalse("updated_time" in sql || "limit" in sql)
            assertEquals(listOf(PipelineTaskStatus.QUEUE.status), query.bindings().toList())
            arrayOf(MockResult(rows.size, rows))
        }, SQLDialect.MYSQL)
        assertEquals(emptyMap<String, Int>(), dao.queueSnapshot(ctx))
        fun add(project: String, agent: String, docker: Boolean) {
            rows.add(ctx.newRecord(table.PROJECT_ID, table.AGENT_ID, table.DOCKER_INFO.isNotNull)
                .values(project, agent, docker))
        }
        add("a", "shared", false)
        add("b", "shared", false)
        add("b", "shared", true)
        add("a", "normal", false)
        add("a", "docker", true)
        assertEquals(mapOf("shared" to 3, "normal" to 1, "docker" to 2), dao.queueSnapshot(ctx))
    }

    @ParameterizedTest
    @ValueSource(ints = [0, 1])
    fun `只有原 Agent 的排队记录被更新才算认领成功`(affected: Int) {
        val ctx = DSL.using(MockConnection { query ->
            assertClaimConditions(query.sql())
            assertEquals(PipelineTaskStatus.RUNNING.status, query.bindings().first())
            assertEquals(listOf(7L, "agent", PipelineTaskStatus.QUEUE.status), query.bindings().takeLast(3))
            arrayOf(MockResult(affected))
        }, SQLDialect.MYSQL)
        assertEquals(affected == 1, dao.claimQueueBuild(ctx, 7L, "agent"))
    }

    @ParameterizedTest
    @NullSource
    @ValueSource(ints = [2])
    fun `投递前复核原机器和执行次数，兼容旧记录的空次数`(attempt: Int?) {
        val build = TDispatchThirdpartyAgentBuildRecord().apply {
            id = 7L
            agentId = "agent"
            executeCount = attempt
        }
        var stillClaimed = true
        val ctx = DSL.using(MockConnection { query ->
            val where = assertClaimConditions(query.sql())
            assertTrue("`execute_count` <=> ?" in where, where)
            val expected = listOf(7L, "agent", attempt, PipelineTaskStatus.RUNNING.status)
            assertEquals(expected, query.bindings().takeLast(4))
            val sql = DSL.using(SQLDialect.MYSQL)
            val exists = DSL.field("found", Boolean::class.java)
            val rows = sql.newResult(exists)
            rows.add(sql.newRecord(exists).values(stillClaimed))
            arrayOf(MockResult(1, rows))
        }, SQLDialect.MYSQL)
        assertTrue(dao.isCurrentClaim(ctx, build))
        stillClaimed = false
        assertFalse(dao.isCurrentClaim(ctx, build))
    }

    @Test
    fun rollbackPreservesQueueTimeAndOnlyTouchesTheClaimedAgent() {
        val queuedAt = LocalDateTime.of(2026, 1, 2, 3, 4)
        val ctx = DSL.using(MockConnection { query ->
            val sql = query.sql().lowercase()
            assertClaimConditions(sql)
            assertFalse("time_interval" in sql)
            assertEquals(PipelineTaskStatus.QUEUE.status, query.bindings().first())
            val restored = query.bindings()[1]
            assertEquals(queuedAt, if (restored is Timestamp) restored.toLocalDateTime() else restored)
            assertEquals(listOf(7L, "a", PipelineTaskStatus.RUNNING.status), query.bindings().takeLast(3))
            arrayOf(MockResult(0))
        }, SQLDialect.MYSQL)
        assertFalse(dao.rollbackQueueBuild(ctx, 7L, "a", queuedAt))
    }

    private fun assertClaimConditions(sql: String): String {
        val where = sql.lowercase().substringAfter(" where ", "")
        for (field in listOf("id", "agent_id", "status")) {
            assertTrue("`$field` = ?" in where, sql)
        }
        return where
    }
}
