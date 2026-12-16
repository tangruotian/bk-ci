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

import com.fasterxml.jackson.core.type.TypeReference
import com.fasterxml.jackson.databind.JsonNode
import com.fasterxml.jackson.databind.ObjectMapper
import com.tencent.devops.common.api.enums.AgentAction
import com.tencent.devops.common.api.enums.AgentStatus
import com.tencent.devops.common.api.pojo.agent.AgentErrorExitData
import com.tencent.devops.common.api.pojo.agent.AgentPropsInfo
import com.tencent.devops.common.api.pojo.agent.NewHeartbeatInfo
import com.tencent.devops.common.api.pojo.agent.ThirdPartyBuildInfo
import com.tencent.devops.common.api.pojo.agent.ThirdPartyDockerBuildInfo
import com.tencent.devops.common.api.util.HashUtil
import com.tencent.devops.common.api.util.JsonUtil
import com.tencent.devops.common.api.util.SecurityUtil
import com.tencent.devops.common.service.config.CommonConfig
import com.tencent.devops.common.websocket.dispatch.WebSocketDispatcher
import com.tencent.devops.environment.dao.NodeDao
import com.tencent.devops.environment.dao.thirdpartyagent.v2.AgentV2Dao
import com.tencent.devops.environment.model.AgentProps
import com.tencent.devops.environment.pojo.EnvVar
import com.tencent.devops.environment.pojo.enums.AgentTransportMode
import com.tencent.devops.environment.pojo.enums.AgentType
import com.tencent.devops.environment.pojo.enums.NodeStatus
import com.tencent.devops.environment.pojo.thirdpartyagent.ThirdPartyAgentStartInfo
import com.tencent.devops.environment.pojo.v2.AgentV2ConfigPayload
import com.tencent.devops.environment.pojo.v2.AgentV2RegisterReq
import com.tencent.devops.environment.pojo.v2.AgentV2VerifyReq
import com.tencent.devops.environment.pojo.v2.AgentV2VerifyResp
import com.tencent.devops.environment.service.NodeSpecService
import com.tencent.devops.environment.service.NodeWebsocketService
import com.tencent.devops.environment.service.thirdpartyagent.AgentInstallSessionRuntimeService
import com.tencent.devops.environment.service.thirdpartyagent.AgentMetricService
import com.tencent.devops.environment.service.thirdpartyagent.AgentMetricService.Companion.AGENT_TELEGRAF_HEARTBEAT
import com.tencent.devops.environment.service.thirdpartyagent.ImportService
import com.tencent.devops.model.environment.tables.records.TEnvironmentThirdpartyAgentRecord
import org.jooq.DSLContext
import org.jooq.impl.DSL
import org.slf4j.LoggerFactory
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.stereotype.Service

@Service
@Suppress("LongParameterList", "ComplexMethod", "NestedBlockDepth", "ReturnCount")
class AgentV2ControlService @Autowired constructor(
    private val dslContext: DSLContext,
    private val agentV2Dao: AgentV2Dao,
    private val nodeDao: NodeDao,
    private val actionService: AgentV2ActionService,
    private val importService: ImportService,
    private val agentInstallSessionRuntimeService: AgentInstallSessionRuntimeService,
    private val collectorManifestService: V2CollectorManifestService,
    private val heartbeatStore: AgentV2HeartbeatStore,
    private val nodeSpecService: NodeSpecService,
    private val agentMetricService: AgentMetricService,
    private val gatewayClient: AgentGatewayClient,
    private val webSocketDispatcher: WebSocketDispatcher,
    private val nodeWebsocketService: NodeWebsocketService,
    private val commonConfig: CommonConfig,
    private val objectMapper: ObjectMapper
) {
    /**
     * 供网关首次握手校验 secretKey：允许 IMPORT_OK / IMPORT_EXCEPTION / UN_IMPORT / UN_IMPORT_OK，拒绝 DELETE 或密钥不匹配。
     */
    fun verifyAgent(req: AgentV2VerifyReq): AgentV2VerifyResp? {
        if (req.projectId.isBlank() || req.agentId.isBlank() || req.secretKey.isBlank()) {
            return null
        }
        val id = try {
            HashUtil.decodeIdToLong(req.agentId)
        } catch (_: Exception) {
            return null
        }
        val record = agentV2Dao.getAgent(dslContext, id) ?: return null
        if (record.projectId != req.projectId) return null
        val status = AgentStatus.fromStatus(record.status)
        if (status == AgentStatus.DELETE) {
            return null
        }
        val expectedSecret = try {
            SecurityUtil.decrypt(record.secretKey)
        } catch (_: Exception) {
            return null
        }
        if (expectedSecret != req.secretKey) {
            return null
        }
        return AgentV2VerifyResp(
            projectId = record.projectId,
            agentId = req.agentId,
            status = status.name
        )
    }

    /**
     * 供网关 sys.register 原子切换 transport_mode = WS_V2、执行新机自动导入并返回初始配置快照。
     */
    fun registerAgent(req: AgentV2RegisterReq): AgentV2ConfigPayload? {
        val id = try {
            HashUtil.decodeIdToLong(req.agentId)
        } catch (_: Exception) {
            return null
        }
        val record = agentV2Dao.getAgent(dslContext, id) ?: return null
        if (record.projectId != req.projectId) return null
        var status = AgentStatus.fromStatus(record.status)
        if (status == AgentStatus.DELETE) {
            return null
        }

        var becameOnline = false
        if (AgentStatus.isUnImport(status)) {
            status = AgentStatus.UN_IMPORT_OK
            becameOnline = true
        } else if (AgentStatus.isImportException(status)) {
            status = AgentStatus.IMPORT_OK
            becameOnline = true
        }

        if (status == AgentStatus.UN_IMPORT_OK) {
            record.status = status.status
            applyRegistrationMetadata(record, req)
            // 导入依赖 UN_IMPORT_OK 和主机属性，暂不切换调度协议。
            saveAgentWithProps(record)
            try {
                importService.importAgent(
                    userId = record.createdUser,
                    projectId = record.projectId,
                    agentId = req.agentId,
                    masterVersion = req.agentVersion.ifBlank { record.masterVersion }
                )
            } catch (ex: Exception) {
                logger.warn("V2 auto import agent(${req.agentId}) failed: ${ex.message}")
            }
            // 导入锁竞争会返回 false，只认数据库已提交的结果。
            val imported = agentV2Dao.getAgent(dslContext, id) ?: return null
            if (imported.projectId != req.projectId || imported.status == AgentStatus.DELETE.status) return null
            check(imported.status == AgentStatus.IMPORT_OK.status) { "Agent import is incomplete" }
        }

        val startInfo = ThirdPartyAgentStartInfo(
            hostIp = req.agentIp,
            hostname = req.hostname,
            detectOS = req.os,
            version = req.workerVersion.orEmpty(),
            masterVersion = req.agentVersion
        )
        try {
            agentInstallSessionRuntimeService.processAgentStartup(
                projectId = record.projectId,
                agentHashId = req.agentId,
                startInfo = startInfo
            )
        } catch (ex: Exception) {
            logger.warn("V2 processAgentStartup(${req.agentId}) warning: ${ex.message}")
        }

        // 安装会话可覆盖并发配置，必须在会话提交后重新读取。
        val latest = agentV2Dao.getAgent(dslContext, id) ?: return null
        if (latest.projectId != req.projectId || latest.status == AgentStatus.DELETE.status) return null
        if (latest.status == AgentStatus.IMPORT_EXCEPTION.status) latest.status = AgentStatus.IMPORT_OK.status
        applyRegistrationMetadata(latest, req)
        val tasks = registrationTasks(req.runningBuildsJson)
        // 与 V1 心跳一致，本地并发仅初始化后台尚未配置的值，0 表示不限并发。
        if (latest.parallelTaskCount == null) tasks?.parallel?.let { latest.parallelTaskCount = it }
        if (latest.dockerParallelTaskCount == null) tasks?.dockerParallel?.let { latest.dockerParallelTaskCount = it }
        // 同步写入一份兼容的新心跳快照，确保前端详情页立即可见在线信息
        val propsInfo = parseAgentPropsInfo(req.propsJson, req.arch)
        val heartbeat = NewHeartbeatInfo(
            masterVersion = latest.masterVersion ?: "",
            slaveVersion = latest.version ?: "",
            hostName = latest.hostname ?: "",
            agentIp = latest.ip ?: "",
            parallelTaskCount = latest.parallelTaskCount ?: DEFAULT_PARALLEL,
            agentInstallPath = latest.agentInstallPath ?: "",
            startedUser = latest.startedUser ?: "",
            taskList = tasks?.normal.orEmpty(),
            props = propsInfo,
            agentId = id,
            projectId = latest.projectId,
            heartbeatTime = System.currentTimeMillis(),
            dockerParallelTaskCount = latest.dockerParallelTaskCount ?: DEFAULT_PARALLEL,
            dockerTaskList = tasks?.docker.orEmpty(),
            errorExitData = null
        )
        val config = buildConfigPayload(latest)
        if (tasks != null) {
            heartbeatStore.saveNewHeartbeat(latest.projectId, id, heartbeat, tasks.normalCount, tasks.dockerCount)
        } else {
            heartbeatStore.initializeIfAbsent(latest.projectId, id, heartbeat)
        }
        latest.transportMode = AgentTransportMode.WS_V2.name
        if (!saveAgentWithProps(latest)) {
            // 部分数据库连接只返回实际变更行数，值未变时也可能返回 0。
            val current = agentV2Dao.getAgent(dslContext, id) ?: return null
            if (current.projectId != req.projectId || current.status != latest.status ||
                !AgentTransportMode.isV2(current.transportMode)
            ) return null
        }
        // 旧网关可能没有任务快照，此时沿用已有的节点占用。
        if (tasks != null) saveNodeBusy(latest, heartbeat, forceRefresh = becameOnline)
        // 通知类副作用失败不应让已完成的注册变成失败。
        try {
            if (becameOnline) actionService.addAgentAction(latest.projectId, id, AgentAction.ONLINE)
            syncNodeMetadataOnOnline(latest, req.hostname, req.agentIp, req.os, req.agentVersion)
        } catch (ex: Exception) {
            logger.warn("V2 post-registration notification failed for agent ${req.agentId}", ex)
        }
        return config
    }

    private fun applyRegistrationMetadata(record: TEnvironmentThirdpartyAgentRecord, req: AgentV2RegisterReq) {
        if (req.agentIp.isNotBlank()) {
            record.ip = req.agentIp
            record.startRemoteIp = req.agentIp
        }
        if (req.hostname.isNotBlank()) {
            record.hostname = req.hostname
        }
        if (req.os.isNotBlank()) {
            record.detectOs = req.os
        }
        req.workerVersion?.let { record.version = it.take(MAX_VERSION_LEN) }
        if (req.agentVersion.isNotBlank()) {
            record.masterVersion = req.agentVersion
        }
        if (req.installPath.isNotBlank()) {
            record.agentInstallPath = req.installPath
        }
        if (req.startedUser.isNotBlank()) {
            record.startedUser = req.startedUser
        }
        mergePropsJson(record, parseAgentPropsInfo(req.propsJson, req.arch), req.arch, registered = true)
    }

    private data class RegistrationTasks(
        val normal: List<ThirdPartyBuildInfo>,
        val docker: List<ThirdPartyDockerBuildInfo>,
        val parallel: Int?,
        val dockerParallel: Int?,
        val normalCount: Int,
        val dockerCount: Int
    )

    private fun registrationTasks(raw: String?): RegistrationTasks? {
        if (raw.isNullOrBlank()) return null
        return try {
            val snapshot = objectMapper.readTree(raw)
            // Go 的 nil 切片编码为 null，明确表示空闲。缺失或解析失败则保留原心跳。
            val normal = snapshot.get("normalTasks") ?: return null
            val docker = snapshot.get("dockerTasks") ?: return null
            RegistrationTasks(
                if (normal.isNull) emptyList() else decodeTasks(normal),
                if (docker.isNull) emptyList() else decodeTasks(docker),
                snapshot.get("parallelTaskCount")?.takeIf { it.isInt }?.asInt()?.coerceAtLeast(0),
                snapshot.get("dockerParallelTaskCount")?.takeIf { it.isInt }?.asInt()?.coerceAtLeast(0),
                snapshot.path("normalTaskCount").asInt(0),
                snapshot.path("dockerTaskCount").asInt(0)
            )
        } catch (_: Exception) {
            logger.warn("Invalid task snapshot in V2 registration, retaining the previous heartbeat")
            null
        }
    }

    private inline fun <reified T> decodeTasks(node: JsonNode): List<T> {
        require(node.isArray)
        return objectMapper.convertValue(node, object : TypeReference<List<T>>() {})
    }

    fun buildConfigPayload(record: TEnvironmentThirdpartyAgentRecord): AgentV2ConfigPayload {
        val envsMap: Map<String, String> = if (record.agentEnvs.isNullOrBlank()) {
            emptyMap()
        } else {
            try {
                val list: List<EnvVar> = objectMapper.readValue(
                    record.agentEnvs,
                    object : TypeReference<List<EnvVar>>() {}
                )
                list.associate { it.name to it.value }
            } catch (_: Exception) {
                emptyMap()
            }
        }
        val parsedProps = parseStoredProps(record.agentProps)
        val userProps = parsedProps?.userProps.orEmpty()
        val keepLogsHours = (userProps["keepLogsHours"] as? Number)?.toInt()
        val ignoreIps = userProps["ignoreLocalIps"] as? String
        val enablePipe = userProps["enablePipeline"] as? Boolean ?: false

        val config = AgentV2ConfigPayload(
            createMod = record.agentType == AgentType.CREATE.name,
            parallelTaskCount = record.parallelTaskCount ?: DEFAULT_PARALLEL,
            dockerParallelTaskCount = record.dockerParallelTaskCount ?: DEFAULT_PARALLEL,
            envs = envsMap.toSortedMap(),
            gateway = record.gateway,
            fileGateway = record.fileGateway,
            collectorManifestUrl = collectorManifestService.getCollectorManifestUrl(record.gateway),
            language = commonConfig.devopsDefaultLocaleLanguage,
            ignoreLocalIps = ignoreIps,
            keepLogsHours = keepLogsHours,
            enablePipeline = enablePipe
        )
        // 配置使用同一种序列化顺序。只回传摘要，避免每次心跳再拉取完整配置。
        val digest = java.security.MessageDigest.getInstance("SHA-256")
            .digest(objectMapper.writeValueAsBytes(config))
        return config.copy(configHash = java.util.Base64.getUrlEncoder().withoutPadding().encodeToString(digest))
    }

    /**
     * 消费 agent-gateway 投递至 RabbitMQ 的异步生命周期与指标事件。
     */
    fun handleGatewayMqMessage(rawJson: String) {
        val root = try {
            objectMapper.readTree(rawJson)
        } catch (ex: Exception) {
            logger.warn("parse agent v2 mq json failed: ${ex.message}")
            return
        }
        val kind = root.path("kind").asText("")
        val agentHashId = root.path("agentId").asText("")
        val projectId = root.path("projectId").asText("")
        if (kind.isBlank() || agentHashId.isBlank() || projectId.isBlank()) {
            return
        }
        // 以网关入队时间衡量快照年龄，避免消费恢复时把旧数据写成当前心跳。
        if (kind == KIND_AGENT_METRICS &&
            root.path("timestampMs").asLong() < System.currentTimeMillis() - METRICS_MAX_AGE_MS
        ) return
        val id = try {
            HashUtil.decodeIdToLong(agentHashId)
        } catch (_: Exception) {
            return
        }
        val payload = root.path("payload")
        // 上线状态只由同步注册写入。迟到的离线事件需核实当前会话已不存在。
        if (kind == KIND_AGENT_OFFLINE) {
            val current = gatewayClient.onlineBatch(listOf(agentHashId)).states[agentHashId] ?: return
            if (current.state != AgentGatewayClient.STATE_OFFLINE) return
        }
        when (kind) {
            KIND_AGENT_OFFLINE -> handleOfflineEvent(id, projectId, agentHashId)
            KIND_AGENT_METRICS -> handleMetricsEvent(id, projectId, agentHashId, payload)
            KIND_AGENT_STATE -> handleStateReportEvent(id, projectId, root)
        }
    }

    private fun handleOfflineEvent(id: Long, projectId: String, agentHashId: String) {
        val record = agentV2Dao.getAgent(dslContext, id) ?: return
        if (record.projectId != projectId || !AgentTransportMode.isV2(record.transportMode)) {
            return
        }
        markV2AgentOffline(record, agentHashId)
    }

    fun markV2AgentOffline(record: TEnvironmentThirdpartyAgentRecord, agentHashId: String) {
        when (AgentStatus.fromStatus(record.status)) {
            AgentStatus.UN_IMPORT_OK -> agentV2Dao.updateV2Status(
                dslContext, record, AgentStatus.UN_IMPORT_OK, AgentStatus.UN_IMPORT
            )
            AgentStatus.IMPORT_OK -> if (transitionImportedAgent(record, online = false)) {
                logger.info("V2 agent($agentHashId) marked IMPORT_EXCEPTION + OFFLINE")
            }
            else -> return
        }
    }

    fun markV2AgentRecoveredOnline(record: TEnvironmentThirdpartyAgentRecord) {
        if (record.status == AgentStatus.IMPORT_EXCEPTION.status) {
            transitionImportedAgent(record, online = true)
        }
    }

    private fun transitionImportedAgent(record: TEnvironmentThirdpartyAgentRecord, online: Boolean): Boolean {
        val changed = dslContext.transactionResult { configuration ->
            val ctx = DSL.using(configuration)
            val rows = agentV2Dao.updateV2Status(
                ctx, record,
                expected = if (online) AgentStatus.IMPORT_EXCEPTION else AgentStatus.IMPORT_OK,
                target = if (online) AgentStatus.IMPORT_OK else AgentStatus.IMPORT_EXCEPTION
            )
            if (rows == 1 && record.nodeId != null) {
                nodeDao.updateNodeStatus(
                    ctx, setOf(record.nodeId), if (online) NodeStatus.NORMAL else NodeStatus.ABNORMAL
                )
            }
            rows == 1
        }
        if (changed) {
            actionService.addAgentAction(
                record.projectId, record.id, if (online) AgentAction.ONLINE else AgentAction.OFFLINE
            )
        }
        return changed
    }

    private fun handleMetricsEvent(id: Long, projectId: String, agentHashId: String, payload: JsonNode) {
        val record = agentV2Dao.getAgent(dslContext, id) ?: return
        if (record.projectId != projectId || !AgentTransportMode.isV2(record.transportMode) ||
            AgentStatus.fromStatus(record.status) == AgentStatus.DELETE
        ) return
        val agentVer = payload.path("agentVersion").asText(record.masterVersion ?: "")
        val workerVer = payload.path("workerVersion").asText(record.version ?: "")
        val hostName = payload.path("hostName").asText(record.hostname ?: "")
        val agentIp = payload.path("agentIp").asText(record.ip ?: "")
        val pCount = payload.path("parallelTaskCount").asInt(record.parallelTaskCount ?: DEFAULT_PARALLEL)
        val dCount = payload.path("dockerParallelTaskCount")
            .asInt(record.dockerParallelTaskCount ?: DEFAULT_PARALLEL)

        val normalTasks: List<ThirdPartyBuildInfo> = parseJsonList(payload.path("normalTasks"))
        val dockerTasks: List<ThirdPartyDockerBuildInfo> = parseJsonList(payload.path("dockerTasks"))
        val propsRaw = if (payload.hasNonNull("props")) payload.path("props").toString() else null
        val propsInfo = parseAgentPropsInfo(propsRaw, "")
        // 单独更新 JDK、Worker、Docker 初始化文件不会重启 Agent。
        // 使用已有心跳合并变化，保留后台维护的 userProps、source 和退出信息。
        val oldProps = record.agentProps
        val oldWorker = record.version
        val oldAgent = record.masterVersion
        if (propsInfo != null) mergePropsJson(record, propsInfo)
        val addressChanged = (hostName.isNotBlank() && record.hostname != hostName) ||
            (agentIp.isNotBlank() && record.ip != agentIp)
        if (hostName.isNotBlank()) record.hostname = hostName
        if (agentIp.isNotBlank()) record.ip = agentIp
        if (payload.hasNonNull("workerVersion")) record.version = workerVer.take(MAX_VERSION_LEN)
        if (agentVer.isNotBlank()) record.masterVersion = agentVer
        if (record.agentProps != oldProps || record.version != oldWorker ||
            record.masterVersion != oldAgent || addressChanged
        ) {
            agentV2Dao.saveV2Report(dslContext, record, exit = false)
            if (addressChanged) {
                syncNodeMetadataOnOnline(record, hostName, agentIp, "", "", markOnline = false)
            }
        }

        // 旧端未实现摘要回传时不反复下发。新端仅在已应用值落后时补推最新配置。
        if (payload.has("appliedConfigHash") && gatewayClient.isConfigured()) {
            val cfg = buildConfigPayload(record)
            if (payload.path("appliedConfigHash").asText() != cfg.configHash) {
                gatewayClient.pushBatch(
                    listOf(AgentGatewayClient.GatewayPushItem(record.projectId, agentHashId, "sys.config_update", cfg))
                )
            }
        }

        val hb = NewHeartbeatInfo(
            masterVersion = agentVer,
            slaveVersion = workerVer,
            hostName = hostName,
            agentIp = agentIp,
            parallelTaskCount = pCount,
            agentInstallPath = record.agentInstallPath ?: "",
            startedUser = record.startedUser ?: "",
            taskList = normalTasks,
            props = propsInfo,
            agentId = id,
            projectId = record.projectId,
            heartbeatTime = System.currentTimeMillis(),
            dockerParallelTaskCount = dCount,
            dockerTaskList = dockerTasks,
            errorExitData = null
        )
        heartbeatStore.saveNewHeartbeat(
            record.projectId, id, hb, payload.path("normalTaskCount").asInt(0), payload.path("dockerTaskCount").asInt(0)
        )

        saveNodeBusy(record, hb)
        val nodeRecord = record.nodeId?.let { nodeDao.get(dslContext, record.projectId, it) }
        if (nodeRecord != null) {
            val fields = mapOf<String, Any>(
                "parallelTaskCount" to (record.parallelTaskCount ?: pCount),
                "dockerParallelTaskCount" to (record.dockerParallelTaskCount ?: dCount),
                "busyTaskSize" to hb.busyTaskSize,
                "dockerBusyTaskSize" to hb.dockerBusyTaskSize
            )
            val tags = mapOf(
                "agentId" to agentHashId,
                "projectId" to record.projectId,
                "nodeId" to (nodeRecord.nodeHashId ?: HashUtil.encodeLongId(nodeRecord.nodeId)),
                "displayName" to (nodeRecord.displayName ?: ""),
                "agentIp" to agentIp
            )
            agentMetricService.reportAgentMetrics(
                fields = fields,
                name = AGENT_TELEGRAF_HEARTBEAT,
                tags = tags,
                timestamp = hb.heartbeatTime
            )
        }
    }

    private fun saveNodeBusy(
        record: TEnvironmentThirdpartyAgentRecord,
        heartbeat: NewHeartbeatInfo,
        forceRefresh: Boolean = false
    ) {
        nodeSpecService.saveBusyIfChanged(
            projectId = record.projectId,
            nodeId = record.nodeId ?: return,
            agentId = record.id,
            busyTaskSize = heartbeat.busyTaskSize,
            dockerBusyTaskSize = heartbeat.dockerBusyTaskSize,
            forceRefresh = forceRefresh
        )
    }

    private fun handleStateReportEvent(id: Long, projectId: String, event: JsonNode) {
        val payload = event.path("payload")
        // 构建启动失败由原完工链路处理，不为未消费的状态事件查机。
        if (payload.path("eventType").asText("") != "exit_error" || !payload.hasNonNull("body")) return
        val exitErr = try {
            objectMapper.treeToValue(payload.path("body"), AgentErrorExitData::class.java)
        } catch (_: Exception) {
            return
        } ?: return
        // 仅退出事件核对会话。已离线、路由未知或旧消息缺少会话时仍保留退出原因。
        val sessionId = event.path("sessionId").asText("")
        if (sessionId.isNotBlank()) {
            val agentId = event.path("agentId").asText()
            val current = gatewayClient.onlineBatch(listOf(agentId)).states[agentId]
            if (current?.state == AgentGatewayClient.STATE_ONLINE &&
                !current.sessionId.isNullOrBlank() && current.sessionId != sessionId
            ) return
        }
        val record = agentV2Dao.getAgent(dslContext, id) ?: return
        if (record.projectId != projectId || !AgentTransportMode.isV2(record.transportMode) ||
            record.status == AgentStatus.DELETE.status
        ) return
        mergePropsJson(record, null, exitError = exitErr)
        agentV2Dao.saveV2Report(dslContext, record, exit = true)
    }

    private fun syncNodeMetadataOnOnline(
        record: TEnvironmentThirdpartyAgentRecord,
        hostname: String,
        agentIp: String,
        detectOs: String,
        masterVersion: String,
        markOnline: Boolean = true
    ) {
        val nodeId = record.nodeId ?: return
        val nodeRecord = nodeDao.get(dslContext, record.projectId, nodeId) ?: return
        if (nodeRecord.nodeStatus == NodeStatus.DELETED.name) return
        var changed = false
        if (markOnline && nodeRecord.nodeStatus != NodeStatus.NORMAL.name) {
            nodeRecord.nodeStatus = NodeStatus.NORMAL.name
            changed = true
        }
        if (detectOs.isNotBlank() && !nodeRecord.osName.equals(detectOs, ignoreCase = true)) {
            nodeRecord.osName = detectOs.lowercase()
            changed = true
        }
        if (agentIp.isNotBlank() && nodeRecord.nodeIp != agentIp) {
            nodeRecord.nodeIp = agentIp
            changed = true
        }
        if (hostname.isNotBlank() && nodeRecord.nodeName != hostname) {
            nodeRecord.nodeName = hostname
            changed = true
        }
        if (masterVersion.isNotBlank() && nodeRecord.agentVersion != masterVersion) {
            nodeRecord.agentVersion = masterVersion
            changed = true
        }
        if (changed) {
            nodeDao.saveActiveNode(dslContext, nodeRecord)
            webSocketDispatcher.dispatch(
                nodeWebsocketService.buildDetailMessage(
                    record.projectId, nodeRecord.lastModifyUser ?: nodeRecord.createdUser
                )
            )
        }
    }

    // 与 V1 心跳一致，创作型 Agent 上报属性时保留数据库中并发更新的节点来源。
    private fun saveAgentWithProps(record: TEnvironmentThirdpartyAgentRecord): Boolean {
        return agentV2Dao.saveActiveAgent(
            dslContext, record, preserveSource = record.agentType == AgentType.CREATE.name
        )
    }

    private fun mergePropsJson(
        record: TEnvironmentThirdpartyAgentRecord,
        info: AgentPropsInfo?,
        archFallback: String = "",
        exitError: AgentErrorExitData? = null,
        registered: Boolean = false
    ) {
        val oldProps = parseStoredProps(record.agentProps)
        if (info == null && exitError == null && (!registered || oldProps?.exitError == null)) {
            return
        }
        val merged = AgentProps(
            arch = info?.arch?.ifBlank { oldProps?.arch ?: archFallback } ?: (oldProps?.arch ?: archFallback),
            jdkVersion = info?.jdkVersion ?: oldProps?.jdkVersion.orEmpty(),
            userProps = oldProps?.userProps,
            dockerInitFileInfo = info?.dockerInitFileInfo ?: oldProps?.dockerInitFileInfo,
            // 指标可能比退出事件更晚到达。只有新注册才确认 Agent 已重新启动或连上。
            exitError = if (registered) null else exitError ?: oldProps?.exitError,
            osVersion = info?.osVersion ?: oldProps?.osVersion,
            source = oldProps?.source
        )
        // CREATE 的 JSON_SET 会重排字段和空白。属性未变时保留数据库原文，避免每次 metrics 写库。
        if (merged != oldProps) record.agentProps = JsonUtil.toJson(merged, false)
    }

    private fun parseStoredProps(raw: String?): AgentProps? {
        if (raw.isNullOrBlank()) {
            return null
        }
        return try {
            JsonUtil.to(raw, AgentProps::class.java)
        } catch (_: Exception) {
            null
        }
    }

    private fun parseAgentPropsInfo(raw: String?, archFallback: String): AgentPropsInfo? {
        if (raw.isNullOrBlank()) {
            return if (archFallback.isNotBlank()) {
                AgentPropsInfo(arch = archFallback, jdkVersion = null, dockerInitFileInfo = null, osVersion = null)
            } else {
                null
            }
        }
        return try {
            JsonUtil.to(raw, AgentPropsInfo::class.java)
        } catch (_: Exception) {
            null
        }
    }

    private inline fun <reified T> parseJsonList(node: JsonNode): List<T> {
        if (!node.isArray || node.isEmpty) {
            return emptyList()
        }
        return try {
            decodeTasks<T>(node)
        } catch (_: Exception) {
            emptyList()
        }
    }

    companion object {
        private val logger = LoggerFactory.getLogger(AgentV2ControlService::class.java)
        private const val KIND_AGENT_OFFLINE = "AGENT_OFFLINE"
        private const val KIND_AGENT_METRICS = "AGENT_METRICS_REPORT"
        private const val KIND_AGENT_STATE = "AGENT_STATE_REPORT"
        private const val METRICS_MAX_AGE_MS = 5 * 60 * 1000L
        private const val MAX_VERSION_LEN = 128
        private const val DEFAULT_PARALLEL = 4
    }
}
