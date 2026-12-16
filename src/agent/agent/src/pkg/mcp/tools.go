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

package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"github.com/ThinkInAIXYZ/go-mcp/protocol"
	"github.com/ThinkInAIXYZ/go-mcp/server"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/common/logs"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/kernel"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

const (
	serverName    = "bk-ci-agent"
	serverVersion = "2.0.0"
)

var (
	kernelMu        sync.RWMutex
	boundRegistry   *kernel.Registry
	boundDispatcher *kernel.Dispatcher
)

// BindKernel 将微内核的能力注册表与调度器绑定至本地 MCP 适配器（对应 RFC §6.6）。
// 本地 MCP 不再单独维护重复的工具代码，而是直接将 Registry 中所有 ReadOnly=true 的能力暴露于 127.0.0.1。
func BindKernel(registry *kernel.Registry, dispatcher *kernel.Dispatcher) {
	kernelMu.Lock()
	boundRegistry = registry
	boundDispatcher = dispatcher
	kernelMu.Unlock()
}

func serverInfo() protocol.Implementation {
	return protocol.Implementation{
		Name:    serverName,
		Version: serverVersion,
	}
}

func registerAllTools(s *server.Server) {
	kernelMu.RLock()
	reg := boundRegistry
	disp := boundDispatcher
	kernelMu.RUnlock()

	if reg == nil || disp == nil {
		logs.Warn("mcp server started before kernel registry bound, 0 tools registered")
		return
	}

	readOnlyCaps := reg.ReadOnlyCapabilities()
	for _, capDesc := range readOnlyCaps {
		desc := capDesc
		toolName := strings.ReplaceAll(desc.Name, ".", "_")
		schema := desc.InputSchema
		if len(schema) == 0 {
			schema = []byte(`{"type":"object","properties":{}}`)
		}
		handler := func(ctx context.Context, req *protocol.CallToolRequest) (*protocol.CallToolResult, error) {
			var argBytes []byte
			if len(req.Arguments) > 0 {
				argBytes, _ = json.Marshal(req.Arguments)
			}
			res, code, errMsg := disp.DispatchLocal(ctx, desc.Name, argBytes)
			if code != tunnelv1.CodeOK && code != tunnelv1.CodeTruncated {
				return &protocol.CallToolResult{
					Content: []protocol.Content{
						&protocol.TextContent{Type: "text", Text: "ERROR: " + errMsg},
					},
					IsError: true,
				}, nil
			}
			return newTextResult(string(res.Data)), nil
		}
		s.RegisterTool(protocol.NewToolWithRawSchema(toolName, desc.Description, schema), handler)
		// 保留已有 MCP 调用名称，始终走相同的只读能力和输出限制。
		switch desc.Name {
		case tunnelv1.MethodDiagRunningBuilds:
			s.RegisterTool(protocol.NewToolWithRawSchema("list_running_builds", desc.Description, schema), handler)
		case tunnelv1.MethodDiagAgentLogs:
			legacy := []byte(`{"type":"object","properties":{"level":{"type":"string","enum":["error","warn","all"]},"lines":{"type":"integer","default":100}}}`)
			s.RegisterTool(protocol.NewToolWithRawSchema("get_recent_error_logs", desc.Description, legacy), func(ctx context.Context, req *protocol.CallToolRequest) (*protocol.CallToolResult, error) {
				copyReq := *req
				copyReq.Arguments = map[string]any{"lines": 100}
				for _, key := range []string{"level", "lines"} {
					if value, ok := req.Arguments[key]; ok {
						copyReq.Arguments[key] = value
					}
				}
				return handler(ctx, &copyReq)
			})
		}
	}
	logs.Infof("mcp server registered %d read-only kernel capabilities", len(readOnlyCaps))
}

func newTextResult(text string) *protocol.CallToolResult {
	return &protocol.CallToolResult{
		Content: []protocol.Content{
			&protocol.TextContent{
				Type: "text",
				Text: text,
			},
		},
	}
}
