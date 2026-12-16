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

import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Test
import org.springframework.beans.factory.support.DefaultListableBeanFactory
import org.springframework.context.annotation.AnnotatedBeanDefinitionReader
import org.springframework.context.annotation.ConfigurationClassPostProcessor
import org.springframework.core.env.MapPropertySource
import org.springframework.core.env.StandardEnvironment

class AgentV2MqConfigurationTest {
    @Test
    fun `仅本服务网关配置完整时启用 V2`() {
        val url = "agent.v2.gateway.url" to "http://gateway.invalid"
        val token = "agent.v2.gateway.environment-token" to "token"
        checkConfig(emptyMap(), false)
        checkConfig(mapOf(url), false)
        checkConfig(mapOf(token), false)
        checkConfig(mapOf(url, token.first to " "), false)
        checkConfig(mapOf(url, "agent.v2.gateway.dispatch-token" to "other"), false)
        checkConfig(mapOf(url, token, "agent.v2.enabled" to "false"), false)
        checkConfig(mapOf(url, token), true)
        checkConfig(mapOf(url, "agent.v2.gateway.service-token" to "legacy"), true)
    }

    private fun checkConfig(properties: Map<String, String>, enabled: Boolean) {
        val env = StandardEnvironment().apply {
            propertySources.addFirst(MapPropertySource("test", properties))
        }
        val factory = DefaultListableBeanFactory()
        AnnotatedBeanDefinitionReader(factory, env).register(AgentV2MqConfiguration::class.java, V2OnlineReconcileJob::class.java)
        ConfigurationClassPostProcessor().apply {
            setEnvironment(env)
            postProcessBeanDefinitionRegistry(factory)
        }
        assertEquals(enabled, factory.containsBeanDefinition("agentV2EnvironmentListenerContainer"))
        assertEquals(enabled, factory.containsBeanDefinition("v2OnlineReconcileJob"))
    }
}
