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

package agentcli

import (
	"crypto/tls"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/envs"
)

func TestHealthProbeOnlyAuthenticatesGatewayStatus(t *testing.T) {
	dir := t.TempDir()
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			t.Error("不应该跟随状态接口的重定向")
		}
		for _, header := range []string{"X-DEVOPS-PROJECT-ID", "X-DEVOPS-AGENT-ID", "X-DEVOPS-AGENT-SECRET-KEY"} {
			if r.Header.Get(header) != "" {
				t.Errorf("文件网关收到身份头 %s", header)
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer files.Close()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != agentStatusPath || r.Header.Get("X-DEVOPS-PROJECT-ID") != "project" ||
			r.Header.Get("X-DEVOPS-AGENT-ID") != "agent" || r.Header.Get("X-DEVOPS-AGENT-SECRET-KEY") != "fixture" {
			t.Error("状态探测未携带正确的 Agent 身份")
		}
		http.Redirect(w, r, files.URL+"/redirected", http.StatusFound)
	}))
	defer gateway.Close()
	props := "devops.project.id=project\ndevops.agent.id=agent\ndevops.agent.secret.key=fixture\n" +
		"landun.gateway=" + gateway.URL + "\nlandun.fileGateway=" + files.URL + "\n"
	if err := os.WriteFile(filepath.Join(dir, ".agent.properties"), []byte(props), 0600); err != nil {
		t.Fatal(err)
	}
	report := CollectHostHealthReport(dir, true)
	if len(report.Endpoints) != 2 || report.Endpoints[0].HTTPStatus != http.StatusFound ||
		report.Endpoints[1].HTTPStatus != http.StatusOK {
		t.Fatalf("探测结果不符合预期 %+v", report.Endpoints)
	}
}

func TestProbeViaProxyWithoutDirectAccess(t *testing.T) {
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		if req.URL.Host != "gateway.invalid" || req.URL.Path != agentStatusPath {
			t.Errorf("代理收到意外请求 %v", req.URL)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()
	u, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword("test", "fixture")
	pf := buildProxyFunc(u.String(), "", "")
	r := probeEndpointStructured("gateway", "http://gateway.invalid", agentStatusPath, t.TempDir(), nil, pf)
	if !r.Healthy || r.ViaProxy != u.Host || r.HTTPStatus != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("代理探测异常 %+v, calls=%d", r, calls.Load())
	}
	if len(r.ResolvedIPs) != 0 || r.tcpAddress != "" || r.tlsVersion != 0 {
		t.Fatalf("误把代理连接当成目标直连 %+v", r)
	}
}

func TestHostHealthUsesActiveAgentProxy(t *testing.T) {
	dir := t.TempDir()
	props := "landun.gateway=http://gateway.invalid\nHTTP_PROXY=http://127.0.0.1:1\n"
	if err := os.WriteFile(filepath.Join(dir, ".agent.properties"), []byte(props), 0600); err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer proxy.Close()
	oldConfig, oldEnvs := config.GAgentConfig, envs.GApiEnvVars
	t.Cleanup(func() { config.GAgentConfig, envs.GApiEnvVars = oldConfig, oldEnvs })
	config.GAgentConfig = &config.AgentConfig{HTTPProxy: "http://127.0.0.1:1"}
	envs.GApiEnvVars = &envs.GEnvVarsT{}
	envs.GApiEnvVars.SetEnvs(map[string]string{"HTTP_PROXY": proxy.URL, "NO_PROXY": "other.invalid"})

	reports := probeGateways(dir, readProbeProxy(dir))
	if len(reports) != 1 || reports[0].HTTPStatus != http.StatusNoContent || reports[0].ViaProxy != proxy.Listener.Addr().String() {
		t.Fatalf("未使用运行中的 Agent 代理 %+v", reports)
	}
}

func TestProbeHTTPStatusMatchesCLISummary(t *testing.T) {
	for _, code := range []int{200, 204, 302, 401, 403, 404, 503} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.WriteHeader(code)
			}))
			defer srv.Close()
			r := probeEndpointStructured("gateway", srv.URL, agentStatusPath, t.TempDir(), nil, http.ProxyURL(nil))
			ok := code == 200 || code == 204
			line := httpProbeStatus(r)
			if r.HTTPStatus != code || r.Healthy != ok || strings.Contains(line, "✓") != ok ||
				statusValueHasIssue("HTTP GET", line) == ok {
				t.Fatalf("HTTP 状态和命令行展示不一致 %+v %q", r, line)
			}
		})
	}
}

func TestProbeTraceUsesSuccessfulAddress(t *testing.T) {
	var r EndpointProbeReport
	trace := directProbeTrace(&r, &sync.Mutex{})
	trace.ConnectStart("tcp", "[::1]:80")
	trace.ConnectDone("tcp", "[::1]:80", os.ErrDeadlineExceeded)
	trace.ConnectStart("tcp", "127.0.0.1:80")
	trace.ConnectDone("tcp", "127.0.0.1:80", nil)
	if r.tcpAddress != "127.0.0.1:80" {
		t.Fatalf("应展示实际连通的地址 %q", r.tcpAddress)
	}
}

func TestNormalizeGateway(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"devops.example.com", "http://devops.example.com"},
		{"http://devops.example.com", "http://devops.example.com"},
		{"https://devops.example.com", "https://devops.example.com"},
		{"http://devops.example.com:8080", "http://devops.example.com:8080"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			if got := normalizeGateway(tt.input); got != tt.want {
				t.Errorf("normalizeGateway(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestBuildProxyFunc_NoProxy(t *testing.T) {
	pf := buildProxyFunc("", "", "")
	req := &http.Request{URL: &url.URL{Scheme: "http", Host: "example.com"}}
	proxyURL, err := pf(req)
	if err != nil {
		t.Fatal(err)
	}
	// When no proxy env is set, should return nil (direct)
	_ = proxyURL
}

func TestBuildProxyFunc_WithProxy(t *testing.T) {
	pf := buildProxyFunc("http://proxy:8080", "", "")
	req := &http.Request{URL: &url.URL{Scheme: "http", Host: "example.com"}}
	proxyURL, err := pf(req)
	if err != nil {
		t.Fatal(err)
	}
	if proxyURL == nil {
		t.Error("expected proxy URL, got nil")
	} else if proxyURL.Host != "proxy:8080" {
		t.Errorf("proxy host = %q, want %q", proxyURL.Host, "proxy:8080")
	}
}

func TestBuildProxyFunc_NoProxyExclusion(t *testing.T) {
	pf := buildProxyFunc("http://proxy:8080", "", "example.com")
	req := &http.Request{URL: &url.URL{Scheme: "http", Host: "example.com"}}
	proxyURL, err := pf(req)
	if err != nil {
		t.Fatal(err)
	}
	if proxyURL != nil {
		t.Errorf("expected nil (no proxy for excluded host), got %v", proxyURL)
	}
}

func TestLoadCertIfExists_NoCert(t *testing.T) {
	cfg := loadCertIfExists("/nonexistent/cert")
	if cfg == nil {
		t.Fatal("expected non-nil TLS config")
	}
}

func TestLoadCertIfExists_InvalidPEM(t *testing.T) {
	dir := t.TempDir()
	certFile := filepath.Join(dir, ".cert")
	os.WriteFile(certFile, []byte("not a valid PEM"), 0644)
	cfg := loadCertIfExists(certFile)
	if cfg == nil {
		t.Fatal("expected non-nil TLS config even for invalid PEM")
	}
}

func TestProxyLabelDirect(t *testing.T) {
	old := useChinese
	useChinese = false
	defer func() { useChinese = old }()

	got := proxyLabel("")
	if got != "direct (no proxy)" {
		t.Errorf("proxyLabel = %q, want 'direct (no proxy)'", got)
	}
}

func TestTlsVersionName(t *testing.T) {
	tests := []struct {
		v    uint16
		want string
	}{
		{tls.VersionTLS12, "TLS 1.2"},
		{tls.VersionTLS13, "TLS 1.3"},
		{0x0999, "0x0999"},
	}
	for _, tt := range tests {
		if got := tlsVersionName(tt.v); got != tt.want {
			t.Errorf("tlsVersionName(%#x) = %q, want %q", tt.v, got, tt.want)
		}
	}
}

func TestCheckDiskWritable(t *testing.T) {
	old := useChinese
	useChinese = false
	defer func() { useChinese = old }()

	dir := t.TempDir()
	// Should not panic, should print OK
	checkDiskWritable(dir)

	// Verify temp file is cleaned up
	testFile := filepath.Join(dir, ".health_check_write_test")
	if _, err := os.Stat(testFile); !os.IsNotExist(err) {
		t.Error("write test file should be cleaned up")
	}
}

func TestCheckDiskSpace(t *testing.T) {
	old := useChinese
	useChinese = false
	defer func() { useChinese = old }()

	dir := t.TempDir()
	// Should not panic
	checkDiskSpace(dir)
}

func TestReadRecentErrors(t *testing.T) {
	now := time.Now()
	fmtTs := func(t time.Time) string {
		return t.Format("2006-01-02 15:04:05.000")
	}

	// 构造日志内容：info/debug 应忽略，error/fatal/panic 应命中，
	// 超过 cutoff 的 error 应被跳过，命中按时间升序返回。
	oldErr := fmtTs(now.Add(-3*time.Hour)) + "|error|too old should be skipped"
	info := fmtTs(now.Add(-30*time.Minute)) + "|info|not an error"
	err1 := fmtTs(now.Add(-20*time.Minute)) + "|error|first recent error"
	warn := fmtTs(now.Add(-15*time.Minute)) + "|warning|just a warning"
	fatal := fmtTs(now.Add(-10*time.Minute)) + "|fatal|boom"
	err2 := fmtTs(now.Add(-5*time.Minute)) + "|error|second recent error"

	content := strings.Join([]string{oldErr, info, err1, warn, fatal, err2}, "\n") + "\n"
	path := filepath.Join(t.TempDir(), "devopsAgent.log")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cutoff := now.Add(-2 * time.Hour)
	got, err := readRecentErrors(path, cutoff, 5)
	if err != nil {
		t.Fatalf("readRecentErrors: %v", err)
	}

	wantCount := 3
	if len(got) != wantCount {
		t.Fatalf("got %d lines, want %d: %v", len(got), wantCount, got)
	}
	// 期望时间升序
	if !strings.Contains(got[0], "first recent error") {
		t.Errorf("got[0] should be first recent error, got: %s", got[0])
	}
	if !strings.Contains(got[1], "boom") {
		t.Errorf("got[1] should be fatal 'boom', got: %s", got[1])
	}
	if !strings.Contains(got[2], "second recent error") {
		t.Errorf("got[2] should be second recent error, got: %s", got[2])
	}

	// max 限制生效
	limited, err := readRecentErrors(path, cutoff, 2)
	if err != nil {
		t.Fatalf("readRecentErrors limited: %v", err)
	}
	if len(limited) != 2 {
		t.Errorf("max=2 should return 2 lines, got %d", len(limited))
	}
	// 应该是最新的 2 条，按升序: fatal, err2
	if !strings.Contains(limited[1], "second recent error") {
		t.Errorf("limited[1] should be latest error, got: %s", limited[1])
	}
}

func TestReadRecentErrors_EmptyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "devopsAgent.log")
	if err := os.WriteFile(path, nil, 0644); err != nil {
		t.Fatal(err)
	}
	got, err := readRecentErrors(path, time.Now().Add(-2*time.Hour), 5)
	if err != nil {
		t.Fatalf("readRecentErrors: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("empty file should return no errors, got %v", got)
	}
}

func TestMatchErrorLine(t *testing.T) {
	tests := []struct {
		line    string
		wantHit bool
	}{
		{"2026-04-24 10:00:00.123|error|boom", true},
		{"2026-04-24 10:00:00.123|ERROR|upper-case level also matches", true},
		{"2026-04-24 10:00:00.123|fatal|fatal is considered an error", true},
		{"2026-04-24 10:00:00.123|panic|panic is considered an error", true},
		{"2026-04-24 10:00:00.123|info|not an error", false},
		{"2026-04-24 10:00:00.123|warning|also not an error", false},
		{"no timestamp prefix", false},
		{"", false},
	}
	for _, tt := range tests {
		hit, _ := matchErrorLine([]byte(tt.line))
		if hit != tt.wantHit {
			t.Errorf("matchErrorLine(%q) hit=%v, want %v", tt.line, hit, tt.wantHit)
		}
	}
}

// CLI 与远程诊断共用一份探测结果。同一网关只发一次请求，并使用 Agent 的本地根证书。
func TestProbeGatewaysSharedTLS(t *testing.T) {
	dir := t.TempDir()
	var requests atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != agentStatusPath {
			t.Errorf("网关探测路径错误 %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	props := "landun.gateway=" + srv.URL + "\nlandun.fileGateway=" + srv.URL + "\n"
	if err := os.WriteFile(filepath.Join(dir, ".agent.properties"), []byte(props), 0600); err != nil {
		t.Fatal(err)
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(filepath.Join(dir, ".cert"), cert, 0600); err != nil {
		t.Fatal(err)
	}
	reports := probeGateways(dir, nil)
	if len(reports) != 1 || !reports[0].Healthy || reports[0].tlsVersion == 0 || reports[0].tcpAddress == "" {
		t.Fatalf("网关探测结果不完整 %+v", reports)
	}
	printEndpointReport(reports[0])
	if requests.Load() != 1 {
		t.Fatal("命令行展示不应重复发起请求")
	}
}
