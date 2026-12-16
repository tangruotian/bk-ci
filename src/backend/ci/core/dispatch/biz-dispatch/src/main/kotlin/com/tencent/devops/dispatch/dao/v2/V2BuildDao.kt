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
import com.tencent.devops.dispatch.pojo.thirdpartyagent.BuildJobType
import com.tencent.devops.model.dispatch.tables.TDispatchThirdpartyAgentBuild
import com.tencent.devops.model.dispatch.tables.records.TDispatchThirdpartyAgentBuildRecord
import java.time.LocalDateTime
import org.jooq.DSLContext
import org.jooq.impl.DSL.field
import org.springframework.stereotype.Repository

@Repository
class V2BuildDao {
    // 与 V1 一样按全局 Agent ID 领取。共享机器的不同项目只广播一次，任务内容仍按实际项目读取。
    fun queueSnapshot(dslContext: DSLContext): Map<String, Int> {
        val targets = mutableMapOf<String, Int>()
        with(TDispatchThirdpartyAgentBuild.T_DISPATCH_THIRDPARTY_AGENT_BUILD) {
            val docker = DOCKER_INFO.isNotNull
            dslContext.select(PROJECT_ID, AGENT_ID, docker)
                .from(this)
                .where(STATUS.eq(PipelineTaskStatus.QUEUE.status))
                .groupBy(PROJECT_ID, AGENT_ID, docker)
                .forEach { row ->
                    val flag = if (row.value3()) 2 else 1
                    targets[row.value2()] = (targets[row.value2()] ?: 0) or flag
                }
        }
        return targets
    }

    fun fetchOneQueueBuild(
        dslContext: DSLContext,
        agentId: String,
        buildType: BuildJobType
    ): TDispatchThirdpartyAgentBuildRecord? {
        with(TDispatchThirdpartyAgentBuild.T_DISPATCH_THIRDPARTY_AGENT_BUILD) {
            val select = dslContext.selectFrom(this.forceIndex("IDX_AGENTID_STATUS_UPDATE"))
                .where(AGENT_ID.eq(agentId))
                .and(STATUS.eq(PipelineTaskStatus.QUEUE.status))
            if (buildType == BuildJobType.DOCKER) {
                select.and(DOCKER_INFO.isNotNull)
            } else if (buildType == BuildJobType.BINARY) {
                select.and(DOCKER_INFO.isNull)
            }
            return select
                .orderBy(UPDATED_TIME.asc())
                .limit(1)
                .fetchAny()
        }
    }

    fun claimQueueBuild(dslContext: DSLContext, id: Long, agentId: String): Boolean {
        with(TDispatchThirdpartyAgentBuild.T_DISPATCH_THIRDPARTY_AGENT_BUILD) {
            val now = LocalDateTime.now()
            return dslContext.update(this)
                .set(STATUS, PipelineTaskStatus.RUNNING.status)
                .set(UPDATED_TIME, now)
                .set(TIME_INTERVAL, field("TIMESTAMPDIFF(SECOND, {0}, {1})", Long::class.java, CREATED_TIME, now))
                .where(ID.eq(id))
                .and(AGENT_ID.eq(agentId))
                .and(STATUS.eq(PipelineTaskStatus.QUEUE.status))
                .execute() == 1
        }
    }

    // 凭据组装和查机期间可能发生取消、改派或重试。只读取当前认领是否仍然有效。
    fun isCurrentClaim(dslContext: DSLContext, build: TDispatchThirdpartyAgentBuildRecord): Boolean {
        with(TDispatchThirdpartyAgentBuild.T_DISPATCH_THIRDPARTY_AGENT_BUILD) {
            return dslContext.fetchExists(
                dslContext.selectOne().from(this)
                    .where(ID.eq(build.id))
                    .and(AGENT_ID.eq(build.agentId))
                    .and(EXECUTE_COUNT.isNotDistinctFrom(build.executeCount))
                    .and(STATUS.eq(PipelineTaskStatus.RUNNING.status))
            )
        }
    }

    // 未确认接单时保留原排队时间，不覆盖已取消或改派的任务。
    fun rollbackQueueBuild(
        dslContext: DSLContext,
        id: Long,
        agentId: String,
        restoreUpdatedTime: LocalDateTime?
    ): Boolean {
        with(TDispatchThirdpartyAgentBuild.T_DISPATCH_THIRDPARTY_AGENT_BUILD) {
            return dslContext.update(this)
                .set(STATUS, PipelineTaskStatus.QUEUE.status)
                .set(UPDATED_TIME, restoreUpdatedTime ?: LocalDateTime.now())
                .where(ID.eq(id))
                .and(AGENT_ID.eq(agentId))
                .and(STATUS.eq(PipelineTaskStatus.RUNNING.status))
                .execute() == 1
        }
    }
}
