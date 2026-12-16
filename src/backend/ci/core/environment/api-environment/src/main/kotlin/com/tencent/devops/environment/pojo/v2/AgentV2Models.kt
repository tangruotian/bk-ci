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

package com.tencent.devops.environment.pojo.v2

import com.fasterxml.jackson.annotation.JsonInclude
import io.swagger.v3.oas.annotations.media.Schema

@Schema(title = "Agent V2 首次握手密钥校验请求")
data class AgentV2VerifyReq(
    @get:Schema(title = "项目ID")
    val projectId: String = "",
    @get:Schema(title = "Agent Hash ID")
    val agentId: String = "",
    @get:Schema(title = "Agent 密钥明文")
    val secretKey: String = ""
)

@Schema(title = "Agent V2 首次握手密钥校验响应")
data class AgentV2VerifyResp(
    @get:Schema(title = "项目ID")
    val projectId: String,
    @get:Schema(title = "Agent Hash ID")
    val agentId: String,
    @get:Schema(title = "当前状态")
    val status: String
)

@Schema(title = "Agent V2 首次连接注册同步请求")
data class AgentV2RegisterReq(
    @get:Schema(title = "项目ID")
    val projectId: String = "",
    @get:Schema(title = "Agent Hash ID")
    val agentId: String = "",
    @get:Schema(title = "Go Agent 主版本")
    val agentVersion: String = "",
    @get:Schema(title = "Worker 版本")
    val workerVersion: String? = null,
    @get:Schema(title = "操作系统")
    val os: String = "",
    @get:Schema(title = "CPU 架构")
    val arch: String = "",
    @get:Schema(title = "主机名")
    val hostname: String = "",
    @get:Schema(title = "构建机 IP")
    val agentIp: String = "",
    @get:Schema(title = "安装目录")
    val installPath: String = "",
    @get:Schema(title = "启动用户")
    val startedUser: String = "",
    @get:Schema(title = "实际传输通道")
    val transport: String = "",
    @get:Schema(title = "端侧属性 JSON")
    val propsJson: String? = null,
    @get:Schema(title = "注册时普通及 Docker 运行任务快照 JSON，旧网关可能不传")
    val runningBuildsJson: String? = null
)

@Schema(title = "下发给 V2 Agent 的全量或增量配置载体")
data class AgentV2ConfigPayload(
    val parallelTaskCount: Int? = null,
    val dockerParallelTaskCount: Int? = null,
    val envs: Map<String, String>? = null,
    val gateway: String? = null,
    val fileGateway: String? = null,
    val collectorManifestUrl: String? = null,
    val language: String? = null,
    // 空串用于明确清除，缺省时由 Agent 保留本机配置。
    @get:JsonInclude(JsonInclude.Include.NON_NULL)
    val ignoreLocalIps: String? = null,
    val keepLogsHours: Int? = null,
    val enablePipeline: Boolean? = null,
    val createMod: Boolean? = null,
    // 由后台对完整配置计算，Agent 应用后原样返回。
    val configHash: String = ""
)

// 两个服务共用已有的升级中标记，避免直推绕过 Dispatch 的选机保护。
object AgentUpgradeMarker {
    const val TTL_SECONDS = 60L
    fun key(projectId: String, agentId: String) = "third_party_agent_upgrade_${projectId}_$agentId"
}
