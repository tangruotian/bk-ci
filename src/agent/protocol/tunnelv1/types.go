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

import "encoding/json"

// TokenRefreshPayload 为网关主动续签 Session Token 的下行负载（method = sys.token_refresh）。
type TokenRefreshPayload struct {
	SessionToken      string `json:"sessionToken"`
	TokenExpireUnixMs int64  `json:"tokenExpireUnixMs"`
}

// CapabilityDescriptor 为 sys.describe 返回的单个能力完整自描述结构，供调用方自动生成工具定义。
type CapabilityDescriptor struct {
	Name         string          `json:"name"`
	Version      string          `json:"version"`
	SchemaHash   string          `json:"schemaHash"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"inputSchema"`
	OutputSchema json.RawMessage `json:"outputSchema"`
	ReadOnly     bool            `json:"readOnly"`
	Platforms    []string        `json:"platforms,omitempty"`
	MaxTimeoutMs int64           `json:"maxTimeoutMs"`
	MaxConc      int             `json:"maxConc"`
	OutputBudget int             `json:"outputBudget"`
}

// DescribeCapabilitiesReq 为网关向端侧拉取完整能力 Schema 的请求参数（names 为空表示拉取全部）。
type DescribeCapabilitiesReq struct {
	Names []string `json:"names,omitempty"`
}

// DescribeCapabilitiesResp 为端侧返回的完整能力描述集合与整体哈希。
type DescribeCapabilitiesResp struct {
	RegistryHash string                 `json:"registryHash"`
	Capabilities []CapabilityDescriptor `json:"capabilities"`
}

// StateReportPayload 为端侧在线发送离散状态变更的上行负载（method = sys.state_report）。
type StateReportPayload struct {
	IdempotencyKey string          `json:"idempotencyKey"`
	EventType      string          `json:"eventType"`
	OccurredUnixMs int64           `json:"occurredUnixMs"`
	AgentVersion   string          `json:"agentVersion,omitempty"`
	WorkerVersion  string          `json:"workerVersion,omitempty"`
	AgentIP        string          `json:"agentIp,omitempty"`
	HostName       string          `json:"hostName,omitempty"`
	Body           json.RawMessage `json:"body,omitempty"`
}

// MetricsReportPayload 为端侧每 60s 或构建启停时上报的任务快照与监控负载（method = sys.metrics_report）。
type MetricsReportPayload struct {
	AppliedConfigHash       string          `json:"appliedConfigHash"`
	ReportedUnixMs          int64           `json:"reportedUnixMs"`
	AgentVersion            string          `json:"agentVersion"`
	WorkerVersion           string          `json:"workerVersion"`
	HostName                string          `json:"hostName"`
	AgentIP                 string          `json:"agentIp"`
	ParallelTaskCount       int             `json:"parallelTaskCount"`
	DockerParallelTaskCount int             `json:"dockerParallelTaskCount"`
	NormalTaskCount         int             `json:"normalTaskCount"`
	DockerTaskCount         int             `json:"dockerTaskCount"`
	TasksTruncated          bool            `json:"tasksTruncated,omitempty"`
	NormalTasks             json.RawMessage `json:"normalTasks"`
	DockerTasks             json.RawMessage `json:"dockerTasks"`
	Props                   json.RawMessage `json:"props,omitempty"`
}

// ConfigUpdatePayload 为后台修改配置后实时推送给端侧的负载（method = sys.config_update）。
type ConfigUpdatePayload struct {
	ConfigHash              string            `json:"configHash,omitempty"`
	CreateMod               *bool             `json:"createMod,omitempty"`
	ParallelTaskCount       *int              `json:"parallelTaskCount,omitempty"`
	DockerParallelTaskCount *int              `json:"dockerParallelTaskCount,omitempty"`
	Envs                    map[string]string `json:"envs,omitempty"`
	Gateway                 string            `json:"gateway,omitempty"`
	FileGateway             string            `json:"fileGateway,omitempty"`
	CollectorManifestURL    *string           `json:"collectorManifestUrl,omitempty"`
	Language                string            `json:"language,omitempty"`
	IgnoreLocalIPs          *string           `json:"ignoreLocalIps,omitempty"`
	KeepLogsHours           *int              `json:"keepLogsHours,omitempty"`
	EnablePipeline          *bool             `json:"enablePipeline,omitempty"`
}

// OnlineTriState 表示网关对内 online:batch 接口返回的三态在线状态（避免依赖故障导致对账误杀）。
type OnlineTriState string

const (
	OnlineStateOnline  OnlineTriState = "online"
	OnlineStateOffline OnlineTriState = "offline"
	OnlineStateUnknown OnlineTriState = "unknown"
)

// BuildWait 是当前连接的接单意向，按普通和 Docker 槽位独立更新。
type BuildWait struct {
	Normal bool `json:"normal"`
	Docker bool `json:"docker"`
}

// BuildClaim 只在 Gateway 和 Dispatch 间传递，不下发给 Agent。
type BuildClaim struct {
	ProjectID string `json:"projectId"`
	AgentID   string `json:"agentId"`
	SessionID string `json:"sessionId"`
	ClaimID   string `json:"claimId"`
	Docker    bool   `json:"docker"`
}

// InternalInvokeReq 为网关对内同步/流式调用接口请求结构（POST /internal/v1/agents/{projectId}/{agentId}/invoke）。
type InternalInvokeReq struct {
	Claim     *BuildClaim     `json:"claim,omitempty"`
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params,omitempty"`
	TimeoutMs int64           `json:"timeoutMs"`
	TraceID   string          `json:"traceId"`
	Caller    string          `json:"caller"`
	Operator  string          `json:"operator,omitempty"`
}

// InternalInvokeResp 为网关对内同步调用接口响应结构。
type InternalInvokeResp struct {
	Code      int32           `json:"code"`
	NotSent   bool            `json:"notSent,omitempty"`
	ErrorMsg  string          `json:"errorMsg,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
	Truncated bool            `json:"truncated,omitempty"`
	CostMs    int64           `json:"costMs"`
}

// InternalPushItem 为 push:batch 异步批量推送中的单条任务。
type InternalPushItem struct {
	ProjectID string          `json:"projectId"`
	AgentID   string          `json:"agentId"`
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params,omitempty"`
	TraceID   string          `json:"traceId,omitempty"`
}

// InternalPushBatchReq 为 POST /internal/v1/agents/push:batch 的请求体。
type InternalPushBatchReq struct {
	Caller string             `json:"caller"`
	Items  []InternalPushItem `json:"items"`
}

// InternalPushResult 为 push:batch 单条投递结果（delivered / offline / dropped / unknown）。
type InternalPushResult struct {
	AgentID string `json:"agentId"`
	Status  string `json:"status"`
	Code    int32  `json:"code"`
	Message string `json:"message,omitempty"`
}

// InternalPushBatchResp 为 push:batch 的批量响应。
type InternalPushBatchResp struct {
	Results []InternalPushResult `json:"results"`
}

// InternalOnlineBatchReq 为 POST /internal/v1/agents/online:batch 的请求体。
type InternalOnlineBatchReq struct {
	AgentIDs []string `json:"agentIds"`
}

// InternalOnlineItem 为单台 Agent 的在线详情。
type InternalOnlineItem struct {
	State       OnlineTriState `json:"state"`
	SessionID   string         `json:"sessionId,omitempty"`
	Transport   string         `json:"transport,omitempty"`
	ConnectedAt int64          `json:"connectedAt,omitempty"`
}

// InternalOnlineBatchResp 为 online:batch 响应，Degraded 为 true 时对账任务应直接跳过离线标记。
type InternalOnlineBatchResp struct {
	Degraded bool                          `json:"degraded"`
	States   map[string]InternalOnlineItem `json:"states"`
}
