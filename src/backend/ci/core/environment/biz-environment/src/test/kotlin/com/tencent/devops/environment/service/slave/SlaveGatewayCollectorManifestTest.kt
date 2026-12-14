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

package com.tencent.devops.environment.service.slave

import com.tencent.devops.common.service.config.CommonConfig
import com.tencent.devops.environment.dao.slave.SlaveGatewayDao
import com.tencent.devops.environment.service.AgentUrlService
import com.tencent.devops.environment.service.thirdpartyagent.upgrade.AgentPropsScope
import com.tencent.devops.model.environment.tables.records.TEnvironmentSlaveGatewayRecord
import com.tencent.devops.environment.service.thirdpartyagent.v2.V2CollectorManifestService
import io.mockk.every
import io.mockk.mockk
import org.jooq.DSLContext
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertNull
import org.junit.jupiter.api.Test

class SlaveGatewayCollectorManifestTest {
    @Test
    fun `manifest URL is read from the agent gateway row`() {
        val dsl = mockk<DSLContext>()
        val dao = mockk<SlaveGatewayDao>()
        every { dao.list(dsl) } returns listOf(
            TEnvironmentSlaveGatewayRecord().apply {
                name = "sz"
                showName = "深圳"
                gateway = "http://sz.gateway.test"
            },
            TEnvironmentSlaveGatewayRecord().apply {
                name = "sz-https"
                showName = "深圳 HTTPS"
                gateway = "https://sz.gateway.test/"
                collectorManifestUrl = "https://sz.repo.test/collector/manifest.json"
            },
            TEnvironmentSlaveGatewayRecord().apply {
                name = "sh"
                showName = "上海"
                gateway = "sh.gateway.test"
                collectorManifestUrl = "https://sh.repo.test/manifest.json"
            }
        )
        val gateways = SlaveGatewayService(
            dsl, dao, mockk<CommonConfig>(), mockk<AgentPropsScope>(), mockk<AgentUrlService>()
        )
        val service = V2CollectorManifestService(gateways)
        val manifest = "https://sz.repo.test/collector/manifest.json"

        assertEquals("sz-https", gateways.getZoneName("https://sz.gateway.test"))
        assertEquals(manifest, service.getCollectorManifestUrl("https://sz.gateway.test"))
        assertEquals(manifest, service.getCollectorManifestUrl(" https://sz.gateway.test// "))
        assertNull(service.getCollectorManifestUrl("http://sz.gateway.test/"))
        assertEquals(
            "https://sh.repo.test/manifest.json",
            service.getCollectorManifestUrl("http://sh.gateway.test/")
        )
        assertNull(service.getCollectorManifestUrl("unknown.gateway.test"))
        assertNull(service.getCollectorManifestUrl(null))
    }
}
