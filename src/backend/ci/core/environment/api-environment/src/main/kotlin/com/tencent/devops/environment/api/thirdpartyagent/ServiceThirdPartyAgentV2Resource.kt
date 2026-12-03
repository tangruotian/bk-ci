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

package com.tencent.devops.environment.api.thirdpartyagent

import com.tencent.devops.common.api.pojo.Result
import com.tencent.devops.environment.pojo.v2.AgentV2ConfigPayload
import com.tencent.devops.environment.pojo.v2.AgentV2RegisterReq
import com.tencent.devops.environment.pojo.v2.AgentV2UpgradeAttemptReq
import com.tencent.devops.environment.pojo.v2.AgentV2VerifyReq
import com.tencent.devops.environment.pojo.v2.AgentV2VerifyResp
import io.swagger.v3.oas.annotations.Operation
import io.swagger.v3.oas.annotations.tags.Tag
import jakarta.ws.rs.Consumes
import jakarta.ws.rs.POST
import jakarta.ws.rs.Path
import jakarta.ws.rs.PathParam
import jakarta.ws.rs.Produces
import jakarta.ws.rs.QueryParam
import jakarta.ws.rs.core.MediaType

@Tag(name = "SERVICE_THIRD_PARTY_AGENT_V2", description = "第三方构建机 V2 网关控制面内部接口")
@Path("/service/thirdPartyAgent/v2")
@Produces(MediaType.APPLICATION_JSON)
@Consumes(MediaType.APPLICATION_JSON)
interface ServiceThirdPartyAgentV2Resource {

    @Operation(summary = "网关首次握手回源校验密钥")
    @POST
    @Path("/verify")
    fun verify(req: AgentV2VerifyReq): Result<AgentV2VerifyResp?>

    @Operation(summary = "网关首次注册同步元数据并拉取初始配置")
    @POST
    @Path("/register")
    fun register(req: AgentV2RegisterReq): Result<AgentV2ConfigPayload?>

    @Operation(summary = "记录 V1 轮询链路实际下发升级指令时刻")
    @POST
    @Path("/projects/{projectId}/agents/{agentId}/upgradeDispatched")
    fun recordUpgradeDispatched(
        @PathParam("projectId")
        projectId: String,
        @PathParam("agentId")
        agentId: String,
        req: AgentV2UpgradeAttemptReq
    ): Result<Boolean>

    @Operation(summary = "上报升级跳过或完成，清理待确认升级计时")
    @POST
    @Path("/projects/{projectId}/agents/{agentId}/upgradeFinished")
    fun recordUpgradeFinished(
        @PathParam("projectId")
        projectId: String,
        @PathParam("agentId")
        agentId: String,
        @QueryParam("success")
        success: Boolean
    ): Result<Boolean>
}
