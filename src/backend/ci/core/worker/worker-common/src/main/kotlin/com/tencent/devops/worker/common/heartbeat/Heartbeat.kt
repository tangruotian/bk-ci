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

import com.tencent.devops.common.api.constant.HTTP_500
import com.tencent.devops.common.api.exception.RemoteServiceException
import com.tencent.devops.common.pipeline.pojo.JobHeartbeatRequest
import com.tencent.devops.common.pipeline.pojo.progress.BuildTaskProgressDetail
import com.tencent.devops.engine.api.pojo.HeartBeatInfo
import com.tencent.devops.worker.common.logger.LoggerService
import com.tencent.devops.worker.common.service.EngineService
import com.tencent.devops.worker.common.task.TaskExecutorCache
import com.tencent.devops.worker.common.utils.KillBuildProcessTree
import org.slf4j.LoggerFactory
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.Executors
import java.util.concurrent.ScheduledExecutorService
import java.util.concurrent.ThreadFactory
import java.util.concurrent.TimeUnit
import kotlin.system.exitProcess

object Heartbeat {
    private const val EXIT_AFTER_FAILURE = 12 // Worker will exit after 12 fail heart
    internal const val HEARTBEAT_THREAD_NAME = "bkci-worker-heartbeat"
    internal const val TIMEOUT_THREAD_NAME = "bkci-worker-job-timeout"
    private val logger = LoggerFactory.getLogger(Heartbeat::class.java)
    private var heartbeatExecutor: ScheduledExecutorService = newHeartbeatExecutor()
    private var timeoutExecutor: ScheduledExecutorService = newTimeoutExecutor()
    // start()/stop() 在 @Synchronized 内写，心跳/超时线程无锁读；stop() 后允许再次 start()，
    // 需要 volatile 保证跨线程可见性（不能依赖任务提交时的 happens-before）。
    @Volatile
    private var running = false
    private val task2ProgressRate = ConcurrentHashMap<String, Double>()
    private val task2ProgressDetail = ConcurrentHashMap<String, BuildTaskProgressDetail>()

    internal fun newHeartbeatThreadFactory(): ThreadFactory = ThreadFactory { runnable ->
        Thread(runnable, HEARTBEAT_THREAD_NAME).apply {
            isDaemon = true
            priority = Thread.MAX_PRIORITY
        }
    }

    private fun newHeartbeatExecutor(): ScheduledExecutorService =
        Executors.newSingleThreadScheduledExecutor(newHeartbeatThreadFactory())

    private fun newTimeoutExecutor(): ScheduledExecutorService =
        Executors.newSingleThreadScheduledExecutor { runnable ->
            Thread(runnable, TIMEOUT_THREAD_NAME).apply {
                isDaemon = true
                priority = Thread.NORM_PRIORITY
            }
        }

    @Synchronized
    fun start(jobTimeoutMills: Long = TimeUnit.MINUTES.toMillis(900), executeCount: Int = 1) {
        if (running) {
            logger.warn("The heartbeat task already started")
            return
        }
        if (heartbeatExecutor.isShutdown) {
            heartbeatExecutor = newHeartbeatExecutor()
        }
        if (timeoutExecutor.isShutdown) {
            timeoutExecutor = newTimeoutExecutor()
        }
        // 每次 start 使用独立的局部状态并由闭包捕获：stop 后仍在执行的旧任务不会与新任务共享同一个
        // （非线程安全的）HeartbeatLogState。
        val logState = HeartbeatLogState()
        var failCnt = 0
        heartbeatExecutor.scheduleWithFixedDelay({
            if (running) {
                try {
                    val heartBeatInfo = EngineService.heartbeat(
                        executeCount = executeCount,
                        // 序列化前拷贝快照，避免与任务线程并发写冲突
                        jobHeartbeatRequest = JobHeartbeatRequest(
                            task2ProgressRate = HashMap(task2ProgressRate),
                            task2ProgressDetail = HashMap(task2ProgressDetail)
                        )
                    )
                    logState.recordSuccess(
                        nowMs = System.nanoTime() / 1_000_000L,
                        wallNowMs = System.currentTimeMillis()
                    )?.let { entry ->
                        logger.info(entry.message)
                    }
                    val cancelTaskIds = heartBeatInfo.cancelTaskIds
                    if (!cancelTaskIds.isNullOrEmpty()) {
                        // 启动线程杀掉取消任务对应的进程
                        Thread(KillCancelTaskProcessRunnable(heartBeatInfo)).start()
                    }
                    failCnt = 0
                } catch (e: Exception) {
                    val entry = logState.recordFailure(
                        nowMs = System.nanoTime() / 1_000_000L,
                        errorKey = HeartbeatLogState.classifyError(e),
                        errorSummary = e.message ?: e.javaClass.simpleName
                    )
                    when (entry.level) {
                        HeartbeatLogState.LogLevel.WARN -> logger.warn(entry.message, e)
                        HeartbeatLogState.LogLevel.DEBUG -> logger.debug(entry.message, e)
                        HeartbeatLogState.LogLevel.INFO -> logger.info(entry.message)
                    }
                    if (e is RemoteServiceException) {
                        handleRemoteServiceException(e)
                    }
                    failCnt++
                    if (failCnt >= EXIT_AFTER_FAILURE) {
                        logger.error("Heartbeat has been failed for $failCnt times, worker exit")
                        LoggerService.archiveLogFiles()
                        exitProcess(-1)
                    }
                }
            }
        }, 10, 2, TimeUnit.SECONDS)

        /*
            #2043 由worker-agent.jar 运行时进行自监控，当达到Job超时时，自行上报错误信息并结束构建
         */
        timeoutExecutor.scheduleWithFixedDelay({
            if (running) {
                LoggerService.addErrorLine("Job timout: ${TimeUnit.MILLISECONDS.toMinutes(jobTimeoutMills)}min")
                EngineService.timeout()
                LoggerService.archiveLogFiles()
                exitProcess(99)
            }
        }, jobTimeoutMills, jobTimeoutMills, TimeUnit.MILLISECONDS)
        running = true
    }

    private fun handleRemoteServiceException(ignored: RemoteServiceException) {

        if (ignored.httpStatus != HTTP_500 && ignored.responseContent.isNullOrBlank()) {
            return
        }
        // 流水线构建结束则正常结束进程，不再重试
        if (ignored.errorCode == 2101182) {
            logger.error("build end, worker exit")
            LoggerService.archiveLogFiles()
            exitProcess(0)
        }
    }

    fun recordTaskProgressRate(
        taskId: String,
        progressRate: Double
    ) {
        task2ProgressRate[taskId] = progressRate
        // 回退到纯数字进度时，清掉此前的结构化明细，避免心跳把旧明细一并上报后服务端优先用旧明细覆盖新数字
        task2ProgressDetail.remove(taskId)
    }

    fun recordTaskProgressDetail(
        taskId: String,
        progressDetail: BuildTaskProgressDetail
    ) {
        task2ProgressRate[taskId] = progressDetail.progress.value
        task2ProgressDetail[taskId] = progressDetail
    }

    /**
     * 任务结束后清理其进度缓存，避免已完成任务的进度被心跳反复上报，并防止 Map 无限增长
     */
    fun clearTaskProgress(taskId: String) {
        task2ProgressRate.remove(taskId)
        task2ProgressDetail.remove(taskId)
    }

    private class KillCancelTaskProcessRunnable(
        private val heartBeatInfo: HeartBeatInfo
    ) : Runnable {
        override fun run() {
            val buildId = heartBeatInfo.buildId
            logger.info("Heartbeat cancel build:$buildId,heartBeatInfo:$heartBeatInfo")
            val cancelTaskIds = heartBeatInfo.cancelTaskIds
            KillBuildProcessTree.killProcessTree(
                projectId = heartBeatInfo.projectId,
                buildId = buildId,
                vmSeqId = heartBeatInfo.vmSeqId,
                taskIds = cancelTaskIds,
                forceFlag = true
            )
            if (!cancelTaskIds.isNullOrEmpty()) {
                val taskExecutorMap = TaskExecutorCache.getAllPresent(cancelTaskIds)
                taskExecutorMap?.forEach { taskId, executor ->
                    logger.info("Heartbeat taskId[$taskId] executor shutdownNow")
                    executor.shutdownNow()
                    TaskExecutorCache.invalidate(taskId)
                }
            }
        }
    }

    @Synchronized
    fun stop() {
        running = false
        heartbeatExecutor.shutdown()
        timeoutExecutor.shutdown()
    }
}
