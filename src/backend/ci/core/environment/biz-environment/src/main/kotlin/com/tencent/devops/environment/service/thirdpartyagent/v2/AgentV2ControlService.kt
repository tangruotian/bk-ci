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
import com.tencent.devops.environment.dao.thirdpartyagent.ThirdPartyAgentDao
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
import com.tencent.devops.environment.service.NodeWebsocketService
import com.tencent.devops.environment.service.slave.SlaveGatewayService
import com.tencent.devops.environment.service.thirdpartyagent.AgentInstallSessionRuntimeService
import com.tencent.devops.environment.service.thirdpartyagent.AgentMetricService
import com.tencent.devops.environment.service.thirdpartyagent.AgentMetricService.Companion.AGENT_TELEGRAF_HEARTBEAT
import com.tencent.devops.environment.service.thirdpartyagent.ImportService
import com.tencent.devops.environment.service.thirdpartyagent.ThirdPartAgentService
import com.tencent.devops.environment.utils.ThirdPartyAgentHeartbeatUtils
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
    private val thirdPartyAgentDao: ThirdPartyAgentDao,
    private val nodeDao: NodeDao,
    private val thirdPartAgentService: ThirdPartAgentService,
    private val importService: ImportService,
    private val agentInstallSessionRuntimeService: AgentInstallSessionRuntimeService,
    private val slaveGatewayService: SlaveGatewayService,
    private val thirdPartyAgentHeartbeatUtils: ThirdPartyAgentHeartbeatUtils,
    private val agentMetricService: AgentMetricService,
    private val upgradeAttemptTracker: AgentUpgradeAttemptTracker,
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
        val record = thirdPartyAgentDao.getAgent(dslContext, id) ?: return null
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
        val record = thirdPartyAgentDao.getAgent(dslContext, id) ?: return null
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

        record.transportMode = AgentTransportMode.WS_V2.name
        record.status = status.status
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
        if (req.workerVersion.isNotBlank()) {
            record.version = req.workerVersion.take(MAX_VERSION_LEN)
        }
        if (req.agentVersion.isNotBlank()) {
            record.masterVersion = req.agentVersion
        }
        if (req.installPath.isNotBlank()) {
            record.agentInstallPath = req.installPath
        }
        if (req.startedUser.isNotBlank()) {
            record.startedUser = req.startedUser
        }
        mergePropsJson(record, req.propsJson, req.arch, null)
        saveAgentWithProps(record)

        if (becameOnline) {
            thirdPartAgentService.addAgentAction(record.projectId, id, AgentAction.ONLINE)
        }

        if (status == AgentStatus.UN_IMPORT_OK) {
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
        }

        val startInfo = ThirdPartyAgentStartInfo(
            hostIp = req.agentIp,
            hostname = req.hostname,
            detectOS = req.os,
            version = req.workerVersion,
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

        val latest = thirdPartyAgentDao.getAgent(dslContext, id) ?: record
        syncNodeMetadataOnOnline(latest, req.hostname, req.agentIp, req.os, req.agentVersion)
        upgradeAttemptTracker.onVersionReported(req.agentId, latest.masterVersion, latest.version)

        // 同步写入一份兼容的新心跳快照，确保前端详情页立即可见在线信息
        val propsInfo = parseAgentPropsInfo(req.propsJson, req.arch)
        val tasks = registrationTasks(req.runningBuildsJson)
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
        if (tasks != null) {
            thirdPartyAgentHeartbeatUtils.saveNewHeartbeat(latest.projectId, id, heartbeat)
        } else {
            thirdPartyAgentHeartbeatUtils.initializeIfAbsent(latest.projectId, id, heartbeat)
        }
        return buildConfigPayload(latest)
    }

    private data class RegistrationTasks(
        val normal: List<ThirdPartyBuildInfo>,
        val docker: List<ThirdPartyDockerBuildInfo>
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
                if (docker.isNull) emptyList() else decodeTasks(docker)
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
        val enablePipe = userProps["enablePipeline"] as? Boolean

        return AgentV2ConfigPayload(
            createMod = record.agentType == AgentType.CREATE.name,
            parallelTaskCount = record.parallelTaskCount,
            dockerParallelTaskCount = record.dockerParallelTaskCount,
            envs = envsMap,
            gateway = record.gateway,
            fileGateway = record.fileGateway,
            collectorManifestUrl = slaveGatewayService.getCollectorManifestUrl(record.gateway),
            language = commonConfig.devopsDefaultLocaleLanguage,
            ignoreLocalIps = ignoreIps,
            keepLogsHours = keepLogsHours,
            enablePipeline = enablePipe
        )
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
        if (kind.isBlank() || agentHashId.isBlank()) {
            return
        }
        val id = try {
            HashUtil.decodeIdToLong(agentHashId)
        } catch (_: Exception) {
            return
        }
        val payload = root.path("payload")
        // 仅网关确认同步注册成功时跳过上线补偿。旧网关和降级注册仍须校验会话。
        if (kind == KIND_AGENT_ONLINE && payload.path("registrationApplied").asBoolean(false)) return
        // MQ 恢复后的迟到事件不能覆盖当前连接或已回退的 V1 节点。
        if (kind == KIND_AGENT_ONLINE || kind == KIND_AGENT_OFFLINE) {
            val current = gatewayClient.onlineBatch(listOf(agentHashId)).states[agentHashId] ?: return
            if (kind == KIND_AGENT_OFFLINE && current.state != AgentGatewayClient.STATE_OFFLINE) return
            if (kind == KIND_AGENT_ONLINE && (current.state != AgentGatewayClient.STATE_ONLINE ||
                current.sessionId != root.path("sessionId").asText())
            ) return
        }
        when (kind) {
            KIND_AGENT_ONLINE -> handleOnlineEvent(id, agentHashId, payload)
            KIND_AGENT_OFFLINE -> handleOfflineEvent(id, agentHashId)
            KIND_AGENT_METRICS -> handleMetricsEvent(id, agentHashId, payload)
            KIND_AGENT_STATE -> handleStateReportEvent(id, agentHashId, payload)
        }
    }

    private fun handleOnlineEvent(id: Long, agentHashId: String, payload: JsonNode) {
        val record = thirdPartyAgentDao.getAgent(dslContext, id) ?: return
        val status = AgentStatus.fromStatus(record.status)
        if (status == AgentStatus.DELETE) {
            return
        }
        var markedOnline = false
        var nextStatus = status
        if (AgentStatus.isImportException(status)) {
            nextStatus = AgentStatus.IMPORT_OK
            markedOnline = true
        } else if (AgentStatus.isUnImport(status)) {
            nextStatus = AgentStatus.UN_IMPORT_OK
            markedOnline = true
        }
        record.transportMode = AgentTransportMode.WS_V2.name
        record.status = nextStatus.status
        val agentVer = payload.path("agentVersion").asText("")
        val workerVer = payload.path("workerVersion").asText("")
        val hostname = payload.path("hostname").asText("")
        val agentIp = payload.path("agentIp").asText("")
        val os = payload.path("os").asText("")
        if (agentVer.isNotBlank()) {
            record.masterVersion = agentVer
        }
        if (workerVer.isNotBlank()) {
            record.version = workerVer.take(MAX_VERSION_LEN)
        }
        if (hostname.isNotBlank()) {
            record.hostname = hostname
        }
        if (agentIp.isNotBlank()) {
            record.ip = agentIp
            record.startRemoteIp = agentIp
        }
        thirdPartyAgentDao.saveAgent(dslContext, record)
        if (markedOnline) {
            thirdPartAgentService.addAgentAction(record.projectId, id, AgentAction.ONLINE)
        }
        if (nextStatus == AgentStatus.UN_IMPORT_OK) {
            try {
                importService.importAgent(
                    userId = record.createdUser,
                    projectId = record.projectId,
                    agentId = agentHashId,
                    masterVersion = agentVer.ifBlank { record.masterVersion }
                )
            } catch (ex: Exception) {
                logger.warn("V2 MQ auto import($agentHashId) warning: ${ex.message}")
            }
        }
        val latest = thirdPartyAgentDao.getAgent(dslContext, id) ?: record
        syncNodeMetadataOnOnline(latest, hostname, agentIp, os, agentVer)
        upgradeAttemptTracker.onVersionReported(agentHashId, latest.masterVersion, latest.version)
    }

    private fun handleOfflineEvent(id: Long, agentHashId: String) {
        val record = thirdPartyAgentDao.getAgent(dslContext, id) ?: return
        if (!AgentTransportMode.isV2(record.transportMode)) {
            return
        }
        markV2AgentOffline(record, agentHashId)
    }

    fun markV2AgentOffline(record: TEnvironmentThirdpartyAgentRecord, agentHashId: String) {
        when (AgentStatus.fromStatus(record.status)) {
            AgentStatus.UN_IMPORT_OK -> thirdPartyAgentDao.updateV2Status(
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
            val rows = thirdPartyAgentDao.updateV2Status(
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
            thirdPartAgentService.addAgentAction(
                record.projectId, record.id, if (online) AgentAction.ONLINE else AgentAction.OFFLINE
            )
        }
        return changed
    }

    private fun handleMetricsEvent(id: Long, agentHashId: String, payload: JsonNode) {
        val record = thirdPartyAgentDao.getAgent(dslContext, id) ?: return
        if (!AgentTransportMode.isV2(record.transportMode) ||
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
        if (workerVer.isNotBlank() && workerVer.take(MAX_VERSION_LEN) != record.version) {
            record.version = workerVer.take(MAX_VERSION_LEN)
            thirdPartyAgentDao.saveAgent(dslContext, record)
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
        thirdPartyAgentHeartbeatUtils.saveNewHeartbeat(record.projectId, id, hb)
        upgradeAttemptTracker.onVersionReported(agentHashId, agentVer, workerVer)

        val nodeRecord = record.nodeId?.let { nodeDao.get(dslContext, record.projectId, it) }
        if (nodeRecord != null) {
            val fields = mapOf<String, Any>(
                "parallelTaskCount" to (record.parallelTaskCount ?: pCount),
                "dockerParallelTaskCount" to (record.dockerParallelTaskCount ?: dCount),
                "busyTaskSize" to normalTasks.size,
                "dockerBusyTaskSize" to dockerTasks.size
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

    private fun handleStateReportEvent(id: Long, agentHashId: String, payload: JsonNode) {
        val record = thirdPartyAgentDao.getAgent(dslContext, id) ?: return
        val eventType = payload.path("eventType").asText("")
        val agentVer = payload.path("agentVersion").asText("")
        if (agentVer.isNotBlank()) {
            upgradeAttemptTracker.onVersionReported(agentHashId, agentVer, record.version)
        }
        if (eventType == "exit_error" && payload.hasNonNull("body")) {
            val exitErr = try {
                objectMapper.treeToValue(payload.path("body"), AgentErrorExitData::class.java)
            } catch (_: Exception) {
                null
            }
            if (exitErr != null) {
                mergePropsJson(record, null, "", exitErr)
                saveAgentWithProps(record)
            }
        }
    }

    private fun syncNodeMetadataOnOnline(
        record: TEnvironmentThirdpartyAgentRecord,
        hostname: String,
        agentIp: String,
        detectOs: String,
        masterVersion: String
    ) {
        val nodeId = record.nodeId ?: return
        val nodeRecord = nodeDao.get(dslContext, record.projectId, nodeId) ?: return
        var changed = false
        if (nodeRecord.nodeStatus != NodeStatus.NORMAL.name) {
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
            nodeDao.saveNode(dslContext, nodeRecord)
            webSocketDispatcher.dispatch(
                nodeWebsocketService.buildDetailMessage(
                    record.projectId, nodeRecord.lastModifyUser ?: nodeRecord.createdUser
                )
            )
        }
    }

    // 与 V1 心跳一致，创作型 Agent 上报属性时保留数据库中并发更新的节点来源。
    private fun saveAgentWithProps(record: TEnvironmentThirdpartyAgentRecord) {
        thirdPartyAgentDao.saveAgent(dslContext, record, preserveSource = record.agentType == AgentType.CREATE.name)
    }

    private fun mergePropsJson(
        record: TEnvironmentThirdpartyAgentRecord,
        propsJson: String?,
        archFallback: String,
        exitError: AgentErrorExitData?
    ) {
        val oldProps = parseStoredProps(record.agentProps)
        val info = parseAgentPropsInfo(propsJson, archFallback)
        if (info == null && exitError == null) {
            return
        }
        val merged = AgentProps(
            arch = info?.arch?.ifBlank { oldProps?.arch ?: archFallback } ?: (oldProps?.arch ?: archFallback),
            jdkVersion = info?.jdkVersion ?: oldProps?.jdkVersion.orEmpty(),
            userProps = oldProps?.userProps,
            dockerInitFileInfo = info?.dockerInitFileInfo ?: oldProps?.dockerInitFileInfo,
            exitError = exitError ?: oldProps?.exitError,
            osVersion = info?.osVersion ?: oldProps?.osVersion,
            source = oldProps?.source
        )
        record.agentProps = JsonUtil.toJson(merged, false)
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
        private const val KIND_AGENT_ONLINE = "AGENT_ONLINE"
        private const val KIND_AGENT_OFFLINE = "AGENT_OFFLINE"
        private const val KIND_AGENT_METRICS = "AGENT_METRICS_REPORT"
        private const val KIND_AGENT_STATE = "AGENT_STATE_REPORT"
        private const val MAX_VERSION_LEN = 128
        private const val DEFAULT_PARALLEL = 4
    }
}
