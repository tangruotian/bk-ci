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

package policy

import (
	"crypto/subtle"
	"strings"

	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

// Guard 负责网关对内 API 的服务间 Token 鉴权以及调用方（caller）方法前缀白名单控制。
// 通过物理隔离不同后台服务的调用域，确保诊断调用方绝无可能越权下发构建、升级或卸载指令。
type Guard struct {
	tokens map[string]string
	rules  map[string][]string
}

// NewGuard 创建默认策略守卫，严格对应 RFC §8 的权限矩阵：
// - dispatch    : 仅允许调用构建派发与 Docker 镜像调试派发
// - environment : 仅允许调用配置更新、升级触发、Pipeline 执行与节点卸载
// - diag / ai   : 仅允许调用只读诊断工具（diag.*）及能力描述查询（sys.describe）
func NewGuard(tokens map[string]string) *Guard {
	return &Guard{
		tokens: tokens,
		rules: map[string][]string{
			"dispatch": {
				tunnelv1.MethodCIBuildStart,
				tunnelv1.MethodCIDockerDebugStart,
			},
			"environment": {
				tunnelv1.MethodSysConfigUpdate,
				tunnelv1.MethodSysUninstall,
				tunnelv1.MethodCIUpgradeStart,
				tunnelv1.MethodCIPipelineExec,
			},
			"diag": {
				tunnelv1.PrefixDiag,
				tunnelv1.MethodSysDescribe,
			},
			"ai-bridge": {
				tunnelv1.PrefixDiag,
				tunnelv1.MethodSysDescribe,
			},
		},
	}
}

// Principal 按凭据确定调用方，拒绝未配置或重复绑定的令牌。
func (g *Guard) Principal(presented string) string {
	principal := ""
	for name, token := range g.tokens {
		if token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(presented)) == 1 {
			if principal != "" {
				return ""
			}
			principal = name
		}
	}
	return principal
}

// 只有相应管理身份可以调用运维接口，副本的凭据只能用于摘除已迁移的连接。
func (g *Guard) AllowPath(caller, path string) bool {
	switch path {
	case "/internal/v1/admin/drain", "/internal/v1/admin/queue":
		return caller == "admin"
	case "/internal/v1/admin/kick":
		return caller == "admin" || caller == "peer"
	case "/internal/v1/admin/revoke":
		return caller == "admin" || caller == "environment"
	default:
		return g.rules[caller] != nil
	}
}

// AllowMethod 校验指定 caller 是否有权调用目标端侧方法。
func (g *Guard) AllowMethod(caller, method string) bool {
	caller = strings.TrimSpace(strings.ToLower(caller))
	method = strings.TrimSpace(method)
	if caller == "" || method == "" {
		return false
	}
	allowed, ok := g.rules[caller]
	if !ok {
		return false
	}
	for _, pattern := range allowed {
		if strings.HasSuffix(pattern, ".") {
			if strings.HasPrefix(method, pattern) {
				return true
			}
			continue
		}
		if method == pattern {
			return true
		}
	}
	return false
}
