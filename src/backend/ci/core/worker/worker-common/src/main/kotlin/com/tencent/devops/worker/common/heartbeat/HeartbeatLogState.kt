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

import com.tencent.devops.common.api.exception.RemoteServiceException
import java.net.SocketTimeoutException
import java.time.Instant
import java.time.ZoneId
import java.time.format.DateTimeFormatter
import java.util.concurrent.TimeUnit

/**
 * Worker 心跳状态日志汇总器，对齐 Agent 侧 ask_log 策略：
 * - 首次成功、故障恢复、汇总间隔到期立即输出 INFO；
 * - 窗口内持续正常仅累加计数，避免每 2 秒同步写盘阻塞心跳线程并膨胀日志；
 * - 首次失败、错误类型变化、汇总间隔到期输出 WARN，窗口内重复错误降级为 DEBUG。
 */
internal class HeartbeatLogState(
    private val intervalMs: Long = resolveStatusLogIntervalMs()
) {
    enum class LogLevel { INFO, WARN, DEBUG }

    data class LogEntry(
        val level: LogLevel,
        val message: String
    )

    private var windowStartMs: Long? = null
    private var lastSuccessWallMs: Long? = null
    private var successes: Long = 0L
    private var failures: Long = 0L
    private var failureStartMs: Long? = null
    private var lastFailureLogMs: Long? = null
    private var lastFailureKey: String = ""
    private var consecutiveFailures: Long = 0L
    private var failuresSinceLog: Long = 0L

    fun recordSuccess(nowMs: Long, wallNowMs: Long = nowMs): LogEntry? {
        val currentWindowStart = windowStartMs ?: nowMs.also { windowStartMs = it }
        val first = lastSuccessWallMs == null
        lastSuccessWallMs = wallNowMs
        successes++

        val event = when {
            consecutiveFailures > 0L -> {
                val outage = nowMs - (failureStartMs ?: nowMs)
                "Heartbeat recovered failed_count=$consecutiveFailures outage=${formatDuration(outage)}"
            }
            first ->
                "Heartbeat connected"
            nowMs - currentWindowStart >= intervalMs ->
                "Heartbeat healthy"
            else ->
                return null
        }

        val message = "$event window=${formatDuration(nowMs - currentWindowStart)} " +
            "success=$successes failed=$failures last_success=${formatTimestamp(wallNowMs)}"

        windowStartMs = nowMs
        successes = 0L
        failures = 0L
        failureStartMs = null
        lastFailureLogMs = null
        lastFailureKey = ""
        consecutiveFailures = 0L
        failuresSinceLog = 0L

        return LogEntry(LogLevel.INFO, message)
    }

    fun recordFailure(nowMs: Long, errorKey: String, errorSummary: String): LogEntry {
        if (windowStartMs == null) {
            windowStartMs = nowMs
        }
        if (consecutiveFailures == 0L) {
            failureStartMs = nowMs
        }
        failures++
        consecutiveFailures++
        failuresSinceLog++

        val lastLogMs = lastFailureLogMs
        val shouldWarn = consecutiveFailures == 1L ||
            errorKey != lastFailureKey ||
            lastLogMs == null ||
            nowMs - lastLogMs >= intervalMs

        return if (shouldWarn) {
            val lastSuccessStr = lastSuccessWallMs?.let { formatTimestamp(it) } ?: "never"
            val outage = nowMs - (failureStartMs ?: nowMs)
            val message = "Heartbeat failed: $errorSummary " +
                "consecutive_failures=$consecutiveFailures " +
                "failures_since_last_log=$failuresSinceLog " +
                "duration=${formatDuration(outage)} " +
                "last_success=$lastSuccessStr"
            lastFailureKey = errorKey
            lastFailureLogMs = nowMs
            failuresSinceLog = 0L
            LogEntry(LogLevel.WARN, message)
        } else {
            LogEntry(
                LogLevel.DEBUG,
                "Heartbeat failed: $errorSummary consecutive_failures=$consecutiveFailures"
            )
        }
    }

    companion object {
        const val STATUS_LOG_INTERVAL_ENV = "DEVOPS_AGENT_STATUS_LOG_INTERVAL"
        val DEFAULT_STATUS_LOG_INTERVAL_MS: Long = TimeUnit.MINUTES.toMillis(5)
        private val TIME_FORMATTER: DateTimeFormatter = DateTimeFormatter.ISO_OFFSET_DATE_TIME

        /**
         * 解析 DEVOPS_AGENT_STATUS_LOG_INTERVAL，语义与 Agent 侧 Go 的 time.ParseDuration 保持一致：
         * 支持 ns/us/µs/ms/s/m/h 单位、小数与组合（如 "1m30s"、"1.5h"）；不带单位的数字（"0" 除外）视为非法。
         * 未设置、格式错误、零值或负值均回退到默认值，与 Agent 侧 logs.StatusLogInterval() 一致。
         */
        fun resolveStatusLogIntervalMs(
            rawValue: String? = System.getProperty(STATUS_LOG_INTERVAL_ENV)
                ?: System.getenv(STATUS_LOG_INTERVAL_ENV)
        ): Long {
            val ms = parseGoDurationMs(rawValue?.trim().orEmpty()) ?: return DEFAULT_STATUS_LOG_INTERVAL_MS
            return if (ms > 0L) ms else DEFAULT_STATUS_LOG_INTERVAL_MS
        }

        private val GO_DURATION_UNIT_NANOS = mapOf(
            "ns" to 1.0,
            "us" to 1e3,
            "\u00b5s" to 1e3, // µs (micro sign)
            "\u03bcs" to 1e3, // μs (greek mu)
            "ms" to 1e6,
            "s" to 1e9,
            "m" to 60e9,
            "h" to 3600e9
        )
        private val GO_DURATION_SEGMENT = Regex("(\\d+(?:\\.\\d*)?|\\.\\d+)(ns|us|\u00b5s|\u03bcs|ms|s|m|h)")

        /** 按 Go time.ParseDuration 规则解析为毫秒（向下取整，非零的亚毫秒值取 1ms）；非法返回 null。 */
        internal fun parseGoDurationMs(value: String): Long? {
            if (value.isEmpty()) {
                return null
            }
            var s = value
            var negative = false
            if (s[0] == '-' || s[0] == '+') {
                negative = s[0] == '-'
                s = s.substring(1)
            }
            if (s == "0") {
                return 0L
            }
            if (s.isEmpty()) {
                return null
            }
            var pos = 0
            var totalNanos = 0.0
            while (pos < s.length) {
                val match = GO_DURATION_SEGMENT.find(s, pos)
                if (match == null || match.range.first != pos) {
                    return null
                }
                val number = match.groupValues[1].toDoubleOrNull() ?: return null
                totalNanos += number * GO_DURATION_UNIT_NANOS.getValue(match.groupValues[2])
                pos = match.range.last + 1
            }
            val ms = (totalNanos / 1e6).toLong().let { if (it == 0L && totalNanos > 0.0) 1L else it }
            return if (negative) -ms else ms
        }

        fun classifyError(e: Throwable): String {
            return when (e) {
                is RemoteServiceException -> "remote:${e.httpStatus}:${e.errorCode ?: ""}"
                is SocketTimeoutException -> "timeout:${e.message ?: ""}"
                else -> "${e.javaClass.simpleName}:${e.cause?.javaClass?.simpleName ?: ""}"
            }
        }

        private fun formatDuration(durationMs: Long): String {
            val safeMs = durationMs.coerceAtLeast(0L)
            return when {
                safeMs < 1000L -> "${safeMs}ms"
                safeMs % 1000L == 0L -> "${safeMs / 1000L}s"
                else -> "${safeMs / 1000L}.${String.format("%03d", safeMs % 1000L)}s"
            }
        }

        private fun formatTimestamp(wallMs: Long): String {
            return Instant.ofEpochMilli(wallMs).atZone(ZoneId.systemDefault()).format(TIME_FORMATTER)
        }
    }
}
