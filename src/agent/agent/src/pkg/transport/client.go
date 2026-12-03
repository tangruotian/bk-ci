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
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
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

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"golang.org/x/net/http/httpproxy"
	"google.golang.org/protobuf/proto"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/api"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/ci"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/common/logs"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/job"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/kernel"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/localstate"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/upgrade"
	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/util/systemutil"
	"github.com/TencentBlueKing/bk-ci/agent/src/third_components"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

var (
	errWSBlockedByProxy = errors.New("websocket handshake rejected by proxy or server")
	errServerRetryAfter = errors.New("gateway requested retry-after backoff")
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
	WSProbeInterval  time.Duration
	ReadIdleTimeout  time.Duration
	MetricsInterval  time.Duration
	ForceLongPoll    bool
	CustomHTTPClient *http.Client
}

// Client 实现 suture.Service，负责维护端到 agent-gateway 的持久控制通道：
// - 主传输：WSS (/agent-v2/ws)，支持 .cert 私有证书与 HTTP(S)_PROXY；
// - 备传输：同一 Envelope 协议承载于 HTTPS 长轮询 (/agent-v2/session + poll + send)，WS 被代理拦截时自动切换；
// - 鉴权：首次握手传 secret 头，之后仅在内存中保存 Ed25519 Session Token 供零回源重连；
// - 稳定性：任何网络错误只进入退避重连（首次意外断连 1s~10s 随机抖动），绝不调用 os.Exit 终止进程。
type Client struct {
	opts       Options
	registry   *kernel.Registry
	dispatcher *kernel.Dispatcher
	state      *localstate.Store
	ciAdapter  *ci.Adapter

	tokenMu           sync.RWMutex
	sessionToken      string
	tokenExpireUnixMs int64

	activeSendMu sync.RWMutex
	activeSendFn func(*tunnelv1.Envelope) error

	preferLongPoll   bool
	wsDegradeReason  string
	lastWSProbe      time.Time
	quickDropCounter int

	metricsTriggerCh chan struct{}
	lastDeleteCheck  time.Time
	outboxCursor     int
	retryCursor      int
	retrySlots       chan struct{}
	retrying         sync.Map
	goAwayDelay      atomic.Int64 // >0 表示刚收到 GOAWAY 计算出的本次重连等待毫秒数
}

// NewClient 创建 V2 传输客户端实例。
func NewClient(
	opts Options,
	registry *kernel.Registry,
	dispatcher *kernel.Dispatcher,
	state *localstate.Store,
	ciAdapter *ci.Adapter,
) *Client {
	if opts.WSProbeInterval <= 0 {
		opts.WSProbeInterval = 30 * time.Minute
	}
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
		state:            state,
		ciAdapter:        ciAdapter,
		preferLongPoll:   opts.ForceLongPoll,
		metricsTriggerCh: make(chan struct{}, 1),
		retrySlots:       make(chan struct{}, 4),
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

		// 若处于长轮询降级模式且距上次试探已满 30 分钟，自动尝试切回 WSS 主传输。
		if c.preferLongPoll && !c.opts.ForceLongPoll && time.Since(c.lastWSProbe) >= c.opts.WSProbeInterval {
			c.preferLongPoll = false
			c.lastWSProbe = time.Now()
		}

		connStart := time.Now()
		var runErr error
		if c.preferLongPoll {
			runErr = c.runLongPollSession(ctx)
		} else {
			runErr = c.runWSSession(ctx)
			if err := c.evaluateWSFailure(runErr, time.Since(connStart)); err {
				c.preferLongPoll = true
				c.lastWSProbe = time.Now()
				// 切换长轮询时无需漫长退避，立即尝试备用传输
				continue
			}
		}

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
			c.currentModeLabel(), runErr, delay.Round(time.Millisecond))

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (c *Client) currentModeLabel() string {
	if c.preferLongPoll {
		return tunnelv1.TransportModeLongPoll
	}
	return tunnelv1.TransportModeWS
}

func (c *Client) evaluateWSFailure(err error, lived time.Duration) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errWSBlockedByProxy) {
		c.wsDegradeReason = err.Error()
		return true
	}
	if lived < 10*time.Second {
		c.quickDropCounter++
		if c.quickDropCounter >= 3 {
			c.wsDegradeReason = "ws_dropped_within_10s_3_times"
			c.quickDropCounter = 0
			return true
		}
	} else {
		c.quickDropCounter = 0
	}
	return false
}

func (c *Client) computeBackoffDelay(attempt int, err error) time.Duration {
	if gaMs := c.goAwayDelay.Swap(0); gaMs > 0 {
		return time.Duration(gaMs) * time.Millisecond
	}
	var ra retryAfterError
	if errors.As(err, &ra) && ra.delay > 0 {
		jitter := time.Duration(rand.Int64N(int64(2 * time.Second)))
		return ra.delay + jitter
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

// SendEvent 通过当前活跃连接异步上报单向事件（如离线发件箱补发、状态更新）；若当前未连上则返回错误保留在发件箱。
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
	defer wsConn.Close()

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
		bgWg.Wait()
	}()

	highCh := make(chan []byte, 128)
	lowCh := make(chan []byte, 256)
	sendFn := func(env *tunnelv1.Envelope) error {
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

	// 启动单写协程（优先消费高优先级控制/响应帧）
	writeErrCh := make(chan error, 1)
	go func() {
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
	if err := sendFn(c.buildRegisterEnvelope(tunnelv1.TransportModeWS)); err != nil {
		return err
	}

	readErrCh := make(chan error, 1)
	go func() {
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
			go c.dispatcher.DispatchEnvelope(sessionCtx, env, sendFn)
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

	metricsSec, err := c.applyRegisterAck(regResp)
	if err != nil {
		return err
	}
	close(ready)
	c.wsDegradeReason = ""
	c.setActiveSender(sendFn)
	defer c.setActiveSender(nil)

	logs.Infof("v2 websocket session active (metricsInterval=%ds)", metricsSec)
	bgWg.Add(1)
	go func() {
		defer bgWg.Done()
		c.activeBackgroundLoop(sessionCtx, time.Duration(metricsSec)*time.Second)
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
	lpCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	err := c.probeSession(lpCtx)
	cancel()
	if err == nil || c.opts.ForceLongPoll {
		return err
	}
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
		return fmt.Errorf("gateway authentication failed (session: %v, WS: %w)", err, wsErr)
	}
	_ = conn.Close()
	return nil
}

func (c *Client) probeSession(ctx context.Context) error {
	endpoint, err := c.resolveEndpointURL("/agent-v2/session", false)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header = c.buildAuthHeaders(true)
	client := *c.httpClient()
	client.CheckRedirect = rejectRedirect
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var session tunnelv1.LongPollSessionResp
	if resp.StatusCode != http.StatusOK ||
		json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&session) != nil ||
		session.SID == "" ||
		session.SessionToken == "" {
		return fmt.Errorf("invalid gateway session (HTTP %d)", resp.StatusCode)
	}
	return nil
}

func rejectRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (c *Client) runLongPollSession(ctx context.Context) error {
	httpClient := c.httpClient()
	sessURL, err := c.resolveEndpointURL("/agent-v2/session", false)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sessURL, nil)
	if err != nil {
		return err
	}
	req.Header = c.buildAuthHeaders(false)
	resp, err := httpClient.Do(req)
	if err == nil && resp.StatusCode == http.StatusUnauthorized && c.hasToken() {
		_ = resp.Body.Close()
		c.clearToken()
		req, _ = http.NewRequestWithContext(ctx, http.MethodPost, sessURL, nil)
		req.Header = c.buildAuthHeaders(true)
		resp, err = httpClient.Do(req)
	}
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusServiceUnavailable {
		return parseRetryAfter(resp)
	}
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized {
			c.checkDeleted(ctx)
		}
		return fmt.Errorf("longpoll session create status %d", resp.StatusCode)
	}
	var lpSess tunnelv1.LongPollSessionResp
	if err := json.NewDecoder(resp.Body).Decode(&lpSess); err != nil {
		return err
	}
	c.setToken(lpSess.SessionToken, lpSess.TokenExpireUnixMs)

	var bgWg sync.WaitGroup
	sessionCtx, sessionCancel := context.WithCancel(ctx)
	defer func() {
		sessionCancel()
		bgWg.Wait()
	}()

	// 到期主动结束长轮询，交给外层选择 WS。强制长轮询不参与试探。
	if !c.opts.ForceLongPoll && c.opts.WSProbeInterval > 0 && !c.lastWSProbe.IsZero() {
		timer := time.AfterFunc(time.Until(c.lastWSProbe.Add(c.opts.WSProbeInterval)), sessionCancel)
		defer timer.Stop()
	}
	var sendSeq atomic.Uint64
	var sendMu sync.Mutex
	sendURLBase, _ := c.resolveEndpointURL("/agent-v2/send", false)
	pollURLBase, _ := c.resolveEndpointURL("/agent-v2/poll", false)

	sendFn := func(env *tunnelv1.Envelope) error {
		raw, mErr := tunnelv1.MarshalEnvelope(env)
		if mErr != nil {
			return mErr
		}
		sendMu.Lock()
		defer sendMu.Unlock()
		// 未确认的上行序号不可跳过。失败时关闭会话，让重连和持久化发件箱重放。
		confirmed := false
		defer func() {
			if !confirmed {
				sessionCancel()
			}
		}()
		seq := sendSeq.Add(1)
		body, _ := json.Marshal(tunnelv1.LongPollSendReq{
			Items: []tunnelv1.LongPollItem{{Seq: seq, Envelope: raw}},
		})
		sReq, rErr := http.NewRequestWithContext(
			sessionCtx, http.MethodPost, sendURLBase+"?sid="+url.QueryEscape(lpSess.SID), bytes.NewReader(body),
		)
		if rErr != nil {
			return rErr
		}
		sReq.Header.Set("Content-Type", "application/json")
		sReq.Header.Set(tunnelv1.HeaderAuthorization, "Bearer "+c.getToken())
		sResp, doErr := httpClient.Do(sReq)
		if doErr != nil {
			return doErr
		}
		defer sResp.Body.Close()
		if sResp.StatusCode != http.StatusOK {
			return fmt.Errorf("longpoll send status %d", sResp.StatusCode)
		}
		var ack tunnelv1.LongPollSendResp
		if err := json.NewDecoder(sResp.Body).Decode(&ack); err != nil || ack.Ack != seq {
			return fmt.Errorf("longpoll seq %d not acknowledged", seq)
		}
		confirmed = true
		return nil
	}

	modeTag := tunnelv1.TransportModeLongPoll
	if c.wsDegradeReason != "" {
		modeTag = modeTag + ":" + c.wsDegradeReason
	}
	if err := sendFn(c.buildRegisterEnvelope(modeTag)); err != nil {
		return err
	}

	var lastAck uint64
	registered := false
	for {
		if sessionCtx.Err() != nil {
			return sessionCtx.Err()
		}
		pURL := fmt.Sprintf("%s?sid=%s&ack=%d", pollURLBase, url.QueryEscape(lpSess.SID), lastAck)
		pReq, rErr := http.NewRequestWithContext(sessionCtx, http.MethodGet, pURL, nil)
		if rErr != nil {
			return rErr
		}
		pReq.Header.Set(tunnelv1.HeaderAuthorization, "Bearer "+c.getToken())
		pResp, pErr := httpClient.Do(pReq)
		if pErr != nil {
			return pErr
		}
		if pResp.StatusCode == http.StatusGone {
			_ = pResp.Body.Close()
			return fmt.Errorf("longpoll session 410 gone")
		}
		if pResp.StatusCode != http.StatusOK {
			status := pResp.StatusCode
			_ = pResp.Body.Close()
			return fmt.Errorf("longpoll poll status %d", status)
		}
		var batch tunnelv1.LongPollPollResp
		decErr := json.NewDecoder(pResp.Body).Decode(&batch)
		_ = pResp.Body.Close()
		if decErr != nil {
			return decErr
		}

		for _, item := range batch.Items {
			if item.Seq <= lastAck {
				continue
			}
			lastAck = item.Seq
			env, uErr := tunnelv1.UnmarshalEnvelope(item.Envelope)
			if uErr != nil {
				continue
			}
			if !registered && env.Method == tunnelv1.MethodSysRegister && env.Type == tunnelv1.FrameType_RESP {
				metricsSec, aErr := c.applyRegisterAck(env)
				if aErr != nil {
					return aErr
				}
				registered = true
				c.setActiveSender(sendFn)
				defer c.setActiveSender(nil)
				logs.Infof("v2 longpoll session active (sid=%s)", lpSess.SID)
				bgWg.Add(1)
				go func() {
					defer bgWg.Done()
					c.activeBackgroundLoop(sessionCtx, time.Duration(metricsSec)*time.Second)
				}()
				continue
			}
			if c.handleSystemControlFrame(env) {
				sessionCancel()
				return nil
			}
			bgWg.Add(1)
			go func(e *tunnelv1.Envelope) {
				defer bgWg.Done()
				c.dispatcher.DispatchEnvelope(sessionCtx, e, sendFn)
			}(env)
		}
	}
}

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
	if env.Method == tunnelv1.MethodSysStateAck && c.state != nil {
		var key string
		if json.Unmarshal(env.Payload, &key) == nil && key != "" && !strings.HasPrefix(key, "finish-") {
			if err := c.state.AckOutbox(key); err != nil {
				logs.Warnf("state ack: %v", err)
			}
		}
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
	if ack.SessionToken != "" {
		c.setToken(ack.SessionToken, ack.TokenExpireUnixMs)
	}
	if len(ack.InitialConfigJson) > 0 && c.ciAdapter != nil {
		var cfg tunnelv1.ConfigUpdatePayload
		if json.Unmarshal(ack.InitialConfigJson, &cfg) == nil {
			c.ciAdapter.ApplyServerConfig(cfg, true)
		}
	}
	sec := ack.MetricsIntervalSec
	if sec <= 0 {
		sec = int32(c.opts.MetricsInterval / time.Second)
	}
	return sec, nil
}

func (c *Client) activeBackgroundLoop(ctx context.Context, metricsInterval time.Duration) {
	c.flushOutbox()
	c.reportMetricsOnce()

	metricsTicker := time.NewTicker(metricsInterval)
	outboxTicker := time.NewTicker(15 * time.Second)
	defer metricsTicker.Stop()
	defer outboxTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-c.metricsTriggerCh:
			c.reportMetricsOnce()
		case <-metricsTicker.C:
			c.reportMetricsOnce()
		case <-outboxTicker.C:
			c.flushOutbox()
		}
	}
}

func (c *Client) flushOutbox() {
	if c.state == nil {
		return
	}
	// 本地发件箱有容量上限。轮换起点，避免旧事件等待 ACK 时占满整个批次。
	items, err := c.state.ListPendingOutbox(math.MaxInt)
	if err != nil || len(items) == 0 {
		return
	}
	start := c.retryCursor % len(items)
	for i, scheduled := 0, 0; i < len(items) && scheduled < cap(c.retrySlots); i++ {
		ev := items[(start+i)%len(items)]
		if !isHTTPRetry(ev) {
			continue
		}
		if _, busy := c.retrying.LoadOrStore(ev.IdempotencyKey, true); busy {
			continue
		}
		select {
		case c.retrySlots <- struct{}{}:
			scheduled++
			c.retryCursor = (start + i + 1) % len(items)
			go c.retryHTTP(ev)
		default:
			c.retrying.Delete(ev.IdempotencyKey)
			scheduled = cap(c.retrySlots)
		}
	}
	start = c.outboxCursor % len(items)
	for i, sent := 0, 0; i < len(items) && sent < 50; i++ {
		ev := items[(start+i)%len(items)]
		if isHTTPRetry(ev) {
			continue
		}
		c.outboxCursor = (start + i + 1) % len(items)
		if err := c.SendEvent(tunnelv1.MethodSysStateReport, ev); err != nil {
			return
		}
		sent++
	}
}

func isHTTPRetry(ev tunnelv1.StateReportPayload) bool {
	return ev.EventType == localstate.OutboxPipelineRetry || ev.EventType == localstate.OutboxFinishRetry
}

func (c *Client) retryHTTP(ev tunnelv1.StateReportPayload) {
	defer func() { c.retrying.Delete(ev.IdempotencyKey); <-c.retrySlots }()
	if ev.EventType == localstate.OutboxPipelineRetry {
		var resp api.PipelineResponse
		if json.Unmarshal(ev.Body, &resp) == nil {
			res, err := api.UpdatePipelineStatus(&resp)
			if err == nil && res != nil && res.IsOk() && res.Data == true {
				_ = c.state.AckOutbox(ev.IdempotencyKey)
			}
		}
		return
	}
	var info api.ThirdPartyBuildWithStatus
	if json.Unmarshal(ev.Body, &info) == nil {
		res, err := api.WorkerBuildFinish(&info)
		if err == nil && res != nil && !res.IsNotOk() {
			_ = c.state.AckOutbox(ev.IdempotencyKey)
		}
	}
}

func (c *Client) reportMetricsOnce() {
	limits := config.Snapshot()
	if config.GAgentConfig == nil {
		return
	}
	var normalTasks []api.ThirdPartyTaskInfo
	for _, info := range job.GBuildManager.GetInstances() {
		normalTasks = append(normalTasks, api.ThirdPartyTaskInfo{
			ProjectId: info.ProjectId,
			BuildId:   info.BuildId,
			VmSeqId:   info.VmSeqId,
			Workspace: info.Workspace,
		})
	}
	normalJSON, _ := json.Marshal(normalTasks)
	dockerJSON, _ := json.Marshal(job.GBuildDockerManager.GetInstances())
	propsJSON, _ := json.Marshal(collectPropsInfo())

	var hostName, agentIP string
	if config.GAgentEnv != nil {
		hostName = config.GAgentEnv.HostName
		agentIP = config.GAgentEnv.GetAgentIp()
	}
	var workerVer string
	if third_components.Worker != nil {
		workerVer = third_components.Worker.GetVersion()
	}

	_ = c.SendEvent(tunnelv1.MethodSysMetricsReport, tunnelv1.MetricsReportPayload{
		ReportedUnixMs:          time.Now().UnixMilli(),
		AgentVersion:            config.AgentVersion,
		WorkerVersion:           workerVer,
		HostName:                hostName,
		AgentIP:                 agentIP,
		ParallelTaskCount:       limits.ParallelTaskCount,
		DockerParallelTaskCount: limits.DockerParallelTaskCount,
		NormalTasks:             normalJSON,
		DockerTasks:             dockerJSON,
		Props:                   propsJSON,
	})
}

func (c *Client) buildRegisterEnvelope(transportLabel string) *tunnelv1.Envelope {
	refs, regHash := c.registry.RefsAndHash()
	var normalTasks []api.ThirdPartyTaskInfo
	for _, info := range job.GBuildManager.GetInstances() {
		normalTasks = append(normalTasks, api.ThirdPartyTaskInfo{
			ProjectId: info.ProjectId,
			BuildId:   info.BuildId,
			VmSeqId:   info.VmSeqId,
			Workspace: info.Workspace,
		})
	}
	runningJSON, _ := json.Marshal(map[string]any{
		"normalTasks": normalTasks,
		"dockerTasks": job.GBuildDockerManager.GetInstances(),
	})
	propsJSON, _ := json.Marshal(collectPropsInfo())

	var hostName, agentIP, startedUser, workerVer string
	if config.GAgentEnv != nil {
		hostName = config.GAgentEnv.HostName
		agentIP = config.GAgentEnv.GetAgentIp()
	}
	if u := systemutil.GetCurrentUser(); u != nil {
		startedUser = u.Username
	}
	if third_components.Worker != nil {
		workerVer = third_components.Worker.GetVersion()
	}

	regBytes, _ := proto.Marshal(&tunnelv1.RegisterRequest{
		AgentVersion:      config.AgentVersion,
		WorkerVersion:     workerVer,
		Os:                runtime.GOOS,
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
		Transport:         transportLabel,
	})
	return &tunnelv1.Envelope{
		RequestId: uuid.NewString(),
		Type:      tunnelv1.FrameType_REQ,
		Method:    tunnelv1.MethodSysRegister,
		Payload:   regBytes,
	}
}

func collectPropsInfo() api.AgentPropsInfo {
	var jdkVer []string
	if third_components.Jdk != nil {
		_ = third_components.Jdk.Jdk17.SyncJdkVersion()
		jdkVer = third_components.Jdk.Jdk17.GetVersion()
	}
	_ = upgrade.SyncDockerInitFileMd5()
	var osVer string
	if config.GAgentEnv != nil {
		osVer = config.GAgentEnv.OsVersion
	}
	return api.AgentPropsInfo{
		Arch:       runtime.GOARCH,
		JdkVersion: jdkVer,
		DockerInitFileMd5: api.DockerInitFileInfo{
			FileMd5:     upgrade.DockerFileMd5.Md5,
			NeedUpgrade: upgrade.DockerFileMd5.NeedUpgrade,
		},
		OsVersion: osVer,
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
	if !forceSecret {
		if tok := c.getToken(); tok != "" {
			hdr.Set(tunnelv1.HeaderAuthorization, "Bearer "+tok)
			return hdr
		}
	}
	if config.GAgentConfig != nil {
		hdr.Set(tunnelv1.HeaderProjectID, config.GAgentConfig.ProjectId)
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

	var httpP, httpsP, noP string
	if config.GAgentConfig != nil {
		proxies := config.GAgentConfig.GetPersistedProxyEnvs()
		httpP = proxies[config.KeyHTTPProxy]
		httpsP = proxies[config.KeyHTTPSProxy]
		noP = proxies[config.KeyNOProxy]
	}
	if httpP == "" && httpsP == "" {
		return tlsCfg, http.ProxyFromEnvironment
	}
	pCfg := &httpproxy.Config{
		HTTPProxy:  httpP,
		HTTPSProxy: httpsP,
		NoProxy:    noP,
	}
	fn := pCfg.ProxyFunc()
	return tlsCfg, func(r *http.Request) (*url.URL, error) {
		return fn(r.URL)
	}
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

var _ = errServerRetryAfter
var _ = io.EOF
