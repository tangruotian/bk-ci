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

import com.tencent.devops.environment.pojo.slave.SlaveGateway
import com.tencent.devops.environment.service.slave.SlaveGatewayService
import org.springframework.stereotype.Service

@Service
class V2CollectorManifestService(private val gateways: SlaveGatewayService) {
    /** 安装和 V2 配置下发共用网关缓存中的清单地址，缺失时由 Agent 保留本地配置。 */
    fun getCollectorManifestUrl(gateway: String?): String? {
        if (gateway.isNullOrBlank()) return null
        return findByGateway(gateway)?.collectorManifestUrl
    }

    private fun findByGateway(gateway: String): SlaveGateway? {
        val gatewayList = gateways.getGateway()
        val address = gateway.trim().trimEnd('/')
        // 优先匹配相同协议，再兼容历史配置里省略协议的地址。
        gatewayList.firstOrNull { it.gateway.trim().trimEnd('/') == address }?.let { return it }
        val withoutScheme = address.removePrefix("http://").removePrefix("https://")
        return gatewayList.firstOrNull {
            it.gateway.trim().trimEnd('/').removePrefix("http://").removePrefix("https://") == withoutScheme
        }
    }
}
