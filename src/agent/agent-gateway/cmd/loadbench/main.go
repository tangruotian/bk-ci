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

package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

// loadbench 为 M0 阶段压测工具，用于在单机或多机模拟大量并发 V2 Agent 建连、注册、接收 GOAWAY 迁移及响应 RPC。
func main() {
	wsURL := flag.String("url", "ws://127.0.0.1:8090/agent-v2/ws", "gateway ws endpoint")
	conns := flag.Int("conns", 1000, "number of simulated concurrent agent connections")
	ratePS := flag.Int("rate", 300, "connection ramp-up rate per second")
	hold := flag.Duration("hold", 30*time.Second, "duration to hold all connections active")
	projectID := flag.String("project", "bench-proj", "project id")
	secret := flag.String("secret", "bench-secret", "agent secret key")
	flag.Parse()

	var connected atomic.Int64
	var goaways atomic.Int64
	var failed atomic.Int64

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	interval := time.Second / time.Duration(max(1, *ratePS))
	var wg sync.WaitGroup
	// 建连计时截止到成功收到注册 ACK，不能把写出首帧当作可接单。
	var pending sync.WaitGroup
	latencies := make(chan time.Duration, *conns)
	start := time.Now()

	for i := 0; i < *conns; i++ {
		wg.Add(1)
		pending.Add(1)
		agentID := fmt.Sprintf("bench-agent-%06d", i)
		go func(aid string) {
			defer wg.Done()
			startConn := time.Now()
			var registered bool
			done := func() { registered = true; latencies <- time.Since(startConn); pending.Done() }
			if err := runSimAgent(ctx, *wsURL, *projectID, aid, *secret, &connected, &goaways, done); err != nil {
				failed.Add(1)
			}
			if !registered {
				pending.Done()
			}
		}(agentID)
		time.Sleep(interval)
	}

	pending.Wait()
	close(latencies)
	var samples []time.Duration
	for latency := range latencies {
		samples = append(samples, latency)
	}
	if len(samples) > 0 {
		slices.Sort(samples)
		log.Printf("[loadbench] registered=%d p50=%s p95=%s p99=%s", len(samples), samples[(len(samples)-1)*50/100], samples[(len(samples)-1)*95/100], samples[(len(samples)-1)*99/100])
	}
	log.Printf(
		"[loadbench] ramp-up finished in %v: active=%d failed=%d, holding for %v...",
		time.Since(start).Round(time.Millisecond), connected.Load(), failed.Load(), *hold,
	)
	time.Sleep(*hold)
	held := connected.Load()
	cancel()
	wg.Wait()
	log.Printf(
		"[loadbench] completed: held_active=%d goaways=%d failed=%d",
		held, goaways.Load(), failed.Load(),
	)
}

func runSimAgent(
	ctx context.Context,
	wsURL, projectID, agentID, secret string,
	connected, goaways *atomic.Int64,
	onRegistered func(),
) error {
	hdr := http.Header{}
	hdr.Set(tunnelv1.HeaderProjectID, projectID)
	hdr.Set(tunnelv1.HeaderAgentID, agentID)
	hdr.Set(tunnelv1.HeaderAgentSecret, secret)

	dialer := websocket.Dialer{
		ReadBufferSize:   1024,
		WriteBufferSize:  1024,
		HandshakeTimeout: 10 * time.Second,
	}
	c, _, err := dialer.DialContext(ctx, wsURL, hdr)
	if err != nil {
		return err
	}
	defer c.Close()

	regBytes, _ := proto.Marshal(&tunnelv1.RegisterRequest{
		AgentVersion:    "v2.0.0-bench",
		Os:              "linux",
		Arch:            "amd64",
		Hostname:        agentID,
		HostFingerprint: "fp-" + agentID,
		Transport:       tunnelv1.TransportModeWS,
	})
	rawEnv, _ := tunnelv1.MarshalEnvelope(&tunnelv1.Envelope{
		RequestId: "reg-1",
		Type:      tunnelv1.FrameType_REQ,
		Method:    tunnelv1.MethodSysRegister,
		Payload:   regBytes,
	})
	if err := c.WriteMessage(websocket.BinaryMessage, rawEnv); err != nil {
		return err
	}
	_ = c.SetReadDeadline(time.Now().Add(12 * time.Second))
	_, raw, err := c.ReadMessage()
	if err != nil {
		return err
	}
	ack, err := tunnelv1.UnmarshalEnvelope(raw)
	if err != nil || ack.Type != tunnelv1.FrameType_RESP || ack.RequestId != "reg-1" || ack.Code != tunnelv1.CodeOK {
		return fmt.Errorf("registration rejected")
	}
	_ = c.SetReadDeadline(time.Time{})
	connected.Add(1)
	defer connected.Add(-1)
	onRegistered()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()

	for {
		mt, msg, readErr := c.ReadMessage()
		if readErr != nil {
			if ctx.Err() == nil {
				return readErr
			}
			return nil
		}
		if mt != websocket.BinaryMessage {
			continue
		}
		env, decErr := tunnelv1.UnmarshalEnvelope(msg)
		if decErr != nil {
			continue
		}
		if env.Type == tunnelv1.FrameType_GOAWAY {
			goaways.Add(1)
			return nil
		}
		if env.Type == tunnelv1.FrameType_REQ {
			resp, _ := tunnelv1.NewJSONResp(env, tunnelv1.CodeOK, "", map[string]any{"ok": true})
			out, _ := tunnelv1.MarshalEnvelope(resp)
			_ = c.WriteMessage(websocket.BinaryMessage, out)
		}
	}
}
