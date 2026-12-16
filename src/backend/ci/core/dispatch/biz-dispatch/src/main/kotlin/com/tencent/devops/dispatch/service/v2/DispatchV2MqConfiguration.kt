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

import com.fasterxml.jackson.databind.ObjectMapper
import com.tencent.devops.common.redis.RedisLock
import com.tencent.devops.common.redis.RedisOperation
import com.tencent.devops.dispatch.dao.v2.V2BuildDao
import org.jooq.DSLContext
import org.slf4j.LoggerFactory
import org.springframework.amqp.core.AmqpAdmin
import org.springframework.amqp.core.Binding
import org.springframework.amqp.core.BindingBuilder
import org.springframework.amqp.core.DirectExchange
import org.springframework.amqp.core.Message
import org.springframework.amqp.core.MessageDeliveryMode
import org.springframework.amqp.core.MessageListener
import org.springframework.amqp.core.MessageProperties
import org.springframework.amqp.core.Queue
import org.springframework.amqp.core.QueueBuilder
import org.springframework.amqp.rabbit.connection.ConnectionFactory
import org.springframework.amqp.rabbit.core.RabbitTemplate
import org.springframework.amqp.rabbit.listener.SimpleMessageListenerContainer
import org.springframework.beans.factory.annotation.Qualifier
import org.springframework.beans.factory.annotation.Value
import org.springframework.boot.autoconfigure.condition.ConditionalOnProperty
import org.springframework.context.annotation.Bean
import org.springframework.context.annotation.Condition
import org.springframework.context.annotation.ConditionContext
import org.springframework.context.annotation.Conditional
import org.springframework.context.annotation.Configuration
import org.springframework.core.type.AnnotatedTypeMetadata
import org.springframework.scheduling.annotation.Scheduled

// 只检查本服务的本地配置。启动期间不探测 Gateway，也不依赖 Rabbit 自动配置的注册顺序。
internal class DispatchGatewayConfigured : Condition {
    override fun matches(context: ConditionContext, metadata: AnnotatedTypeMetadata): Boolean {
        val env = context.environment
        val token = env.getProperty("agent.v2.gateway.dispatch-token")
            ?: env.getProperty("agent.v2.gateway.service-token")
        return !env.getProperty("agent.v2.gateway.url").isNullOrBlank() && !token.isNullOrBlank()
    }
}

@Configuration
@Conditional(DispatchGatewayConfigured::class)
@ConditionalOnProperty(prefix = "agent.v2", name = ["enabled"], havingValue = "true", matchIfMissing = true)
class DispatchV2MqConfiguration(
    private val dslContext: DSLContext,
    private val dao: V2BuildDao,
    private val gateway: DispatchGatewayClient,
    private val redis: RedisOperation,
    private val mapper: ObjectMapper,
    connectionFactory: ConnectionFactory
) {
    private val publisher = RabbitTemplate(connectionFactory)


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

    // 同一个两秒窗口只查一次。锁随窗口过期，避免其他副本在本轮发布后再次查询。
    @Scheduled(cron = "*/2 * * * * *")
    fun publishSnapshot() {
        if (!gateway.isConfigured()) return
        val version = System.currentTimeMillis() / 2000
        if (!RedisLock(redis, "dispatch:v2:snapshot:$version", 10L).tryLock()) return
        val targets = dao.queueSnapshot(dslContext)
        val body = mapper.writeValueAsBytes(mapOf("version" to version, "targets" to targets))
        val properties = MessageProperties().apply {
            deliveryMode = MessageDeliveryMode.NON_PERSISTENT
            expiration = "5000"
        }
        publisher.send(exchangeName, "$routingKey.snapshot", Message(body, properties))
    }

    @Bean(name = ["dispatchAgentV2Queue"])
    fun dispatchAgentV2Queue(): Queue = QueueBuilder.durable("$queueName.claim").ttl(5000).build()

    @Bean(name = ["dispatchAgentV2Binding"])
    fun dispatchAgentV2Binding(
        @Qualifier("dispatchAgentV2Queue") queue: Queue,
        @Qualifier("dispatchAgentV2EventExchange") exchange: DirectExchange
    ): Binding {
        return BindingBuilder.bind(queue).to(exchange).with("$routingKey.claim")
    }

    @Bean(name = ["dispatchAgentV2ListenerContainer"])
    fun dispatchAgentV2ListenerContainer(
        connectionFactory: ConnectionFactory,
        rabbitAdmin: AmqpAdmin,
        @Qualifier("dispatchAgentV2Queue") queue: Queue,
        dispatcher: V2BuildDispatcher
    ): SimpleMessageListenerContainer = SimpleMessageListenerContainer(connectionFactory).apply {
        // 地址已配但令牌缺失的实例不能从共享队列取走其他副本可以处理的领取请求。
        if (!gateway.isConfigured()) {
            setAutoStartup(false)
            LoggerFactory.getLogger(DispatchV2MqConfiguration::class.java)
                .warn("V2 claim consumer disabled: missing Gateway URL or Dispatch token")
        }
        setQueueNames(queue.name)
        setAmqpAdmin(rabbitAdmin)
        setConcurrentConsumers(8)
        setMaxConcurrentConsumers(32)
        setPrefetchCount(1)
        // 领取意向可由下次快照重新匹配，不重放历史请求。
        setDefaultRequeueRejected(false)
        setMessageListener(MessageListener { message ->
            dispatcher.dispatchOne(mapper.readValue(message.body, BuildClaim::class.java))
        })
    }
}
