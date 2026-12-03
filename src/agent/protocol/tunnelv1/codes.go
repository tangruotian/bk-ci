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

package tunnelv1

// 协议帧大小与默认预算常量定义。
const (
	// MaxEnvelopeBytes 单条 Envelope 编码后的硬上限（1MB），超出必须拆分为流式分片。
	MaxEnvelopeBytes = 1 << 20
	// DefaultStreamChunkBytes 流式分片的推荐单帧负载大小（64KB），兼顾吞吐与控制帧穿插延迟。
	DefaultStreamChunkBytes = 64 << 10
	// DefaultDiagOutputBudget 诊断类工具的默认单次输出预算（32KB，超出返回游标）。
	DefaultDiagOutputBudget = 32 << 10
	// HardMaxDiagOutputBytes 诊断类工具单次调用的硬上限（256KB）。
	HardMaxDiagOutputBytes = 256 << 10
)

// 端侧、网关与后台调用方共用的统一错误码定义（对应 RFC §3.5）。
const (
	CodeOK                    int32 = 0
	CodeOffline               int32 = 1001
	CodeMethodNotFound        int32 = 1002
	CodeForbidden             int32 = 1004
	CodeRateLimited           int32 = 1005
	CodeTimeout               int32 = 1006
	CodeCanceled              int32 = 1007
	CodeTruncated             int32 = 1008
	CodeUnsupportedPlatform   int32 = 1009
	CodeSlotBusy              int32 = 1010
	CodeDuplicateTask         int32 = 1011
	CodeFingerprintConflict   int32 = 1012
	CodeInternalError         int32 = 1500
	CodeDependencyUnavailable int32 = 1503
)

// 协议方法命名空间与标准方法名常量（对应 RFC §3.3）。
const (
	PrefixSys    = "sys."
	PrefixCI     = "ci."
	PrefixDiag   = "diag."
	PrefixFile   = "file."
	PrefixTunnel = "tunnel."
	PrefixPlugin = "plugin."

	// 系统控制域方法
	MethodSysRegister      = "sys.register"
	MethodSysRegisterAck   = "sys.register_ack"
	MethodSysTokenRefresh  = "sys.token_refresh"
	MethodSysStateAck      = "sys.state_ack"
	MethodSysStateReport   = "sys.state_report"
	MethodSysMetricsReport = "sys.metrics_report"
	MethodSysConfigUpdate  = "sys.config_update"
	MethodSysUninstall     = "sys.uninstall"
	MethodSysDescribe      = "sys.describe"
	MethodSysGoAway        = "sys.goaway"

	// CI 业务直接派发域方法
	MethodCIBuildStart       = "ci.build.start"
	MethodCIUpgradeStart     = "ci.upgrade.start"
	MethodCIDockerDebugStart = "ci.docker_debug.start"
	MethodCIPipelineExec     = "ci.pipeline.exec"

	// 端侧只读诊断域方法
	MethodDiagAgentLogs     = "diag.agent_logs"
	MethodDiagBuildLogs     = "diag.build_logs"
	MethodDiagRunningBuilds = "diag.running_builds"
	MethodDiagHostHealth    = "diag.host_health"
	MethodDiagDockerEnv     = "diag.docker_env"
	MethodDiagSnapshots     = "diag.snapshots"
)

// 握手鉴权与调用方元信息标准键名。
const (
	HeaderProjectID     = "X-DEVOPS-PROJECT-ID"
	HeaderAgentID       = "X-DEVOPS-AGENT-ID"
	HeaderAgentSecret   = "X-DEVOPS-AGENT-SECRET-KEY"
	HeaderAuthorization = "Authorization"
	HeaderServiceToken  = "X-DEVOPS-TOKEN"

	MetaKeyTimeoutMs = "timeoutMs" // 发送时剩余预算，避免跨机器比较绝对时间
	MetaKeyCaller    = "caller"
	MetaKeyOperator  = "operator"

	TransportModeWS       = "ws"
	TransportModeLongPoll = "longpoll"
)
