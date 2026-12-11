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

package com.tencent.devops.worker.common.heartbeat

import ch.qos.logback.classic.AsyncAppender
import ch.qos.logback.classic.Logger
import ch.qos.logback.classic.LoggerContext
import ch.qos.logback.classic.joran.JoranConfigurator
import ch.qos.logback.core.CoreConstants
import com.tencent.devops.common.api.exception.RemoteServiceException
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertNotNull
import org.junit.jupiter.api.Assertions.assertNull
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.Test
import java.net.SocketTimeoutException

class HeartbeatLogStateTest {

    @Test
    fun `resolveStatusLogIntervalMs parses go durations and falls back safely`() {
        assertEquals(300_000L, HeartbeatLogState.resolveStatusLogIntervalMs(null))
        assertEquals(300_000L, HeartbeatLogState.resolveStatusLogIntervalMs(""))
        assertEquals(300_000L, HeartbeatLogState.resolveStatusLogIntervalMs("0"))
        assertEquals(300_000L, HeartbeatLogState.resolveStatusLogIntervalMs("-5s"))
        assertEquals(300_000L, HeartbeatLogState.resolveStatusLogIntervalMs("invalid"))
        assertEquals(500L, HeartbeatLogState.resolveStatusLogIntervalMs("500ms"))
        assertEquals(30_000L, HeartbeatLogState.resolveStatusLogIntervalMs("30s"))
        assertEquals(600_000L, HeartbeatLogState.resolveStatusLogIntervalMs("10m"))
        assertEquals(3_600_000L, HeartbeatLogState.resolveStatusLogIntervalMs("1h"))
        // 与 Go time.ParseDuration 对齐：组合单位、小数
        assertEquals(90_000L, HeartbeatLogState.resolveStatusLogIntervalMs("1m30s"))
        assertEquals(5_400_000L, HeartbeatLogState.resolveStatusLogIntervalMs("1.5h"))
        assertEquals(9_900_000L, HeartbeatLogState.resolveStatusLogIntervalMs("2h45m"))
        assertEquals(1_500L, HeartbeatLogState.resolveStatusLogIntervalMs("1500000us"))
        assertEquals(30_000L, HeartbeatLogState.resolveStatusLogIntervalMs(" 30s "))
        // Go 不接受不带单位的非零数字、未知单位、大写单位，统一回退默认值
        assertEquals(300_000L, HeartbeatLogState.resolveStatusLogIntervalMs("30"))
        assertEquals(300_000L, HeartbeatLogState.resolveStatusLogIntervalMs("10M"))
        assertEquals(300_000L, HeartbeatLogState.resolveStatusLogIntervalMs("5d"))
        assertEquals(300_000L, HeartbeatLogState.resolveStatusLogIntervalMs("1m30"))
        assertEquals(300_000L, HeartbeatLogState.resolveStatusLogIntervalMs("-1m30s"))
    }

    @Test
    fun `parseGoDurationMs matches go semantics`() {
        assertEquals(0L, HeartbeatLogState.parseGoDurationMs("0"))
        assertEquals(-90_000L, HeartbeatLogState.parseGoDurationMs("-1m30s"))
        assertEquals(1L, HeartbeatLogState.parseGoDurationMs("500us"))
        assertEquals(1L, HeartbeatLogState.parseGoDurationMs("1\u00b5s"))
        assertEquals(500L, HeartbeatLogState.parseGoDurationMs(".5s"))
        assertNull(HeartbeatLogState.parseGoDurationMs(""))
        assertNull(HeartbeatLogState.parseGoDurationMs("-"))
        assertNull(HeartbeatLogState.parseGoDurationMs("s"))
        assertNull(HeartbeatLogState.parseGoDurationMs("1 m"))
    }

    @Test
    fun `successes log on first connect and summarize after interval`() {
        val state = HeartbeatLogState(intervalMs = 60_000L)
        // 使用负的 monotonic 起点，验证 System.nanoTime() 为负时仍正常工作
        val t0 = -1_000_000L
        val wall0 = 1_700_000_000_000L

        val first = state.recordSuccess(t0, wall0)
        assertNotNull(first)
        assertEquals(HeartbeatLogState.LogLevel.INFO, first!!.level)
        assertTrue(first.message.startsWith("Heartbeat connected "))
        assertTrue(first.message.contains("success=1 failed=0"))

        assertNull(state.recordSuccess(t0 + 2_000L, wall0 + 2_000L))
        assertNull(state.recordSuccess(t0 + 4_000L, wall0 + 4_000L))

        val summary = state.recordSuccess(t0 + 60_000L, wall0 + 60_000L)
        assertNotNull(summary)
        assertEquals(HeartbeatLogState.LogLevel.INFO, summary!!.level)
        assertTrue(summary.message.startsWith("Heartbeat healthy "))
        assertTrue(summary.message.contains("window=60s"))
        assertTrue(summary.message.contains("success=3 failed=0"))
    }

    @Test
    fun `failures throttle repeated same error and log recovery`() {
        val state = HeartbeatLogState(intervalMs = 60_000L)
        val t0 = 10_000L
        val wall0 = 1_700_000_000_000L

        // 先建立一次连接
        assertNotNull(state.recordSuccess(t0, wall0))

        // 首次失败立刻 WARN
        val f1 = state.recordFailure(t0 + 2_000L, "timeout:read", "read timed out")
        assertEquals(HeartbeatLogState.LogLevel.WARN, f1.level)
        assertTrue(f1.message.contains("consecutive_failures=1"))
        assertTrue(f1.message.contains("failures_since_last_log=1"))

        // 窗口内同类错误降级 DEBUG
        val f2 = state.recordFailure(t0 + 4_000L, "timeout:read", "read timed out")
        assertEquals(HeartbeatLogState.LogLevel.DEBUG, f2.level)
        assertTrue(f2.message.contains("consecutive_failures=2"))

        // 错误类型变化立即 WARN
        val f3 = state.recordFailure(t0 + 6_000L, "remote:503:", "service unavailable")
        assertEquals(HeartbeatLogState.LogLevel.WARN, f3.level)
        assertTrue(f3.message.contains("consecutive_failures=3"))
        assertTrue(f3.message.contains("failures_since_last_log=2"))

        // 恢复时立即 INFO，汇报完整故障次数和中断时长
        val recovered = state.recordSuccess(t0 + 12_000L, wall0 + 12_000L)
        assertNotNull(recovered)
        assertEquals(HeartbeatLogState.LogLevel.INFO, recovered!!.level)
        assertTrue(recovered.message.startsWith("Heartbeat recovered failed_count=3 outage=10s"))
        assertTrue(recovered.message.contains("success=1 failed=3"))
    }

    @Test
    fun `classifyError produces stable keys`() {
        val remote = RemoteServiceException(errorMessage = "err", httpStatus = 503, errorCode = 2101182)
        assertEquals("remote:503:2101182", HeartbeatLogState.classifyError(remote))

        val timeout = SocketTimeoutException("connect timed out")
        assertEquals("timeout:connect timed out", HeartbeatLogState.classifyError(timeout))
    }

    @Test
    fun `heartbeat thread factory creates high priority daemon thread`() {
        val thread = Heartbeat.newHeartbeatThreadFactory().newThread {}
        assertEquals(Heartbeat.HEARTBEAT_THREAD_NAME, thread.name)
        assertTrue(thread.isDaemon)
        assertEquals(Thread.MAX_PRIORITY, thread.priority)
    }

    @Test
    fun `logback xml uses non blocking async appenders`() {
        val context = LoggerContext()
        val configurator = JoranConfigurator()
        configurator.context = context
        val stream = javaClass.classLoader.getResourceAsStream("logback.xml")
        assertNotNull(stream, "logback.xml should exist on classpath")
        stream!!.use { configurator.doConfigure(it) }

        try {
            val root = context.getLogger(Logger.ROOT_LOGGER_NAME)
            val asyncFile = root.getAppender("asyncFile") as? AsyncAppender
            assertNotNull(asyncFile, "root logger should attach asyncFile AsyncAppender")
            assertTrue(asyncFile!!.isNeverBlock, "asyncFile must have neverBlock=true")

            val logApiLogger = context.getLogger("com.tencent.devops.worker.common.api.log.LogResourceApi")
            val asyncRuntime = logApiLogger.getAppender("asyncRuntime") as? AsyncAppender
            assertNotNull(asyncRuntime, "LogResourceApi logger should attach asyncRuntime AsyncAppender")
            assertTrue(asyncRuntime!!.isNeverBlock, "asyncRuntime must have neverBlock=true")

            // 退出钩子只排空队列、不停止 context：不能注册 DefaultShutdownHook
            val hookThread = context.getObject(CoreConstants.SHUTDOWN_HOOK_THREAD) as? Thread
            assertNotNull(hookThread, "logback.xml should register a shutdown hook")
            Runtime.getRuntime().removeShutdownHook(hookThread)
        } finally {
            context.stop()
        }
    }
}
