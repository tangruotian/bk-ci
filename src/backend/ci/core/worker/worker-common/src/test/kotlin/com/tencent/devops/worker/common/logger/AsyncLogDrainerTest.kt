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

package com.tencent.devops.worker.common.logger

import ch.qos.logback.classic.AsyncAppender
import ch.qos.logback.classic.Level
import ch.qos.logback.classic.Logger
import ch.qos.logback.classic.LoggerContext
import ch.qos.logback.classic.spi.ILoggingEvent
import ch.qos.logback.classic.util.LogbackMDCAdapter
import ch.qos.logback.core.AppenderBase
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.Test
import java.util.Collections

class AsyncLogDrainerTest {

    /** 模拟磁盘 I/O 慢的下游 appender。 */
    private class SlowListAppender(private val delayMs: Long) : AppenderBase<ILoggingEvent>() {
        val events: MutableList<String> = Collections.synchronizedList(mutableListOf())
        override fun append(eventObject: ILoggingEvent) {
            Thread.sleep(delayMs)
            events.add(eventObject.formattedMessage)
        }
    }

    private fun newContext(delayMs: Long): Triple<LoggerContext, AsyncAppender, SlowListAppender> {
        // 手工创建的 LoggerContext 需显式设置 MDCAdapter（生产中由 SLF4J provider 设置），
        // 否则 AsyncAppender.preprocess -> prepareForDeferredProcessing 会 NPE。
        val context = LoggerContext().apply { setMDCAdapter(LogbackMDCAdapter()) }
        val slow = SlowListAppender(delayMs).apply {
            this.context = context
            name = "slow"
            start()
        }
        val async = AsyncAppender().apply {
            this.context = context
            name = "async"
            queueSize = 1024
            discardingThreshold = 0
            isNeverBlock = true
            addAppender(slow)
            start()
        }
        val root = context.getLogger(Logger.ROOT_LOGGER_NAME)
        root.level = Level.INFO
        root.addAppender(async)
        return Triple(context, async, slow)
    }

    @Test
    fun `awaitDrained flushes queued events without stopping appenders`() {
        val (context, async, slow) = newContext(delayMs = 5)
        try {
            val logger = context.getLogger("test")
            repeat(50) { logger.info("event-$it") }

            AsyncLogDrainer.awaitDrained(context, maxWaitMs = 5_000)

            assertEquals(50, slow.events.size, "all queued events should be written before returning")
            assertTrue(async.isStarted, "drain must not stop the async appender")

            // 排空后（模拟其他 shutdown hook 晚到的日志）仍能继续写入
            logger.info("late-event")
            AsyncLogDrainer.awaitDrained(context, maxWaitMs = 2_000)
            assertEquals("late-event", slow.events.last())
        } finally {
            context.stop()
        }
    }

    @Test
    fun `awaitDrained respects max wait`() {
        val (context, _, slow) = newContext(delayMs = 200)
        try {
            val logger = context.getLogger("test")
            repeat(20) { logger.info("event-$it") }

            val start = System.nanoTime()
            AsyncLogDrainer.awaitDrained(context, maxWaitMs = 300)
            val elapsedMs = (System.nanoTime() - start) / 1_000_000

            assertTrue(elapsedMs < 1_000, "should give up around maxWaitMs, took ${elapsedMs}ms")
            assertTrue(slow.events.size < 20)
        } finally {
            context.stop()
        }
    }

    @Test
    fun `shutdown hook drains but keeps context running`() {
        val (context, async, slow) = newContext(delayMs = 1)
        try {
            context.getLogger("test").info("before-exit")
            val hook = AsyncLogDrainShutdownHook().apply { this.context = context }
            hook.run()
            assertEquals(listOf("before-exit"), slow.events.toList())
            assertTrue(async.isStarted)
            assertTrue(context.isStarted)
        } finally {
            context.stop()
        }
    }
}
