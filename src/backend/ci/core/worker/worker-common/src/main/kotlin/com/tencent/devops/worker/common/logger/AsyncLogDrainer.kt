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

import ch.qos.logback.classic.LoggerContext
import ch.qos.logback.core.AsyncAppenderBase
import ch.qos.logback.core.hook.ShutdownHookBase
import org.slf4j.LoggerFactory
import java.util.concurrent.TimeUnit

/**
 * 等待 logback AsyncAppender 中已提交的日志全部落盘，但**不停止** LoggerContext。
 *
 * 为什么不用 logback 自带的 DefaultShutdownHook：JVM 的各个 shutdown hook 是并发执行、没有先后顺序的，
 * DefaultShutdownHook 会 stop 整个 LoggerContext，此后其他 hook（如 KillBuildProcessTree 的
 * "kill process tree done"、LoggerService.stop）打印的日志会被已停止的 AsyncAppender 直接丢弃。
 * 这里只等待排空，appender 保持可用，晚到的日志仍可写入，并由各 hook 自身在结束前再调用一次 [awaitDrained]。
 *
 * "排空"的判定：队列为空**且** worker 线程阻塞在 BlockingQueue.take() 上。
 * 仅看队列长度不够——logback 1.3+ 的 Worker 会 drainTo 把一批事件搬到本地列表后逐条 append，
 * 此时队列已空但这一批（最多 queueSize 条）还没写盘。worker 线程名固定为 "AsyncAppender-Worker-<appender 名>"。
 */
object AsyncLogDrainer {
    const val DEFAULT_MAX_WAIT_MS = 2000L
    private const val POLL_INTERVAL_MS = 10L
    private const val WORKER_THREAD_PREFIX = "AsyncAppender-Worker-"

    fun awaitDrained(maxWaitMs: Long = DEFAULT_MAX_WAIT_MS) {
        val context = LoggerFactory.getILoggerFactory() as? LoggerContext ?: return
        awaitDrained(context, maxWaitMs)
    }

    fun awaitDrained(context: LoggerContext, maxWaitMs: Long) {
        try {
            val appenders = context.loggerList
                .flatMap { logger -> logger.iteratorForAppenders().asSequence().toList() }
                .filterIsInstance<AsyncAppenderBase<*>>()
                .distinct()
            if (appenders.isEmpty()) {
                return
            }
            val workers = findWorkerThreads(appenders)
            val deadline = System.nanoTime() + TimeUnit.MILLISECONDS.toNanos(maxWaitMs)
            while (!appenders.all { isDrained(it, workers[it.name]) } && System.nanoTime() < deadline) {
                Thread.sleep(POLL_INTERVAL_MS)
            }
        } catch (ignored: InterruptedException) {
            Thread.currentThread().interrupt()
        } catch (ignored: Throwable) {
            // 退出路径上绝不能因日志排空失败而抛异常
        }
    }

    private fun findWorkerThreads(appenders: List<AsyncAppenderBase<*>>): Map<String, Thread> {
        val names = appenders.associateBy { WORKER_THREAD_PREFIX + it.name }
        return Thread.getAllStackTraces().keys
            .mapNotNull { thread -> names[thread.name]?.let { it.name to thread } }
            .toMap()
    }

    internal fun isDrained(appender: AsyncAppenderBase<*>, worker: Thread?): Boolean {
        if (!appender.isStarted || appender.numberOfElementsInQueue > 0) {
            return !appender.isStarted
        }
        // 找不到 worker 线程（理论上不会发生）时退化为仅判断队列
        if (worker == null || !worker.isAlive) {
            return true
        }
        val blockedOnTake = worker.stackTrace.any { it.methodName == "take" && it.className.endsWith("BlockingQueue") }
        // 消除 TOCTOU：看到 worker 阻塞在 take() 之后，若期间恰好又有新日志入队，需再校验一次队列
        return blockedOnTake && appender.numberOfElementsInQueue == 0
    }
}

/**
 * 在 logback.xml 中通过 `<shutdownHook class="...AsyncLogDrainShutdownHook"/>` 注册的 JVM shutdown hook，
 * 兜底保证 exitProcess 之前已入队的日志（如心跳连续失败退出前的 ERROR）落盘。
 */
class AsyncLogDrainShutdownHook : ShutdownHookBase() {
    var maxWaitMs: Long = AsyncLogDrainer.DEFAULT_MAX_WAIT_MS

    override fun run() {
        val loggerContext = context as? LoggerContext ?: return
        AsyncLogDrainer.awaitDrained(loggerContext, maxWaitMs)
    }
}
