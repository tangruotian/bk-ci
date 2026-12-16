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

import com.fasterxml.jackson.annotation.JsonIgnore
import com.fasterxml.jackson.core.JsonProcessingException
import com.fasterxml.jackson.databind.JsonNode
import com.fasterxml.jackson.databind.ObjectMapper
import com.tencent.devops.common.api.util.OkhttpUtils
import com.tencent.devops.common.client.ClientTokenService
import java.net.ConnectException
import java.net.NoRouteToHostException
import java.net.UnknownHostException
import java.util.UUID
import okhttp3.MediaType.Companion.toMediaTypeOrNull
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import org.slf4j.LoggerFactory
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.beans.factory.annotation.Value
import org.springframework.stereotype.Component

/**
 * dispatch 微服务调用 Go agent-gateway `/internal/v1` 控制面接口的 HTTP 客户端。
 */
@Component
class DispatchGatewayClient @Autowired constructor(
    private val objectMapper: ObjectMapper,
    private val clientTokenService: ClientTokenService
) {
    @Value("\${agent.v2.gateway.url:}")
    private val gatewayBaseUrl: String = ""

    @Value("\${agent.v2.gateway.dispatch-token:\${agent.v2.gateway.service-token:}}")
    private val customServiceToken: String = ""

    fun isConfigured(): Boolean = gatewayBaseUrl.isNotBlank() && customServiceToken.isNotBlank()

    fun invoke(
        projectId: String,
        agentId: String,
        method: String,
        paramsObj: Any?,
        timeoutMs: Long = 8000L,
        operator: String? = null,
        claim: BuildClaim? = null
    ): InvokeResp {
        if (!isConfigured()) {
            return InvokeResp(code = CODE_OFFLINE, errorMsg = "agent.v2.gateway.url not configured")
        }
        val url = "${gatewayBaseUrl.trimEnd('/')}/internal/v1/agents/$projectId/$agentId/invoke"
        val body = mutableMapOf<String, Any?>(
            "method" to method,
            "timeoutMs" to timeoutMs,
            "traceId" to UUID.randomUUID().toString(),
            "caller" to CALLER_DISPATCH
        )
        if (claim != null) body["claim"] = claim
        if (paramsObj != null) {
            body["params"] = paramsObj
        }
        if (!operator.isNullOrBlank()) {
            body["operator"] = operator
        }
        val request = try {
            val jsonBody = objectMapper.writeValueAsString(body)
            val token = customServiceToken
            val reqBuilder = Request.Builder()
                .url(url)
                .post(jsonBody.toRequestBody(JSON_MEDIA_TYPE))
            if (token.isNotBlank()) {
                reqBuilder.header(HEADER_SERVICE_TOKEN, token)
                if (gatewayBaseUrl.trimEnd('/').endsWith("/agent-gateway")) {
                    reqBuilder.header(HEADER_SERVICE_TOKEN, clientTokenService.getSystemToken())
                    reqBuilder.header("X-BKCI-AGW-TOKEN", token)
                }
            }
            reqBuilder.build()
        } catch (ex: Exception) {
            logger.warn("Failed to prepare gateway request method={} agentId={}", method, agentId, ex)
            return InvokeResp(code = CODE_REJECTED, errorMsg = "invalid gateway request")
        }
        return try {
            OkhttpUtils.doHttp(request).use { resp ->
                if (!resp.isSuccessful) {
                    val code = when (resp.code) {
                        401, 403 -> CODE_FORBIDDEN
                        400, 404, 405, 413, 415, 422 -> CODE_REJECTED
                        else -> CODE_UNAVAILABLE
                    }
                    logger.warn("gateway http failure status={} method={} agentId={}", resp.code, method, agentId)
                    return InvokeResp(
                        code = code, errorMsg = "gateway http status ${resp.code}", httpStatus = resp.code
                    )
                }
                val raw = resp.body?.string().orEmpty()
                decodeInvokeResponse(raw)
            }
        } catch (ex: Exception) {
            logger.warn("dispatch invoke agent-gateway failed|agentId=$agentId|method=$method|err=${ex.message}")
            InvokeResp(code = transportErrorCode(ex), errorMsg = ex.message ?: "invoke network timeout")
        }
    }

    // 非法响应和缺失 code 都不能确认接单，也不能当作网络超时。
    internal fun decodeInvokeResponse(raw: String): InvokeResp {
        try {
            val tree = objectMapper.readTree(raw)
            val code = tree?.path("code")
            if (code != null && code.isIntegralNumber && code.canConvertToInt()) {
                return objectMapper.treeToValue(tree, InvokeResp::class.java)
            }
        } catch (_: JsonProcessingException) {
            // 代理返回的非 JSON 内容不写入日志。
        }
        return InvokeResp(code = CODE_UNAVAILABLE, errorMsg = "invalid gateway response")
    }

    data class InvokeResp(
        val code: Int = 0,
        val errorMsg: String? = null,
        val data: JsonNode? = null,
        val truncated: Boolean = false,
        val costMs: Long = 0L,
        val notSent: Boolean = false,
        @get:JsonIgnore val httpStatus: Int? = null
    )

    companion object {
        private val logger = LoggerFactory.getLogger(DispatchGatewayClient::class.java)
        private val JSON_MEDIA_TYPE = "application/json; charset=utf-8".toMediaTypeOrNull()
        private const val HEADER_SERVICE_TOKEN = "X-DEVOPS-TOKEN"
        private const val CALLER_DISPATCH = "dispatch"
        // 镜像调试仍要区分建连前失败与发送后超时，后者等待最终回调。
        internal fun transportErrorCode(ex: Exception) = when (ex) {
            is UnknownHostException, is ConnectException, is NoRouteToHostException -> CODE_OFFLINE
            else -> CODE_TIMEOUT
        }

        const val CODE_OK = 0
        const val CODE_OFFLINE = 1001
        const val CODE_TIMEOUT = 1006
        const val CODE_FORBIDDEN = 1004
        const val CODE_REJECTED = 1002
        const val CODE_SLOT_BUSY = 1010
        const val CODE_UNAVAILABLE = 1503
    }
}
