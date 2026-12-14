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

package com.tencent.devops.environment.dao.thirdpartyagent.v2

import com.tencent.devops.common.api.enums.AgentStatus
import com.tencent.devops.common.api.util.PageUtil
import com.tencent.devops.environment.pojo.enums.AgentTransportMode
import com.tencent.devops.model.environment.tables.TEnvironmentThirdpartyAgent
import com.tencent.devops.model.environment.tables.records.TEnvironmentThirdpartyAgentRecord
import org.jooq.DSLContext
import org.jooq.impl.DSL
import org.springframework.stereotype.Repository

@Repository
class AgentV2Dao {
    fun getAgent(
        dslContext: DSLContext,
        id: Long
    ): TEnvironmentThirdpartyAgentRecord? {
        with(TEnvironmentThirdpartyAgent.T_ENVIRONMENT_THIRDPARTY_AGENT) {
            return dslContext.selectFrom(this)
                .where(ID.eq(id))
                .fetchOne()
        }
    }

    // 注册可以将 HTTP_V1 切换为 WS_V2，但已删除的记录和刚完成导入的状态不能被旧注册覆盖。
    fun saveActiveAgent(
        dslContext: DSLContext,
        record: TEnvironmentThirdpartyAgentRecord,
        preserveSource: Boolean
    ): Boolean = with(TEnvironmentThirdpartyAgent.T_ENVIRONMENT_THIRDPARTY_AGENT) {
        var condition = ID.eq(record.id).and(PROJECT_ID.eq(record.projectId)).and(STATUS.ne(AgentStatus.DELETE.status))
        if (record.status == AgentStatus.UN_IMPORT_OK.status) {
            condition = condition.and(STATUS.`in`(AgentStatus.UN_IMPORT.status, AgentStatus.UN_IMPORT_OK.status))
        }
        val update = dslContext.update(this).set(record)
        if (preserveSource && record.changed(AGENT_PROPS)) {
            val props = DSL.field(
                "IF(JSON_VALID({1}), JSON_SET({0}, '$.source', JSON_EXTRACT({1}, '$.source')), {0})",
                String::class.java, DSL.`val`(record.agentProps), AGENT_PROPS
            )
            update.set(AGENT_PROPS, props)
        }
        update.where(condition).execute() > 0
    }

    // 指标和退出消息可被不同消费者同时处理。以写入时的数据库值为准，只更新本次上报负责的字段。
    fun saveV2Report(
        dslContext: DSLContext,
        record: TEnvironmentThirdpartyAgentRecord,
        exit: Boolean
    ) {
        with(TEnvironmentThirdpartyAgent.T_ENVIRONMENT_THIRDPARTY_AGENT) {
            val update = dslContext.update(this).set(record)
            if (record.changed(AGENT_PROPS)) {
                val fields = if (exit) {
                    listOf("exitError")
                } else {
                    listOf("arch", "jdkVersion", "dockerInitFileInfo", "osVersion")
                }
                val patch = fields.joinToString { "'$.$it', JSON_EXTRACT({0}, '$.$it')" }
                val props = DSL.field(
                    "IF(IF(JSON_VALID({1}), JSON_TYPE({1}) = 'OBJECT', FALSE), JSON_SET({1}, $patch), {0})",
                    String::class.java, DSL.`val`(record.agentProps), AGENT_PROPS
                )
                update.set(AGENT_PROPS, props)
            }
            update.where(ID.eq(record.id)).and(PROJECT_ID.eq(record.projectId))
                .and(TRANSPORT_MODE.eq(AgentTransportMode.WS_V2.name))
                .and(STATUS.ne(AgentStatus.DELETE.status)).execute()
        }
    }

    fun updateV2Status(
        dslContext: DSLContext,
        record: TEnvironmentThirdpartyAgentRecord,
        expected: AgentStatus,
        target: AgentStatus
    ): Int = with(TEnvironmentThirdpartyAgent.T_ENVIRONMENT_THIRDPARTY_AGENT) {
        dslContext.update(this)
            .set(STATUS, target.status)
            .where(ID.eq(record.id))
            .and(PROJECT_ID.eq(record.projectId))
            .and(TRANSPORT_MODE.eq(AgentTransportMode.WS_V2.name))
            .and(STATUS.eq(expected.status))
            .and(if (record.nodeId == null) NODE_ID.isNull else NODE_ID.eq(record.nodeId))
            .execute()
    }

    fun listByTransportModeAndStatusGtId(
        dslContext: DSLContext,
        mode: AgentTransportMode,
        status: Set<AgentStatus>,
        startId: Long,
        limit: Int = PageUtil.MAX_PAGE_SIZE
    ): List<TEnvironmentThirdpartyAgentRecord> {
        with(TEnvironmentThirdpartyAgent.T_ENVIRONMENT_THIRDPARTY_AGENT) {
            val dsl = dslContext.selectFrom(this)
                .where(ID.gt(startId))
                .and(TRANSPORT_MODE.eq(mode.name))
            if (status.isNotEmpty()) {
                dsl.and(STATUS.`in`(status.map { it.status }))
            }
            return dsl.orderBy(ID.asc()).limit(limit).fetch()
        }
    }

    // 管理端批量变更网关的目标可能分属不同项目，按全局唯一的 Agent ID 回读最新配置。
    fun listByIds(dslContext: DSLContext, ids: List<Long>): List<TEnvironmentThirdpartyAgentRecord> {
        with(TEnvironmentThirdpartyAgent.T_ENVIRONMENT_THIRDPARTY_AGENT) {
            return dslContext.selectFrom(this).where(ID.`in`(ids)).fetch()
        }
    }

    fun getAgentByAgentIds(
        dslContext: DSLContext,
        ids: Set<Long>,
        projectId: String
    ): List<TEnvironmentThirdpartyAgentRecord> {
        if (ids.isEmpty()) {
            throw IllegalArgumentException("ids cannot be empty")
        }
        with(TEnvironmentThirdpartyAgent.T_ENVIRONMENT_THIRDPARTY_AGENT) {
            return dslContext.selectFrom(this)
                .where(ID.`in`(ids))
                .and(PROJECT_ID.eq(projectId))
                .fetch()
        }
    }

    fun getAgentByNodeId(
        dslContext: DSLContext,
        nodeId: Long,
        projectId: String
    ): TEnvironmentThirdpartyAgentRecord? {
        with(TEnvironmentThirdpartyAgent.T_ENVIRONMENT_THIRDPARTY_AGENT) {
            return dslContext.selectFrom(this)
                .where(NODE_ID.eq(nodeId))
                .and(PROJECT_ID.eq(projectId))
                .fetchOne()
        }
    }

    fun countByMasterVersion(dslContext: DSLContext, version: String): Long {
        with(TEnvironmentThirdpartyAgent.T_ENVIRONMENT_THIRDPARTY_AGENT) {
            return dslContext.selectCount().from(this).where(MASTER_VERSION.eq(version)).fetchOne(0, Long::class.java)!!
        }
    }
}
