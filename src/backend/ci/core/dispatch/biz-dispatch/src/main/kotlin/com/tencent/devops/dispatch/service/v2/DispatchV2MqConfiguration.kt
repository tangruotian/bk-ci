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

import org.slf4j.LoggerFactory
import org.springframework.amqp.core.AcknowledgeMode
import org.springframework.amqp.core.Binding
import org.springframework.amqp.core.BindingBuilder
import org.springframework.amqp.core.DirectExchange
import org.springframework.amqp.core.MessageListener
import org.springframework.amqp.core.Queue
import org.springframework.amqp.core.QueueBuilder
import org.springframework.amqp.rabbit.config.RetryInterceptorBuilder
import org.springframework.amqp.rabbit.core.RabbitTemplate
import org.springframework.amqp.rabbit.retry.RepublishMessageRecoverer
import org.springframework.amqp.rabbit.connection.ConnectionFactory
import org.springframework.amqp.core.AmqpAdmin
import org.springframework.amqp.rabbit.listener.SimpleMessageListenerContainer
import org.springframework.beans.factory.annotation.Qualifier
import org.springframework.beans.factory.annotation.Value
import org.springframework.boot.autoconfigure.condition.ConditionalOnExpression
import org.springframework.boot.autoconfigure.condition.ConditionalOnProperty
import org.springframework.context.annotation.Bean
import org.springframework.context.annotation.Configuration

@Configuration
// 组件扫描早于 RabbitAutoConfiguration，此时按 Bean 存在性判断会静默跳过整个消费配置。
@ConditionalOnExpression("'\${agent.v2.gateway.url:}' != ''")
@ConditionalOnProperty(prefix = "agent.v2", name = ["enabled"], havingValue = "true", matchIfMissing = true)
class DispatchV2MqConfiguration {

    @Value("\${agent.v2.mq.exchange:e.engine.agent.v2.event}")
    private val exchangeName: String = "e.engine.agent.v2.event"

    @Value("\${agent.v2.mq.routing-key:r.engine.agent.v2.event}")
    private val routingKey: String = "r.engine.agent.v2.event"

    @Value("\${agent.v2.mq.dispatch-queue:q.engine.agent.v2.event.dispatch}")
    private val queueName: String = "q.engine.agent.v2.event.dispatch"

    @Bean(name = ["dispatchAgentV2EventExchange"])
    fun dispatchAgentV2EventExchange(): DirectExchange {
        return DirectExchange(exchangeName, true, false)
    }

    @Bean
    fun dispatchAgentV2DeadLetterQueue(): Queue = QueueBuilder.durable("$queueName.dlq")
        .maxLength(10000L).ttl(604800000).build()

    @Bean(name = ["dispatchAgentV2Queue"])
    fun dispatchAgentV2Queue(): Queue {
        return Queue(queueName, true)
    }

    @Bean(name = ["dispatchAgentV2Binding"])
    fun dispatchAgentV2Binding(
        @Qualifier("dispatchAgentV2Queue") queue: Queue,
        @Qualifier("dispatchAgentV2EventExchange") exchange: DirectExchange
    ): Binding {
        return BindingBuilder.bind(queue).to(exchange).with(routingKey)
    }

    @Bean(name = ["dispatchAgentV2ListenerContainer"])
    fun dispatchAgentV2ListenerContainer(
        connectionFactory: ConnectionFactory,
        rabbitAdmin: AmqpAdmin,
        @Qualifier("dispatchAgentV2Queue") queue: Queue,
        reconciler: V2BuildReconciler
    ): SimpleMessageListenerContainer {
        val container = SimpleMessageListenerContainer(connectionFactory)
        container.setQueueNames(queue.name)
        container.setConcurrentConsumers(2)
        container.setMaxConcurrentConsumers(8)
        container.setAmqpAdmin(rabbitAdmin)
        container.setAcknowledgeMode(AcknowledgeMode.AUTO)
        container.setDefaultRequeueRejected(false)
        container.setAdviceChain(
            RetryInterceptorBuilder.stateless()
                .maxAttempts(4)
                .backOffOptions(500L, 2.0, 5000L)
                .recoverer(RepublishMessageRecoverer(RabbitTemplate(connectionFactory), "", "$queueName.dlq"))
                .build()
        )
        container.setMessageListener(
            MessageListener { message ->
                try {
                    val body = String(message.body, Charsets.UTF_8)
                    reconciler.handleGatewayMqMessage(body)
                } catch (ex: Exception) {
                    logger.warn("consume agentV2 dispatch mq event failed: ${ex.message}", ex)
                    throw ex
                }
            }
        )
        return container
    }

    companion object {
        private val logger = LoggerFactory.getLogger(DispatchV2MqConfiguration::class.java)
    }
}
