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

import com.tencent.devops.common.api.enums.AgentAction
import com.tencent.devops.common.redis.RedisOperation
import com.tencent.devops.environment.dao.thirdpartyagent.TPAOfflinePeriodDao
import com.tencent.devops.environment.dao.thirdpartyagent.ThirdPartyAgentActionDao
import com.tencent.devops.environment.utils.ThirdAgentActionAddLock
import java.time.LocalDateTime
import org.jooq.DSLContext
import org.jooq.impl.DSL
import org.springframework.stereotype.Service

@Service
class AgentV2ActionService(
    private val redisOperation: RedisOperation,
    private val dslContext: DSLContext,
    private val agentActionDao: ThirdPartyAgentActionDao,
    private val tpaOfflinePeriodDao: TPAOfflinePeriodDao
) {
    // 协议切换时两种上报可能相邻出现。保留同一个操作锁和事务，以最近的动作去重。
    fun addAgentAction(
        projectId: String,
        agentId: Long,
        action: AgentAction
    ) {
        val lock = ThirdAgentActionAddLock(redisOperation, projectId, agentId)
        if (agentActionDao.getAgentLastAction(dslContext, projectId, agentId) == action.name) {
            return
        }
        try {
            lock.lock()
            dslContext.transaction { configuration ->
                val context = DSL.using(configuration)
                // 1. 记录 action 到原表
                if (agentActionDao.getAgentLastAction(context, projectId, agentId) == action.name) {
                    return@transaction
                }
                agentActionDao.addAgentAction(
                    dslContext = context,
                    projectId = projectId,
                    agentId = agentId,
                    action = action.name
                )
                // 2. 更新离线时段表
                when (action) {
                    AgentAction.OFFLINE -> {
                        // 插入新的离线记录
                        tpaOfflinePeriodDao.insertOfflinePeriod(
                            dslContext = context,
                            agentId = agentId,
                            projectId = projectId,
                            offlineTime = LocalDateTime.now()
                        )
                    }

                    AgentAction.ONLINE -> {
                        // 更新最近一次未结束的离线记录
                        tpaOfflinePeriodDao.updateOnlineTime(
                            dslContext = context,
                            agentId = agentId,
                            onlineTime = LocalDateTime.now()
                        )
                    }
                }
            }
        } finally {
            lock.unlock()
        }
    }
}
