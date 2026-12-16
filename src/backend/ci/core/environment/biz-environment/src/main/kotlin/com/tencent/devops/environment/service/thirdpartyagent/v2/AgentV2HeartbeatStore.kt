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

import com.tencent.devops.common.api.pojo.agent.NewHeartbeatInfo
import com.tencent.devops.common.api.util.JsonUtil
import com.tencent.devops.common.redis.RedisOperation
import java.util.concurrent.TimeUnit
import org.springframework.stereotype.Component

@Component
class AgentV2HeartbeatStore(
    private val redisOperation: RedisOperation
) {
    companion object {
        private val expiredInSecond = TimeUnit.HOURS.toSeconds(1)
        private const val MAX_TASKS = 10
    }

    fun saveNewHeartbeat(
        projectId: String,
        agentId: Long,
        newHeartbeatInfo: NewHeartbeatInfo,
        normalCount: Int,
        dockerCount: Int
    ) {
        // V2 大快照可能只携带部分明细。旧端与 V1 仍使用原始列表长度。
        val normal = newHeartbeatInfo.taskList
        val docker = newHeartbeatInfo.dockerTaskList
        newHeartbeatInfo.busyTaskSize = maxOf(normalCount, normal?.size ?: 0)
        newHeartbeatInfo.dockerBusyTaskSize = maxOf(dockerCount, docker?.size ?: 0)
        if (normal != null && normal.size > MAX_TASKS) newHeartbeatInfo.taskList = normal.take(MAX_TASKS)
        if (docker != null && docker.size > MAX_TASKS) newHeartbeatInfo.dockerTaskList = docker.take(MAX_TASKS)

        newHeartbeatInfo.projectId = projectId
        newHeartbeatInfo.agentId = agentId
        newHeartbeatInfo.heartbeatTime = System.currentTimeMillis()
        redisOperation.set(
            key = getNewHeartbeatKey(projectId = projectId, agentId = agentId),
            value = JsonUtil.toJson(newHeartbeatInfo, false),
            expired = true,
            expiredInSecond = expiredInSecond
        )
    }

    // 旧网关没有注册任务快照。不能用空任务覆盖已有心跳，也不能读出已截断的任务列表重算忙碌数。
    fun initializeIfAbsent(projectId: String, agentId: Long, heartbeat: NewHeartbeatInfo) {
        redisOperation.setNxEx(
            key = getNewHeartbeatKey(projectId, agentId),
            value = JsonUtil.toJson(heartbeat, false),
            expiredInSecond = expiredInSecond
        )
    }

    // 管理端按原键读取两种协议的最近一次心跳。
    private fun getNewHeartbeatKey(projectId: String, agentId: Long): String {
        return "environment.thirdparty.new.agent.heartbeat_${projectId}_$agentId"
    }
}
