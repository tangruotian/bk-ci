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

import com.fasterxml.jackson.databind.JsonNode
import com.fasterxml.jackson.databind.ObjectMapper
import com.tencent.devops.common.api.util.OkhttpUtils
import com.tencent.devops.common.client.ClientTokenService
import java.util.UUID
import okhttp3.MediaType.Companion.toMediaTypeOrNull
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import org.slf4j.LoggerFactory
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.beans.factory.annotation.Value
import org.springframework.stereotype.Component

/**
 * 调用 Go agent-gateway `/internal/v1` 控制面接口的 HTTP 客户端。
 */
@Component
class AgentGatewayClient @Autowired constructor(
    private val objectMapper: ObjectMapper,
    private val clientTokenService: ClientTokenService
) {
    @Value("\${agent.v2.gateway.url:}")
    private val gatewayBaseUrl: String = ""

    @Value("\${agent.v2.gateway.environment-token:\${agent.v2.gateway.service-token:}}")
    private val customServiceToken: String = ""

    fun isConfigured(): Boolean = gatewayBaseUrl.isNotBlank() && customServiceToken.isNotBlank()

    fun invoke(
        projectId: String,
        agentId: String,
        method: String,
        paramsObj: Any?,
        timeoutMs: Long = 10000L,
        operator: String? = null
    ): GatewayInvokeResp {
        if (!isConfigured()) {
            return GatewayInvokeResp(code = CODE_UNAVAILABLE, errorMsg = "gateway not configured", notSent = true)
        }
        val url = "${gatewayBaseUrl.trimEnd('/')}/internal/v1/agents/$projectId/$agentId/invoke"
        val bodyMap = mutableMapOf<String, Any?>(
            "method" to method,
            "timeoutMs" to timeoutMs,
            "traceId" to UUID.randomUUID().toString(),
            "caller" to CALLER_NAME
        )
        if (paramsObj != null) {
            bodyMap["params"] = paramsObj
        }
        if (!operator.isNullOrBlank()) {
            bodyMap["operator"] = operator
        }
        val req = try {
            buildPostRequest(url, objectMapper.writeValueAsString(bodyMap))
        } catch (ex: Exception) {
            return GatewayInvokeResp(code = CODE_UNAVAILABLE, errorMsg = "invalid gateway request", notSent = true)
        }
        return try {
            OkhttpUtils.doHttp(req).use { resp ->
                if (!resp.isSuccessful) {
                    return GatewayInvokeResp(
                        code = CODE_UNAVAILABLE,
                        errorMsg = "gateway http status ${resp.code}",
                        notSent = resp.code in setOf(400, 401, 403, 404, 405, 413, 415, 422)
                    )
                }
                val raw = resp.body?.string().orEmpty()
                decodeInvokeResponse(raw)
            }
        } catch (ex: Exception) {
            logger.warn("invoke agent-gateway failed|agentId=$agentId|method=$method|err=${ex.message}")
            GatewayInvokeResp(
                code = CODE_UNAVAILABLE, errorMsg = ex.message ?: "invoke failed",
                notSent = ex is java.net.UnknownHostException || ex is java.net.ConnectException ||
                    ex is java.net.NoRouteToHostException
            )
        }
    }

    fun pushBatch(items: List<GatewayPushItem>): List<GatewayPushResult> {
        if (!isConfigured() || items.isEmpty()) {
            return emptyList()
        }
        val url = "${gatewayBaseUrl.trimEnd('/')}/internal/v1/agents/push:batch"
        val jsonBody = objectMapper.writeValueAsString(
            mapOf(
                "caller" to CALLER_NAME,
                "items" to items
            )
        )
        val req = buildPostRequest(url, jsonBody)
        return try {
            OkhttpUtils.doHttp(req).use { resp ->
                if (!resp.isSuccessful) {
                    logger.warn("push:batch failed with status=${resp.code}")
                    return emptyList()
                }
                val raw = resp.body?.string().orEmpty()
                val parsed = objectMapper.readValue(raw, GatewayPushBatchResp::class.java)
                parsed.results.orEmpty()
            }
        } catch (ex: Exception) {
            logger.warn("push:batch to agent-gateway error: ${ex.message}")
            emptyList()
        }
    }

    fun onlineBatch(agentIds: Collection<String>): GatewayOnlineBatchResp {
        if (!isConfigured()) {
            return GatewayOnlineBatchResp(degraded = true, states = emptyMap())
        }
        if (agentIds.isEmpty()) {
            return GatewayOnlineBatchResp(degraded = false, states = emptyMap())
        }
        val url = "${gatewayBaseUrl.trimEnd('/')}/internal/v1/agents/online:batch"
        val jsonBody = objectMapper.writeValueAsString(mapOf("agentIds" to agentIds.toList()))
        val req = buildPostRequest(url, jsonBody)
        return try {
            OkhttpUtils.doHttp(req).use { resp ->
                if (!resp.isSuccessful) {
                    logger.warn("online:batch failed with status=${resp.code}, treat as degraded")
                    return GatewayOnlineBatchResp(degraded = true, states = emptyMap())
                }
                val raw = resp.body?.string().orEmpty()
                objectMapper.readValue(raw, GatewayOnlineBatchResp::class.java)
            }
        } catch (ex: Exception) {
            logger.warn("online:batch network error, skip offline mark: ${ex.message}")
            GatewayOnlineBatchResp(degraded = true, states = emptyMap())
        }
    }

    fun revokeAgent(agentId: String, reason: String) {
        if (!isConfigured()) {
            return
        }
        val url = "${gatewayBaseUrl.trimEnd('/')}/internal/v1/admin/revoke"
        val jsonBody = objectMapper.writeValueAsString(mapOf("agentId" to agentId, "reason" to reason))
        val req = buildPostRequest(url, jsonBody)
        try {
            OkhttpUtils.doHttp(req).use { resp ->
                if (!resp.isSuccessful) {
                    logger.warn("revokeAgent($agentId) returned status=${resp.code}")
                }
            }
        } catch (ex: Exception) {
            logger.warn("revokeAgent($agentId) failed: ${ex.message}")
        }
    }

    private fun buildPostRequest(url: String, jsonBody: String): Request {
        val token = customServiceToken
        val builder = Request.Builder()
            .url(url)
            .post(jsonBody.toRequestBody(JSON_MEDIA_TYPE))
        if (token.isNotBlank()) {
            builder.header(HEADER_SERVICE_TOKEN, token)
            if (gatewayBaseUrl.trimEnd('/').endsWith("/agent-gateway")) {
                builder.header(HEADER_SERVICE_TOKEN, clientTokenService.getSystemToken())
                builder.header("X-BKCI-AGW-TOKEN", token)
            }
        }
        return builder.build()
    }

    // 代理返回的空对象、null 或非整数 code 都无法证实请求结果。
    internal fun decodeInvokeResponse(raw: String): GatewayInvokeResp {
        val tree = objectMapper.readTree(raw)
        val code = tree?.path("code")
        if (code == null || !code.isIntegralNumber || !code.canConvertToInt()) {
            return GatewayInvokeResp(code = CODE_UNAVAILABLE, errorMsg = "invalid gateway response")
        }
        return objectMapper.treeToValue(tree, GatewayInvokeResp::class.java)
    }

    data class GatewayInvokeResp(
        val code: Int = 0,
        val errorMsg: String? = null,
        val data: JsonNode? = null,
        val truncated: Boolean = false,
        val costMs: Long = 0L,
        val notSent: Boolean = false
    ) {
        fun definitelyRejected(): Boolean = notSent || code in setOf(1001, 1002, 1004, 1005, 1009, 1010)
    }

    data class GatewayPushItem(
        val projectId: String,
        val agentId: String,
        val method: String,
        val params: Any? = null,
        val traceId: String = UUID.randomUUID().toString()
    )

    data class GatewayPushResult(
        val agentId: String = "",
        val status: String = "",
        val code: Int = 0,
        val message: String? = null
    )

    data class GatewayPushBatchResp(
        val results: List<GatewayPushResult>? = null
    )

    data class GatewayOnlineItem(
        val state: String = STATE_UNKNOWN,
        val sessionId: String? = null,
        val transport: String? = null,
        val connectedAt: Long = 0L
    )

    data class GatewayOnlineBatchResp(
        val degraded: Boolean = false,
        val states: Map<String, GatewayOnlineItem> = emptyMap()
    )

    companion object {
        private val logger = LoggerFactory.getLogger(AgentGatewayClient::class.java)
        private val JSON_MEDIA_TYPE = "application/json; charset=utf-8".toMediaTypeOrNull()
        private const val HEADER_SERVICE_TOKEN = "X-DEVOPS-TOKEN"
        private const val CALLER_NAME = "environment"
        const val CODE_OK = 0
        const val CODE_UNAVAILABLE = 1503
        const val STATE_ONLINE = "online"
        const val STATE_OFFLINE = "offline"
        const val STATE_UNKNOWN = "unknown"
    }
}
