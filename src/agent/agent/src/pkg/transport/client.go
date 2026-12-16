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

package transport

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/util/httputil"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/api"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/ci"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/common/logs"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/job"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/kernel"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/upgrade"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/util/systemutil"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

var (
	errWSBlockedByProxy = errors.New("websocket handshake rejected by proxy or server")
)

type retryAfterError struct {
	delay time.Duration
}

func (e retryAfterError) Error() string {
	return fmt.Sprintf("retry after %v", e.delay)
}

// Options 配置 V2 端云传输客户端的网关地址、定时参数与测试钩子。
type Options struct {
	WorkDir          string
	GatewayHTTPBase  string
	ReadIdleTimeout  time.Duration
	MetricsInterval  time.Duration
	CustomHTTPClient *http.Client
}

// Client 实现 suture.Service，负责维护端到 agent-gateway 的持久控制通道：
// 仅使用 WebSocket，首次使用 secret 握手，重连可使用内存中的短期令牌。
// - 稳定性：任何网络错误只进入退避重连（首次意外断连 1s~10s 随机抖动），绝不调用 os.Exit 终止进程。
type Client struct {
	opts       Options
	registry   *kernel.Registry
	dispatcher *kernel.Dispatcher
	ciAdapter  *ci.Adapter

	tokenMu           sync.RWMutex
	sessionToken      string
	tokenExpireUnixMs int64

	activeSendMu sync.RWMutex
	activeSendFn func(*tunnelv1.Envelope) error

	metricsTriggerCh chan struct{}
	lastDeleteCheck  time.Time
	goAwayDelay      atomic.Int64 // >0 表示刚收到 GOAWAY 计算出的本次重连等待毫秒数
}

// NewClient 创建 V2 传输客户端实例。
func NewClient(
	opts Options,
	registry *kernel.Registry,
	dispatcher *kernel.Dispatcher,
	ciAdapter *ci.Adapter,
) *Client {
	if opts.ReadIdleTimeout <= 0 {
		opts.ReadIdleTimeout = 90 * time.Second
	}
	if opts.MetricsInterval <= 0 {
		opts.MetricsInterval = 60 * time.Second
	}
	c := &Client{
		opts:             opts,
		registry:         registry,
		dispatcher:       dispatcher,
		ciAdapter:        ciAdapter,
		metricsTriggerCh: make(chan struct{}, 1),
	}
	return c
}

// TriggerMetricsReport 通知当前活跃连接立即推送一次最新运行构建列表与负载快照。
func (c *Client) TriggerMetricsReport() {
	select {
	case c.metricsTriggerCh <- struct{}{}:
	default:
	}
}

// Serve 实现 suture.Service 主循环，管理 CONNECTING -> ACTIVE -> BACKOFF 状态转换。
func (c *Client) Serve(ctx context.Context) error {
	attempt := 0
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		connStart := time.Now()
		runErr := c.runWSSession(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		// 计算下一次重连退避时间：优先遵守 GOAWAY 随机窗口与服务端 503 Retry-After，
		// 其余意外断连首次采用 1s~10s 全随机抖动削平 OpenResty reload 尖峰，之后指数退避至 30s。
		delay := c.computeBackoffDelay(attempt, runErr)
		if time.Since(connStart) > 30*time.Second {
			attempt = 0
		} else {
			attempt++
		}
		logs.Warnf("v2 transport disconnected (mode=%s, err=%v), reconnecting in %v",
			tunnelv1.TransportModeWS, runErr, delay.Round(time.Millisecond))

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (c *Client) computeBackoffDelay(attempt int, err error) time.Duration {
	if gaMs := c.goAwayDelay.Swap(0); gaMs > 0 {
		return time.Duration(gaMs) * time.Millisecond
	}
	var ra retryAfterError
	if errors.As(err, &ra) && ra.delay > 0 {
		// 持续 503 时逐步拉开重连，仍遵守服务端要求的最短等待时间。
		floor := time.Duration(min(15, 1<<min(attempt, 4))) * time.Second
		jitter := time.Duration(rand.Int64N(int64(max(2*time.Second, floor))))
		return max(ra.delay, floor) + jitter
	}
	if attempt == 0 {
		// 首次意外断连在 [1s, 10s] 内全随机抖动（RFC §5.4 & §6.2）
		return time.Second + time.Duration(rand.Int64N(int64(9*time.Second)))
	}
	maxSec := 1 << min(attempt, 5)
	if maxSec > 30 {
		maxSec = 30
	}
	base := time.Duration(maxSec) * time.Second
	return time.Second + time.Duration(rand.Int64N(int64(base)))
}

// SendEvent 通过当前连接发送事件，断线期间不积压。
func (c *Client) SendEvent(method string, payload any) error {
	c.activeSendMu.RLock()
	fn := c.activeSendFn
	c.activeSendMu.RUnlock()
	if fn == nil {
		return fmt.Errorf("v2 transport not active")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return fn(&tunnelv1.Envelope{
		RequestId:     uuid.NewString(),
		Type:          tunnelv1.FrameType_EVENT,
		Method:        method,
		PayloadIsJson: true,
		Payload:       raw,
	})
}

func (c *Client) setActiveSender(fn func(*tunnelv1.Envelope) error) {
	c.activeSendMu.Lock()
	c.activeSendFn = fn
	c.activeSendMu.Unlock()
}

func (c *Client) runWSSession(ctx context.Context) error {
	wsURL, err := c.resolveEndpointURL("/agent-v2/ws", true)
	if err != nil {
		return err
	}
	tlsCfg, proxyFn := c.buildTLSAndProxy()
	dialer := websocket.Dialer{
		Proxy:            proxyFn,
		TLSClientConfig:  tlsCfg,
		HandshakeTimeout: 10 * time.Second,
		ReadBufferSize:   2048,
		WriteBufferSize:  2048,
	}

	wsConn, resp, err := dialer.DialContext(ctx, wsURL, c.buildAuthHeaders(false))
	if err != nil && resp != nil && resp.StatusCode == http.StatusUnauthorized && c.hasToken() {
		// 内存 Token 过期或网关密钥轮换失效时清空 Token 并立刻退回首次 secret 握手重试一次
		c.clearToken()
		wsConn, resp, err = dialer.DialContext(ctx, wsURL, c.buildAuthHeaders(true))
	}
	if err != nil {
		if resp != nil {
			if resp.StatusCode == http.StatusServiceUnavailable {
				return parseRetryAfter(resp)
			}
			if resp.StatusCode == http.StatusUnauthorized {
				c.checkDeleted(ctx)
			}
			if resp.StatusCode == http.StatusBadRequest ||
				resp.StatusCode == http.StatusForbidden ||
				resp.StatusCode == http.StatusBadGateway ||
				resp.StatusCode == http.StatusMethodNotAllowed {
				return fmt.Errorf("%w: status=%d", errWSBlockedByProxy, resp.StatusCode)
			}
		}
		if strings.Contains(strings.ToLower(err.Error()), "bad handshake") {
			return fmt.Errorf("%w: %v", errWSBlockedByProxy, err)
		}
		return err
	}

	wsConn.SetReadLimit(tunnelv1.MaxEnvelopeBytes + 4096)
	_ = wsConn.SetReadDeadline(time.Now().Add(c.opts.ReadIdleTimeout))
	wsConn.SetPingHandler(func(appData string) error {
		_ = wsConn.SetReadDeadline(time.Now().Add(c.opts.ReadIdleTimeout))
		return wsConn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(5*time.Second))
	})

	var bgWg sync.WaitGroup
	sessionCtx, sessionCancel := context.WithCancel(ctx)
	defer func() {
		sessionCancel()
		_ = wsConn.Close()
		bgWg.Wait()
	}()

	highCh := make(chan []byte, 128)
	lowCh := make(chan []byte, 256)
	writeFrame := func(env *tunnelv1.Envelope) error {
		raw, mErr := tunnelv1.MarshalEnvelope(env)
		if mErr != nil {
			return mErr
		}
		target := lowCh
		if tunnelv1.IsHighPriorityFrame(env) {
			target = highCh
		}
		select {
		case <-sessionCtx.Done():
			return sessionCtx.Err()
		case target <- raw:
			return nil
		}
	}

	wait := &buildWait{send: writeFrame, retry: time.NewTimer(time.Hour)}
	wait.retry.Stop()
	defer wait.retry.Stop()
	sendFn := func(env *tunnelv1.Envelope) error {
		// 同一个高优先级写队列，最后一个槽位的撤销必须先于接单 ACK 到达。
		if env.Type == tunnelv1.FrameType_RESP && (env.Method == tunnelv1.MethodCIBuildStart || env.Method == tunnelv1.MethodCIUpgradeStart) {
			wait.refresh()
		}
		return writeFrame(env)
	}

	// 启动单写协程（优先消费高优先级控制/响应帧）
	writeErrCh := make(chan error, 1)
	bgWg.Add(1)
	go func() {
		defer bgWg.Done()
		for {
			select {
			case <-sessionCtx.Done():
				return
			case raw := <-highCh:
				_ = wsConn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				if wErr := wsConn.WriteMessage(websocket.BinaryMessage, raw); wErr != nil {
					writeErrCh <- wErr
					sessionCancel()
					return
				}
				continue
			default:
			}

			select {
			case <-sessionCtx.Done():
				return
			case raw := <-highCh:
				_ = wsConn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				if wErr := wsConn.WriteMessage(websocket.BinaryMessage, raw); wErr != nil {
					writeErrCh <- wErr
					sessionCancel()
					return
				}
			case raw := <-lowCh:
				_ = wsConn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				if wErr := wsConn.WriteMessage(websocket.BinaryMessage, raw); wErr != nil {
					writeErrCh <- wErr
					sessionCancel()
					return
				}
			}
		}
	}()

	ackCh := make(chan *tunnelv1.Envelope, 1)
	ready := make(chan struct{})
	if err := sendFn(c.buildRegisterEnvelope()); err != nil {
		return err
	}

	readErrCh := make(chan error, 1)
	bgWg.Add(1)
	go func() {
		defer bgWg.Done()
		registered := false
		for {
			mt, raw, rErr := wsConn.ReadMessage()
			if rErr != nil {
				readErrCh <- rErr
				return
			}
			_ = wsConn.SetReadDeadline(time.Now().Add(c.opts.ReadIdleTimeout))
			if mt != websocket.BinaryMessage {
				continue
			}
			env, uErr := tunnelv1.UnmarshalEnvelope(raw)
			if uErr != nil {
				continue
			}
			if !registered && env.Method == tunnelv1.MethodSysRegister && env.Type == tunnelv1.FrameType_RESP {
				registered = true
				ackCh <- env
				// 配置应用完成后才将后续帧交给并发处理器。
				select {
				case <-ready:
				case <-sessionCtx.Done():
					return
				}
				continue
			}
			if c.handleSystemControlFrame(env) {
				sessionCancel()
				readErrCh <- nil
				return
			}
			if !registered {
				continue
			}
			if env.Method == tunnelv1.MethodCIBuildWait && env.Type == tunnelv1.FrameType_RESP {
				if env.Code == tunnelv1.CodeOK {
					wait.ack(env.RequestId)
				}
				continue
			}
			// 配置按到达顺序生效，切换会话前等待读协程退出，避免旧配置覆盖新注册。
			if env.Method == tunnelv1.MethodSysConfigUpdate {
				c.dispatcher.DispatchEnvelope(sessionCtx, env, sendFn)
				wait.refresh()
				continue
			}
			c.dispatcher.DispatchAsync(sessionCtx, env, sendFn)
		}
	}()

	var regResp *tunnelv1.Envelope
	select {
	case <-sessionCtx.Done():
		return sessionCtx.Err()
	case err := <-readErrCh:
		return err
	case err := <-writeErrCh:
		return err
	case <-time.After(12 * time.Second):
		return fmt.Errorf("sys.register ack timeout")
	case regResp = <-ackCh:
	}

	// Token 可在本地验签成功，但同步注册时后台可能已经删除机器。
	if regResp.Code == tunnelv1.CodeForbidden {
		c.clearToken()
		c.checkDeleted(ctx)
	}
	metricsSec, err := c.applyRegisterAck(regResp)
	if err != nil {
		return err
	}
	c.setActiveSender(sendFn)
	wait.refresh()
	close(ready)
	defer c.setActiveSender(nil)

	logs.Infof("v2 websocket session active (metricsInterval=%ds)", metricsSec)
	bgWg.Add(1)
	go func() {
		defer bgWg.Done()
		c.activeBackgroundLoop(sessionCtx, time.Duration(metricsSec)*time.Second, wait)
	}()

	select {
	case <-sessionCtx.Done():
		return nil
	case err := <-readErrCh:
		return err
	case err := <-writeErrCh:
		return err
	}
}

// 401 可能仅代表凭据无效。只在原状态接口鉴权并明确返回 DELETE 后才执行卸载。
func (c *Client) checkDeleted(ctx context.Context) {
	if time.Since(c.lastDeleteCheck) < time.Minute {
		return
	}
	c.lastDeleteCheck = time.Now()
	if c.confirmDeleted(ctx) {
		upgrade.UninstallAgent()
	}
}

func (c *Client) confirmDeleted(ctx context.Context) bool {
	if config.GAgentConfig == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	endpoint, err := c.resolveEndpointURL("/ms/environment/api/buildAgent/agent/thirdPartyAgent/status", false)
	if err != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false
	}
	for k, v := range config.GAgentConfig.GetAuthHeaderMap() {
		req.Header.Set(k, v)
	}
	client := *c.httpClient()
	client.CheckRedirect = rejectRedirect
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var result struct {
		Status *int
		Data   string
	}
	return resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result) == nil &&
		result.Status != nil && *result.Status == 0 && result.Data == config.AgentStatusDelete
}

// Probe 只验证认证握手。未注册的临时会话不写路由，不会踢掉现有 Agent。
func (c *Client) Probe(ctx context.Context) error {
	endpoint, urlErr := c.resolveEndpointURL("/agent-v2/ws", true)
	if urlErr != nil {
		return urlErr
	}
	tlsCfg, proxy := c.buildTLSAndProxy()
	dialer := websocket.Dialer{Proxy: proxy, TLSClientConfig: tlsCfg, HandshakeTimeout: 5 * time.Second}
	conn, resp, wsErr := dialer.DialContext(ctx, endpoint, c.buildAuthHeaders(true))
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if wsErr != nil {
		return fmt.Errorf("WebSocket authentication failed: %w", wsErr)
	}
	_ = conn.Close()
	return nil
}

func rejectRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (c *Client) handleSystemControlFrame(env *tunnelv1.Envelope) bool {
	if env.Type == tunnelv1.FrameType_GOAWAY {
		ga := &tunnelv1.GoAway{}
		_ = proto.Unmarshal(env.Payload, ga)
		minMs := int64(max(200, ga.ReconnectMinDelayMs))
		maxMs := int64(max(int32(minMs)+500, ga.ReconnectMaxDelayMs))
		chosen := minMs + rand.Int64N(maxMs-minMs+1)
		c.goAwayDelay.Store(chosen)
		logs.Infof("received gateway GOAWAY (%s), scheduled reconnect in %dms", ga.Reason, chosen)
		return true
	}
	if env.Method == tunnelv1.MethodSysTokenRefresh {
		var refresh tunnelv1.TokenRefreshPayload
		if json.Unmarshal(env.Payload, &refresh) == nil && refresh.SessionToken != "" {
			c.setToken(refresh.SessionToken, refresh.TokenExpireUnixMs)
		}
	}
	return false
}

func (c *Client) applyRegisterAck(env *tunnelv1.Envelope) (int32, error) {
	if env.Code == tunnelv1.CodeFingerprintConflict {
		// 检测到同一 agentId 多机重复安装互踢，进入 30 分钟长退避保护在线机器（RFC §4.3）
		c.goAwayDelay.Store(int64((30 * time.Minute) / time.Millisecond))
		return 0, fmt.Errorf("register rejected due to duplicate host fingerprint conflict (1012)")
	}
	if env.Code != tunnelv1.CodeOK {
		return 0, fmt.Errorf("register failed code=%d msg=%s", env.Code, env.ErrorMsg)
	}
	ack := &tunnelv1.RegisterAck{}
	if err := proto.Unmarshal(env.Payload, ack); err != nil {
		return 0, err
	}
	var cfg tunnelv1.ConfigUpdatePayload
	if err := json.Unmarshal(ack.InitialConfigJson, &cfg); err != nil || cfg.ParallelTaskCount == nil || cfg.DockerParallelTaskCount == nil {
		return 0, errors.New("registration missing initial concurrency configuration")
	}
	if c.ciAdapter != nil {
		c.ciAdapter.ApplyServerConfig(cfg)
	}
	if ack.SessionToken != "" {
		c.setToken(ack.SessionToken, ack.TokenExpireUnixMs)
	}
	sec := ack.MetricsIntervalSec
	if sec <= 0 {
		sec = int32(c.opts.MetricsInterval / time.Second)
	}
	return sec, nil
}

func (c *Client) activeBackgroundLoop(ctx context.Context, metricsInterval time.Duration, wait *buildWait) {
	// 注册已携带任务和机器信息，首次定时上报前只推送变化。
	metricsTicker := time.NewTicker(metricsInterval)
	defer metricsTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-wait.retry.C:
			wait.mu.Lock()
			wait.sendLocked()
			wait.mu.Unlock()
		case <-c.metricsTriggerCh:
			wait.refresh()
			c.reportMetricsOnce()
		case <-metricsTicker.C:
			wait.refresh()
			c.reportMetricsOnce()
		}
	}
}

func (c *Client) reportMetricsOnce() {
	limits := config.Snapshot()
	if config.GAgentConfig == nil {
		return
	}
	tasks := taskSnapshot(job.GBuildManager.TaskSnapshot(), job.GBuildDockerManager.GetInstances())
	versions := upgrade.CurrentVersions()
	propsJSON, _ := json.Marshal(collectPropsInfo(versions))

	var hostName, agentIP string
	if config.GAgentEnv != nil {
		hostName = config.GAgentEnv.HostName
		agentIP = config.GAgentEnv.GetAgentIp()
	}
	err := c.SendEvent(tunnelv1.MethodSysMetricsReport, tunnelv1.MetricsReportPayload{
		AppliedConfigHash:       c.ciAdapter.AppliedConfigHash(),
		ReportedUnixMs:          time.Now().UnixMilli(),
		AgentVersion:            config.AgentVersion,
		WorkerVersion:           versions.WorkerVersion,
		HostName:                hostName,
		AgentIP:                 agentIP,
		ParallelTaskCount:       limits.ParallelTaskCount,
		DockerParallelTaskCount: limits.DockerParallelTaskCount,
		NormalTasks:             tasks.normal,
		DockerTasks:             tasks.docker,
		NormalTaskCount:         tasks.normalCount,
		DockerTaskCount:         tasks.dockerCount,
		TasksTruncated:          tasks.truncated,
		Props:                   propsJSON,
	})
	if err != nil {
		logs.Warnf("v2 metrics send failed: %v", err)
	}
}

type taskReport struct {
	normal, docker           json.RawMessage
	normalCount, dockerCount int
	truncated                bool
}

// 注册和周期上报共用预算。普通任务先省略工作目录，超限时仅保留后台展示的前十条。
func taskSnapshot(normal []api.ThirdPartyTaskInfo, docker []api.ThirdPartyDockerTaskInfo) taskReport {
	const budget = tunnelv1.MaxEnvelopeBytes / 4
	t := taskReport{normalCount: len(normal), dockerCount: len(docker)}
	t.normal, _ = json.Marshal(normal)
	if len(t.normal) > budget {
		t.truncated = true
		// 使用快照副本，不能清空执行中的工作目录。
		normal = append([]api.ThirdPartyTaskInfo(nil), normal...)
		for i := range normal {
			normal[i].Workspace = ""
		}
		t.normal, _ = json.Marshal(normal)
	}
	t.docker, _ = json.Marshal(docker)
	if len(t.normal) > budget {
		t.normal = limitedTasks(normal, budget)
	}
	if len(t.docker) > budget {
		t.truncated = true
		t.docker = limitedTasks(docker, budget)
	}
	return t
}

func limitedTasks[T any](tasks []T, budget int) json.RawMessage {
	raw, _ := json.Marshal(tasks[:min(10, len(tasks))])
	if len(raw) > budget {
		return json.RawMessage("[]")
	}
	return raw
}

func (c *Client) buildRegisterEnvelope() *tunnelv1.Envelope {
	refs, regHash := c.registry.RefsAndHash()
	tasks := taskSnapshot(job.GBuildManager.TaskSnapshot(), job.GBuildDockerManager.GetInstances())
	limits := config.Snapshot()
	runningJSON, _ := json.Marshal(map[string]any{
		"parallelTaskCount":       limits.ParallelTaskCount,
		"dockerParallelTaskCount": limits.DockerParallelTaskCount,
		"normalTasks":             tasks.normal,
		"dockerTasks":             tasks.docker,
		"normalTaskCount":         tasks.normalCount,
		"dockerTaskCount":         tasks.dockerCount,
		"tasksTruncated":          tasks.truncated,
	})
	versions := upgrade.CurrentVersions()
	propsJSON, _ := json.Marshal(collectPropsInfo(versions))

	var hostName, agentIP, startedUser string
	if config.GAgentEnv != nil {
		hostName = config.GAgentEnv.HostName
		agentIP = config.GAgentEnv.GetAgentIp()
	}
	if u := systemutil.GetCurrentUser(); u != nil {
		startedUser = u.Username
	}

	regBytes, _ := proto.Marshal(&tunnelv1.RegisterRequest{
		AgentVersion:      config.AgentVersion,
		WorkerVersion:     versions.WorkerVersion,
		Os:                systemutil.GetOsName(),
		Arch:              runtime.GOARCH,
		Hostname:          hostName,
		AgentIp:           agentIP,
		InstallPath:       c.opts.WorkDir,
		StartedUser:       startedUser,
		PropsJson:         propsJSON,
		RunningBuildsJson: runningJSON,
		Capabilities:      refs,
		RegistryHash:      regHash,
		HostFingerprint:   computeHostFingerprint(c.opts.WorkDir),
		Transport:         tunnelv1.TransportModeWS,
	})
	return &tunnelv1.Envelope{
		RequestId: uuid.NewString(),
		Type:      tunnelv1.FrameType_REQ,
		Method:    tunnelv1.MethodSysRegister,
		Payload:   regBytes,
	}
}

func collectPropsInfo(versions api.UpgradeInfo) api.AgentPropsInfo {
	var osVer string
	if config.GAgentEnv != nil {
		osVer = config.GAgentEnv.OsVersion
	}
	return api.AgentPropsInfo{
		Arch:              runtime.GOARCH,
		JdkVersion:        versions.JdkVersion,
		DockerInitFileMd5: versions.DockerInitFileInfo,
		OsVersion:         osVer,
	}
}

func computeHostFingerprint(workDir string) string {
	candidates := []string{
		"/etc/machine-id",
		"/var/lib/dbus/machine-id",
	}
	var seed string
	for _, p := range candidates {
		if raw, err := os.ReadFile(p); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
			seed = strings.TrimSpace(string(raw))
			break
		}
	}
	if seed == "" {
		host, _ := os.Hostname()
		seed = host
	}
	sum := sha256.Sum256([]byte(seed + "|" + filepath.Clean(workDir)))
	return hex.EncodeToString(sum[:16])
}

func (c *Client) resolveEndpointURL(subpath string, isWS bool) (string, error) {
	base := strings.TrimSpace(c.opts.GatewayHTTPBase)
	if base == "" && config.GAgentConfig != nil {
		base = config.GetGateWay()
	}
	if base == "" {
		return "", fmt.Errorf("gateway base url is empty")
	}
	if !strings.Contains(base, "://") {
		base = "http://" + base
	}
	u, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil {
		return "", err
	}
	if isWS {
		if u.Scheme == "https" {
			u.Scheme = "wss"
		} else {
			u.Scheme = "ws"
		}
	}
	u.Path = strings.TrimRight(u.Path, "/") + subpath
	return u.String(), nil
}

func (c *Client) buildAuthHeaders(forceSecret bool) http.Header {
	hdr := http.Header{}
	if config.GAgentConfig != nil {
		hdr.Set(tunnelv1.HeaderProjectID, config.GAgentConfig.ProjectId)
	}
	if !forceSecret {
		if tok := c.getToken(); tok != "" {
			hdr.Set(tunnelv1.HeaderAuthorization, "Bearer "+tok)
			return hdr
		}
	}
	if config.GAgentConfig != nil {
		hdr.Set(tunnelv1.HeaderAgentID, config.GAgentConfig.AgentId)
		hdr.Set(tunnelv1.HeaderAgentSecret, config.GAgentConfig.SecretKey)
	}
	return hdr
}

func (c *Client) buildTLSAndProxy() (*tls.Config, func(*http.Request) (*url.URL, error)) {
	var tlsCfg *tls.Config
	if c.opts.WorkDir != "" {
		certFile := filepath.Join(c.opts.WorkDir, config.CertFilePath)
		if pemBytes, err := os.ReadFile(certFile); err == nil && len(pemBytes) > 0 {
			pool, poolErr := x509.SystemCertPool()
			if poolErr != nil || pool == nil {
				pool = x509.NewCertPool()
			}
			if pool.AppendCertsFromPEM(pemBytes) {
				tlsCfg = &tls.Config{RootCAs: pool}
			}
		}
	}

	return tlsCfg, httputil.ProxyFromAgentEnv
}

func (c *Client) httpClient() *http.Client {
	if c.opts.CustomHTTPClient != nil {
		return c.opts.CustomHTTPClient
	}
	tlsCfg, proxyFn := c.buildTLSAndProxy()
	return &http.Client{
		Timeout:       35 * time.Second,
		CheckRedirect: rejectRedirect,
		Transport: &http.Transport{
			Proxy:           proxyFn,
			TLSClientConfig: tlsCfg,
		},
	}
}

func (c *Client) setToken(tok string, expMs int64) {
	c.tokenMu.Lock()
	c.sessionToken = tok
	c.tokenExpireUnixMs = expMs
	c.tokenMu.Unlock()
}

func (c *Client) getToken() string {
	c.tokenMu.RLock()
	defer c.tokenMu.RUnlock()
	if c.sessionToken == "" {
		return ""
	}
	if c.tokenExpireUnixMs > 0 && time.Now().UnixMilli() >= c.tokenExpireUnixMs {
		return ""
	}
	return c.sessionToken
}

func (c *Client) hasToken() bool {
	return c.getToken() != ""
}

func (c *Client) clearToken() {
	c.tokenMu.Lock()
	c.sessionToken = ""
	c.tokenExpireUnixMs = 0
	c.tokenMu.Unlock()
}

func parseRetryAfter(resp *http.Response) error {
	if resp == nil {
		return retryAfterError{delay: 3 * time.Second}
	}
	if v := strings.TrimSpace(resp.Header.Get("Retry-After")); v != "" {
		if sec, err := strconv.Atoi(v); err == nil && sec > 0 {
			return retryAfterError{delay: time.Duration(sec) * time.Second}
		}
	}
	return retryAfterError{delay: 3 * time.Second}
}
