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
	"encoding/json"
	"regexp"
	"strings"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
)

const redactedMask = "***REDACTED***"

var (
	// 引号内的空格、转义和换行都属于值，不能只替换 Authorization 的第一个单词。
	reSensitiveKV = regexp.MustCompile(
		`(?i)((?:secret[_-]?key|secret|password|passwd|pwd|token|api[_-]?key|private[_-]?key|` +
			`authorization|devops\.agent\.secret\.key)["']?[ \t]*[:=]\s*)` +
			`("(?:\\.|[^"\\])*(?:"|$)|'(?:\\.|[^'\\])*(?:'|$)|(?:bearer|basic)\s+[^\s,}&"']+|[^\s,}&"']+)`,
	)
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
	out = reURLUserInfo.ReplaceAllString(out, "${1}"+redactedMask+"${3}")
	out = reSensitiveKV.ReplaceAllStringFunc(out, func(pair string) string {
		m := reSensitiveKV.FindStringSubmatch(pair)
		if q := m[2][0]; q == '"' || q == '\'' {
			return m[1] + string(q) + redactedMask + string(q)
		}
		return m[1] + redactedMask
	})
	out = reCloudAK.ReplaceAllStringFunc(out, func(m string) string {
		if len(m) <= 8 {
			return redactedMask
		}
		return m[:6] + "***" + m[len(m)-2:]
	})
	return out
}

// StateReportMessage 先完整脱敏再限制远程事件正文，避免在截断处留下部分密钥。
func StateReportMessage(message string) string {
	const limit = 1024
	safe := RedactText(message)
	if len(safe) <= limit {
		return safe
	}
	return strings.ToValidUTF8(safe[:limit], "")
}

// RedactBytes 对字节切片执行脱敏并返回新切片。
func RedactBytes(raw []byte) []byte {
	if len(raw) == 0 {
		return raw
	}
	// 先解码结构化结果，避免对已转义的日志再次做文本替换破坏 JSON。
	var payload any
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if json.Valid(raw) && decoder.Decode(&payload) == nil {
		if out, err := json.Marshal(redactJSON(payload)); err == nil {
			return out
		}
	}
	return []byte(RedactText(string(raw)))
}

func redactJSON(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for k, item := range v {
			if reSensitiveKV.MatchString(k + "=x") {
				v[k] = redactedMask
			} else {
				v[k] = redactJSON(item)
			}
		}
	case []any:
		for i, item := range v {
			v[i] = redactJSON(item)
		}
	case string:
		return RedactText(v)
	}
	return value
}
