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
import com.tencent.devops.model.dispatch.tables.TDispatchThirdpartyAgentDockerDebug
import com.tencent.devops.model.dispatch.tables.records.TDispatchThirdpartyAgentDockerDebugRecord
import java.time.LocalDateTime
import org.jooq.DSLContext
import org.springframework.stereotype.Repository

@Repository
class V2DockerDebugDao {
    fun getDebugById(
        dslContext: DSLContext,
        id: Long
    ): TDispatchThirdpartyAgentDockerDebugRecord? {
        with(TDispatchThirdpartyAgentDockerDebug.T_DISPATCH_THIRDPARTY_AGENT_DOCKER_DEBUG) {
            return dslContext.selectFrom(this)
                .where(ID.eq(id))
                .fetchAny()
        }
    }

    fun updateStatusById(
        dslContext: DSLContext,
        id: Long,
        status: PipelineTaskStatus,
        errMsg: String?,
        queuedOnly: Boolean = false
    ): Boolean {
        with(TDispatchThirdpartyAgentDockerDebug.T_DISPATCH_THIRDPARTY_AGENT_DOCKER_DEBUG) {
            val sql = dslContext.update(this)
            if (!errMsg.isNullOrBlank()) {
                sql.set(ERR_MSG, errMsg)
            }
            val allowed = if (queuedOnly || status == PipelineTaskStatus.RUNNING) {
                STATUS.eq(PipelineTaskStatus.QUEUE.status)
            } else {
                STATUS.`in`(PipelineTaskStatus.QUEUE.status, PipelineTaskStatus.RUNNING.status)
            }
            return sql.set(STATUS, status.status)
                .set(UPDATED_TIME, LocalDateTime.now())
                .where(ID.eq(id))
                .and(allowed)
                .execute() == 1
        }
    }

    fun updateStatus(
        dslContext: DSLContext,
        id: Long,
        status: PipelineTaskStatus,
        debugUrl: String,
        errMsg: String?
    ): Boolean {
        with(TDispatchThirdpartyAgentDockerDebug.T_DISPATCH_THIRDPARTY_AGENT_DOCKER_DEBUG) {
            return dslContext.update(this)
                .set(STATUS, status.status)
                .set(UPDATED_TIME, LocalDateTime.now())
                .set(DEBUG_URL, debugUrl)
                .set(ERR_MSG, errMsg)
                .where(ID.eq(id))
                .and(STATUS.eq(PipelineTaskStatus.RUNNING.status))
                .execute() == 1
        }
    }
}
