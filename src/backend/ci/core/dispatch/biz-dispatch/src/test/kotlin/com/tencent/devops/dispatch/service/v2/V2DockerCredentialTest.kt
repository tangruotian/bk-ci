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

package com.tencent.devops.dispatch.service.v2

import com.tencent.devops.common.api.pojo.Result
import com.tencent.devops.common.client.Client
import com.tencent.devops.dispatch.utils.DispatchCommonUtils
import com.tencent.devops.process.api.service.ServiceTemplateAcrossResource
import com.tencent.devops.process.pojo.BuildTemplateAcrossInfo
import com.tencent.devops.process.pojo.TemplateAcrossInfoType
import com.tencent.devops.ticket.pojo.enums.CredentialType
import io.mockk.every
import io.mockk.mockk
import io.mockk.mockkObject
import io.mockk.unmockkObject
import io.mockk.verify
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertNull
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.params.ParameterizedTest
import org.junit.jupiter.params.provider.ValueSource

class V2DockerCredentialTest {
    private val client = mockk<Client>()
    private val templates = mockk<ServiceTemplateAcrossResource>()
    private val service = V2DockerService(client, mockk(), mockk(), mockk(), true)
    private val type = CredentialType.USERNAME_PASSWORD

    @BeforeEach
    fun setUp() {
        mockkObject(DispatchCommonUtils)
        every { client.get(ServiceTemplateAcrossResource::class) } returns templates
    }

    @AfterEach
    fun tearDown() {
        unmockkObject(DispatchCommonUtils)
    }

    private fun prepare(credential: String) = service.prepareDockerInfo(
        "task", """{"agentId":"agent","secretKey":"stub","image":"image","credential":$credential}"""
    ).credential!!

    @Test
    fun `已有内联凭据时不取票`() {
        val result = prepare("""{"user":"user","password":"password","credentialId":"id"}""")
        assertEquals("user", result.user)
        assertEquals("password", result.password)
        verify(exactly = 0) { DispatchCommonUtils.getCredential(any(), any(), any(), any(), any()) }
    }

    @Test
    fun `优先使用显式凭据项目，成功后不再查模板`() {
        every { DispatchCommonUtils.getCredential(client, "source", "id", type) } returns
            mutableMapOf("v1" to "user", "v2" to "password")
        val result = prepare(
            """{"credentialId":"id","credentialProjectId":"source","acrossTemplateId":"t","jobId":"job"}"""
        )
        assertEquals("user", result.user)
        assertEquals("password", result.password)
        assertNull(result.errMsg)
        verify(exactly = 0) { templates.getBuildAcrossTemplateInfo(any(), any()) }
    }

    @Test
    fun `只提供凭据 ID 时使用任务所属项目`() {
        every { DispatchCommonUtils.getCredential(client, "task", "id", type) } returns
            mutableMapOf("v1" to "user", "v2" to "password")
        val result = prepare("""{"credentialId":"id"}""")
        assertEquals("user", result.user)
        assertEquals("password", result.password)
        assertNull(result.errMsg)
    }

    @Test
    fun `没有模板实例时保留任务项目的取票错误`() {
        every { DispatchCommonUtils.getCredential(client, "task", "id", type) } throws Exception("no ticket")
        val result = prepare("""{"credentialId":"id","acrossTemplateId":"t"}""")
        assertNull(result.user)
        assertNull(result.password)
        assertEquals("no ticket", result.errMsg)
        verify(exactly = 0) { templates.getBuildAcrossTemplateInfo(any(), any()) }
    }

    @ParameterizedTest
    @ValueSource(strings = ["missing", "partial", "unrelated"])
    fun `跨项目回退只接受匹配的 JOB 实例且保留跨项目权限校验`(scenario: String) {
        every { DispatchCommonUtils.getCredential(client, "task", "id", type) } answers {
            if (scenario == "partial") mutableMapOf("v1" to "incomplete") else error("no ticket")
        }
        val candidates = mutableListOf(
            BuildTemplateAcrossInfo("t", TemplateAcrossInfoType.STEP, mutableListOf("job"), "step-project"),
            BuildTemplateAcrossInfo("t", TemplateAcrossInfoType.JOB, mutableListOf("other"), "unrelated-project")
        )
        if (scenario != "unrelated") {
            candidates += BuildTemplateAcrossInfo("t", TemplateAcrossInfoType.JOB, mutableListOf("job"), "target")
        }
        every { templates.getBuildAcrossTemplateInfo("task", "t") } returns Result(candidates)
        every { DispatchCommonUtils.getCredential(client, "target", "id", type, acrossProject = true) } returns
            mutableMapOf("v1" to "matched", "v2" to "password")
        val result = prepare("""{"credentialId":"id","acrossTemplateId":"t","jobId":"job"}""")
        assertNull(result.errMsg)
        if (scenario == "unrelated") {
            assertNull(result.user)
            assertNull(result.password)
            verify(exactly = 0) { DispatchCommonUtils.getCredential(any(), any(), any(), any(), true) }
        } else {
            assertEquals("matched", result.user)
            assertEquals("password", result.password)
            verify(exactly = 1) { DispatchCommonUtils.getCredential(client, "target", "id", type, true) }
        }
    }
}
