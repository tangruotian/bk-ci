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

package diag

import (
	"regexp"
	"strings"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
)

const redactedMask = "***REDACTED***"

var (
	// 匹配 JSON / INI / Shell / Header 中的敏感键值（如 secretKey, password, token, authorization）。
	reSensitiveKV = regexp.MustCompile(
		`(?i)((?:secret[_-]?key|secret|password|passwd|pwd|access[_-]?token|` +
			`refresh[_-]?token|auth[_-]?token|api[_-]?key|private[_-]?key|` +
			`authorization|x-devops-agent-secret-key|` +
			`devops\.agent\.secret\.key)["'\s]*[:=]["'\s]*)([^"'\s,\r\n}&]+)`,
	)
	// 匹配 Authorization: Bearer / Basic 头值。
	reAuthBearer = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*(?:bearer|basic)\s+)([A-Za-z0-9._~+/=-]+)`)
	// 匹配 URL 中的 user:password@host 认证段。
	reURLUserInfo = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^/\s:@]+:)([^@/\s]+)(@)`)
	// 匹配常见云厂商 AK（腾讯云 AKID、AWS AKIA/ASIA、阿里云 LTAI）。
	reCloudAK = regexp.MustCompile(`\b((?:AKID|AKIA|ASIA|LTAI)[A-Za-z0-9]{12,40})\b`)
)

// RedactText 在端侧输出任何日志、配置或快照前统一脱敏敏感凭据（对应 RFC §8.3）。
// 若全局 GAgentConfig 已加载，还会对当前机器的真实 SecretKey 做精确字面量替换，防止非键值对形式的泄露。
func RedactText(input string) string {
	if input == "" {
		return ""
	}
	out := input
	if config.GAgentConfig != nil && len(config.GAgentConfig.SecretKey) >= 6 {
		out = strings.ReplaceAll(out, config.GAgentConfig.SecretKey, redactedMask)
	}
	out = reAuthBearer.ReplaceAllString(out, "${1}"+redactedMask)
	out = reURLUserInfo.ReplaceAllString(out, "${1}"+redactedMask+"${3}")
	out = reSensitiveKV.ReplaceAllString(out, "${1}"+redactedMask)
	out = reCloudAK.ReplaceAllStringFunc(out, func(m string) string {
		if len(m) <= 8 {
			return redactedMask
		}
		return m[:6] + "***" + m[len(m)-2:]
	})
	return out
}

// RedactBytes 对字节切片执行脱敏并返回新切片。
func RedactBytes(raw []byte) []byte {
	if len(raw) == 0 {
		return raw
	}
	return []byte(RedactText(string(raw)))
}
