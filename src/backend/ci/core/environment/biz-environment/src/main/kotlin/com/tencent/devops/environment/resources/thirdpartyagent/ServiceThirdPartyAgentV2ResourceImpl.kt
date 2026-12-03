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

package com.tencent.devops.environment.resources.thirdpartyagent

import com.tencent.devops.common.api.pojo.Result
import com.tencent.devops.common.web.RestResource
import com.tencent.devops.environment.api.thirdpartyagent.ServiceThirdPartyAgentV2Resource
import com.tencent.devops.environment.pojo.v2.AgentV2ConfigPayload
import com.tencent.devops.environment.pojo.v2.AgentV2RegisterReq
import com.tencent.devops.environment.pojo.v2.AgentV2UpgradeAttemptReq
import com.tencent.devops.environment.pojo.v2.AgentV2VerifyReq
import com.tencent.devops.environment.pojo.v2.AgentV2VerifyResp
import com.tencent.devops.environment.service.thirdpartyagent.v2.AgentUpgradeAttemptTracker
import com.tencent.devops.environment.service.thirdpartyagent.v2.AgentV2ControlService
import com.tencent.devops.environment.service.thirdpartyagent.upgrade.AgentPropsScope
import org.springframework.beans.factory.annotation.Autowired

@RestResource
class ServiceThirdPartyAgentV2ResourceImpl @Autowired constructor(
    private val controlService: AgentV2ControlService,
    private val agentPropsScope: AgentPropsScope,
    private val upgradeAttemptTracker: AgentUpgradeAttemptTracker
) : ServiceThirdPartyAgentV2Resource {

    override fun verify(req: AgentV2VerifyReq): Result<AgentV2VerifyResp?> {
        val verified = controlService.verifyAgent(req)
            ?: return Result(status = 1, message = "agent unauthorized", data = null)
        return Result(verified)
    }

    override fun register(req: AgentV2RegisterReq): Result<AgentV2ConfigPayload?> {
        val cfg = controlService.registerAgent(req)
            ?: return Result(status = 1, message = "agent not found or deleted", data = null)
        return Result(cfg)
    }

    override fun recordUpgradeDispatched(
        projectId: String,
        agentId: String,
        req: AgentV2UpgradeAttemptReq
    ): Result<Boolean> {
        upgradeAttemptTracker.recordDispatched(
            agentHashId = agentId,
            targetAgentVer = if (req.agent) {
                req.targetAgentVersion.ifBlank { agentPropsScope.getAgentVersion() }
            } else {
                ""
            },
            targetWorkerVer = if (req.worker) {
                req.targetWorkerVersion.ifBlank { agentPropsScope.getWorkerVersion() }
            } else {
                ""
            }
        )
        return Result(true)
    }

    override fun recordUpgradeFinished(
        projectId: String,
        agentId: String,
        success: Boolean
    ): Result<Boolean> {
        upgradeAttemptTracker.onUpgradeReported(agentId, success)
        return Result(true)
    }
}
