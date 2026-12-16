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

package httputil

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/common/logs"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/envs"
)

// logTestTransport 在不访问网络的情况下模拟响应或超时，
// 让测试聚焦日志级别与错误传递，不依赖真实连接和超时等待。
type logTestTransport func(*http.Request) (*http.Response, error)

func (f logTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// captureHTTPLogs 隔离 HTTP 测试依赖的日志、配置、环境变量和全局客户端。
// 默认关闭超时退出配置，测试结束后恢复原状态。
func captureHTTPLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	originalLogs, originalConfig, originalEnvs, originalClient := logs.Logs, config.GAgentConfig, envs.GApiEnvVars, client
	buffer := new(bytes.Buffer)
	logger := logrus.New()
	logger.SetOutput(buffer)
	logger.SetFormatter(&logs.MyFormatter{})
	logs.Logs = logrus.NewEntry(logger)
	config.GAgentConfig = &config.AgentConfig{TimeoutSec: 10}
	envs.Init()
	t.Setenv("DEVOPS_AGENT_TIMEOUT_EXIT_TIME", "")
	if err := os.Unsetenv("DEVOPS_AGENT_TIMEOUT_EXIT_TIME"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		logs.Logs, config.GAgentConfig, envs.GApiEnvVars, client = originalLogs, originalConfig, originalEnvs, originalClient
	})
	return buffer
}

// 正常请求日志只记录长度和状态，避免输出构建参数及响应正文。
func TestHTTPLogsOnlyMetadata(t *testing.T) {
	buffer := captureHTTPLogs(t)
	const response = "response-content"
	client = func() *http.Client {
		return &http.Client{Transport: logTestTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Status: "200 OK", Body: io.NopCloser(strings.NewReader(response))}, nil
		})}
	}
	payload := "request-content"
	result := NewHttpClient().Post("http://example.invalid/finish").Body(&payload).Execute()
	if result.Error != nil || string(result.Body) != response {
		t.Fatalf("响应异常: %+v", result)
	}
	line := buffer.String()
	if !strings.Contains(line, "request body:") || !strings.Contains(line, "http status: 200 OK") ||
		strings.Contains(line, payload) || strings.Contains(line, response) {
		t.Fatalf("请求日志内容异常: %s", line)
	}
}

// HTTP 超时仍需向上层返回错误并在本地告警。
func TestHTTPTimeoutWarning(t *testing.T) {
	buffer := captureHTTPLogs(t)
	request := NewHttpClient().Get("http://example.invalid/finish")
	request.client = &http.Client{Transport: logTestTransport(func(*http.Request) (*http.Response, error) {
		return nil, context.DeadlineExceeded
	})}
	if result := request.Execute(); result.Error == nil || !strings.Contains(buffer.String(), "http request time out") {
		t.Fatalf("超时未返回错误或告警: %v %s", result.Error, buffer)
	}
}

// 解析失败时保留状态和错误原因，两个响应格式都不能记录原始正文。
func TestMalformedHTTPResult(t *testing.T) {
	buffer := captureHTTPLogs(t)
	result := &HttpResult{Status: 502, Body: []byte("private-response")}
	if _, err := result.IntoAgentResult(); err == nil || !strings.Contains(err.Error(), "http status 502") {
		t.Fatalf("丢失解析错误详情: %v", err)
	}
	if _, err := result.IntoDevopsResult(); err == nil {
		t.Fatal("无效响应被识别为正常")
	}
	if strings.Contains(buffer.String(), string(result.Body)) || strings.Count(buffer.String(), "status 502") != 2 {
		t.Fatalf("解析错误日志异常: %s", buffer)
	}
}
