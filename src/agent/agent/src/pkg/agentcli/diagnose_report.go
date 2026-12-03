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
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// minFreeDiskBytes 定义工作目录磁盘低余量告警阈值（1 GiB，与 CLI status 检查保持一致）。
const minFreeDiskBytes = 1024 * 1024 * 1024

// parseFirstCert 解析 PEM 格式证书文件中的第一张 X.509 证书，用于检测过期时间与主题。
func parseFirstCert(data []byte) (*x509.Certificate, error) {
	rest := data
	for len(rest) > 0 {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		return x509.ParseCertificate(block.Bytes)
	}
	return nil, fmt.Errorf("no CERTIFICATE PEM block found")
}

// EndpointProbeReport 描述单个网关地址的 DNS / TCP / TLS / HTTP 连通性与时钟偏移探测结构化结果。
type EndpointProbeReport struct {
	Label         string   `json:"label"`
	TargetHost    string   `json:"targetHost"`
	ResolvedIPs   []string `json:"resolvedIps,omitempty"`
	DNSLatencyMs  int64    `json:"dnsLatencyMs"`
	TCPLatencyMs  int64    `json:"tcpLatencyMs"`
	TLSLatencyMs  int64    `json:"tlsLatencyMs,omitempty"`
	HTTPLatencyMs int64    `json:"httpLatencyMs"`
	HTTPStatus    int      `json:"httpStatus,omitempty"`
	ViaProxy      string   `json:"viaProxy,omitempty"`
	ClockSkewSec  *int64   `json:"clockSkewSec,omitempty"`
	Healthy       bool     `json:"healthy"`
	Error         string   `json:"error,omitempty"`
}

// CertProbeReport 描述工作目录下 .cert 自定义证书的有效性状态。
type CertProbeReport struct {
	Exists   bool   `json:"exists"`
	Subject  string `json:"subject,omitempty"`
	NotAfter string `json:"notAfter,omitempty"`
	DaysLeft int    `json:"daysLeft,omitempty"`
	Expired  bool   `json:"expired,omitempty"`
	ParseErr string `json:"parseError,omitempty"`
}

// HostHealthReport 为 CLI 与 V2 diag.host_health 共用的宿主机体检结构化数据（对应 RFC §6.1 & §6.4）。
type HostHealthReport struct {
	WorkDir         string                `json:"workDir"`
	OS              string                `json:"os"`
	Arch            string                `json:"arch"`
	DiskFreeBytes   uint64                `json:"diskFreeBytes"`
	DiskTotalBytes  uint64                `json:"diskTotalBytes"`
	DiskLow         bool                  `json:"diskLow"`
	DiskWritable    bool                  `json:"diskWritable"`
	DiskWriteErr    string                `json:"diskWriteError,omitempty"`
	ProxyConfigured map[string]string     `json:"proxyConfigured,omitempty"`
	Cert            CertProbeReport       `json:"cert"`
	Endpoints       []EndpointProbeReport `json:"endpoints,omitempty"`
	LinuxOOMEvents  []string              `json:"linuxOomEvents,omitempty"`
	OOMUnsupported  bool                  `json:"oomUnsupported,omitempty"`
}

// CollectHostHealthReport 采集磁盘余量、目录可写性、网关四层至七层连通性、证书有效期、服务端时钟偏移与 Linux OOM 记录。
func CollectHostHealthReport(workDir string, checkGateway bool) HostHealthReport {
	rep := HostHealthReport{
		WorkDir: workDir,
		OS:      runtime.GOOS,
		Arch:    runtime.GOARCH,
	}

	if free, total, err := diskFreeBytes(workDir); err == nil {
		rep.DiskFreeBytes = free
		rep.DiskTotalBytes = total
		rep.DiskLow = free < minFreeDiskBytes
	}

	tmp, err := os.CreateTemp(workDir, ".diag_write_probe_*")
	if err != nil {
		rep.DiskWritable = false
		rep.DiskWriteErr = err.Error()
	} else {
		name := tmp.Name()
		_, wErr := tmp.WriteString("ok")
		_ = tmp.Close()
		_ = os.Remove(name)
		rep.DiskWritable = wErr == nil
		if wErr != nil {
			rep.DiskWriteErr = wErr.Error()
		}
	}

	httpProxy, _ := readProperty(workDir, "HTTP_PROXY")
	httpsProxy, _ := readProperty(workDir, "HTTPS_PROXY")
	noProxy, _ := readProperty(workDir, "NO_PROXY")
	if httpProxy != "" || httpsProxy != "" || noProxy != "" {
		rep.ProxyConfigured = map[string]string{
			"HTTP_PROXY":  httpProxy,
			"HTTPS_PROXY": httpsProxy,
			"NO_PROXY":    noProxy,
		}
	}

	certPath := filepath.Join(workDir, ".cert")
	rep.Cert = collectCertReport(certPath)

	if checkGateway {
		gateway, _ := readProperty(workDir, "landun.gateway")
		fileGateway, _ := readProperty(workDir, "landun.fileGateway")
		tlsCfg := loadCertIfExists(certPath)
		proxyFn := buildProxyFunc(httpProxy, httpsProxy, noProxy)
		if gateway != "" {
			rep.Endpoints = append(rep.Endpoints, probeEndpointStructured(
				"gateway",
				gateway,
				agentStatusPath,
				workDir,
				tlsCfg,
				proxyFn,
			))
		}
		if fileGateway != "" && fileGateway != gateway {
			rep.Endpoints = append(rep.Endpoints, probeEndpointStructured(
				"fileGateway",
				fileGateway,
				"/",
				workDir,
				tlsCfg,
				proxyFn,
			))
		}
	}

	if runtime.GOOS == "linux" {
		rep.LinuxOOMEvents = readLinuxDmesgOOM()
	} else {
		rep.OOMUnsupported = true
	}
	return rep
}

func collectCertReport(certPath string) CertProbeReport {
	data, err := os.ReadFile(certPath)
	if err != nil {
		return CertProbeReport{Exists: false}
	}
	cert, err := parseFirstCert(data)
	if err != nil {
		return CertProbeReport{Exists: true, ParseErr: err.Error()}
	}
	days := int(time.Until(cert.NotAfter).Hours() / 24)
	return CertProbeReport{
		Exists:   true,
		Subject:  cert.Subject.CommonName,
		NotAfter: cert.NotAfter.Format("2006-01-02"),
		DaysLeft: days,
		Expired:  time.Now().After(cert.NotAfter),
	}
}

func probeEndpointStructured(
	label, host, path, workDir string,
	tlsCfg *tls.Config,
	proxyFn func(*http.Request) (*url.URL, error),
) EndpointProbeReport {
	out := EndpointProbeReport{Label: label, TargetHost: host}
	baseURL := normalizeGateway(host)
	u, err := url.Parse(baseURL)
	if err != nil {
		out.Error = fmt.Sprintf("invalid url: %v", err)
		return out
	}
	out.TargetHost = u.Host

	start := time.Now()
	ips, err := net.LookupHost(u.Hostname())
	out.DNSLatencyMs = time.Since(start).Milliseconds()
	if err != nil || len(ips) == 0 {
		out.Error = fmt.Sprintf("dns lookup failed: %v", err)
		return out
	}
	out.ResolvedIPs = ips

	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	addr := net.JoinHostPort(ips[0], port)
	start = time.Now()
	conn, err := net.DialTimeout("tcp", addr, 4*time.Second)
	out.TCPLatencyMs = time.Since(start).Milliseconds()
	if err != nil {
		out.Error = fmt.Sprintf("tcp connect failed: %v", err)
		return out
	}

	if u.Scheme == "https" {
		cfg := &tls.Config{ServerName: u.Hostname()}
		if tlsCfg != nil && tlsCfg.RootCAs != nil {
			cfg.RootCAs = tlsCfg.RootCAs
		}
		start = time.Now()
		tlsConn := tls.Client(conn, cfg)
		_ = tlsConn.SetDeadline(time.Now().Add(4 * time.Second))
		err = tlsConn.Handshake()
		out.TLSLatencyMs = time.Since(start).Milliseconds()
		_ = tlsConn.Close()
		if err != nil {
			out.Error = fmt.Sprintf("tls handshake failed: %v", err)
			return out
		}
	} else {
		_ = conn.Close()
	}

	req, err := newProbeRequest(baseURL, path, workDir)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	if proxyURL, _ := proxyFn(req); proxyURL != nil {
		out.ViaProxy = proxyURL.Host
	}
	client := &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: stopProbeRedirect,
		Transport: &http.Transport{
			Proxy:           proxyFn,
			TLSClientConfig: tlsCfg,
		},
	}
	start = time.Now()
	resp, err := client.Do(req)
	out.HTTPLatencyMs = time.Since(start).Milliseconds()
	if err != nil {
		out.Error = fmt.Sprintf("http request failed: %v", err)
		return out
	}
	defer resp.Body.Close()
	out.HTTPStatus = resp.StatusCode
	out.Healthy = resp.StatusCode < 500

	if dateHdr := resp.Header.Get("Date"); dateHdr != "" {
		if srvTime, pErr := http.ParseTime(dateHdr); pErr == nil {
			skew := int64(time.Since(srvTime).Seconds())
			out.ClockSkewSec = &skew
		}
	}
	return out
}

func readLinuxDmesgOOM() []string {
	out, err := exec.Command("dmesg", "-T").CombinedOutput()
	if err != nil {
		out, err = exec.Command("dmesg").CombinedOutput()
		if err != nil {
			return nil
		}
	}
	lines := strings.Split(string(out), "\n")
	var matches []string
	for i := len(lines) - 1; i >= 0 && len(matches) < 10; i-- {
		lower := strings.ToLower(lines[i])
		if strings.Contains(lower, "out of memory") || strings.Contains(lower, "oom-killer") ||
			strings.Contains(lower, "killed process") {
			matches = append(matches, strings.TrimSpace(lines[i]))
		}
	}
	return matches
}

var _ = x509.SystemCertPool
