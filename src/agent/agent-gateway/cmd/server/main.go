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
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/api"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/auth"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/config"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/conn"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/events"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/route"
)

func main() {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		log.Fatalf("[agent-gateway] load config failed: %v", err)
	}

	var routeStore route.Store
	var redisCloser interface{ Close() error }
	if cfg.RedisAddr != "" {
		rs := route.NewRedisStore(cfg.RedisAddr, cfg.RedisPassword, cfg.RedisDB, cfg.RouteFallbackTTL)
		routeStore = rs
		redisCloser = rs
	} else {
		log.Printf("[agent-gateway] AGW_REDIS_ADDR empty, running with single-node memory route store")
		routeStore = route.NewMemoryStore()
	}
	if redisCloser != nil {
		defer func() { _ = redisCloser.Close() }()
	}

	var verifier auth.UpstreamVerifier
	var cfgFetcher conn.ConfigFetcher
	if cfg.EnvironmentBaseURL != "" {
		var jwt *auth.ServiceJWT
		if path := os.Getenv("AGW_SERVICE_JWT_KEY_FILE"); path != "" {
			_, portText, e := net.SplitHostPort(cfg.ListenAddr)
			port, parseErr := strconv.Atoi(portText)
			if e != nil || parseErr != nil {
				log.Fatal("invalid gateway listen address")
			}
			jwt, err = auth.NewServiceJWT(path, os.Getenv("POD_IP"), os.Getenv("AGW_SERVICE_PROFILE"), port)
			if err != nil {
				log.Fatalf("service JWT initialization failed: %v", err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go jwt.Run(ctx)
		}
		verifier = auth.NewHTTPUpstreamVerifier(cfg.EnvironmentBaseURL, cfg.ServiceToken, jwt)
		cfgFetcher = conn.NewHTTPConfigFetcher(cfg.EnvironmentBaseURL, cfg.ServiceToken, jwt)
	}

	var eventSink events.Sink
	if cfg.AMQPURL != "" {
		eventSink = events.NewAMQPSink(cfg.AMQPURL, cfg.MQExchange, cfg.MQRoutingKey)
	}

	srv, err := api.NewGatewayServer(cfg, api.Dependencies{
		Routes:        routeStore,
		Verifier:      verifier,
		ConfigFetcher: cfgFetcher,
		EventSink:     eventSink,
	})
	if err != nil {
		log.Fatalf("[agent-gateway] init server failed: %v", err)
	}

	leaseCtx, leaseCancel := context.WithCancel(context.Background())
	defer leaseCancel()
	srv.StartLeaseLoop(leaseCtx)
	if cfg.AMQPURL != "" {
		go events.RunBuildQueue(leaseCtx, cfg.AMQPURL, cfg.MQExchange, cfg.MQRoutingKey, srv.Sessions())
	}

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf(
			"[agent-gateway] podInstanceId=%s listening on %s (advertise=%s)",
			cfg.PodInstanceID, cfg.ListenAddr, cfg.AdvertiseAddr,
		)
		if host, port, ok := parseAdvertiseHostPort(cfg.AdvertiseAddr); ok {
			if regErr := srv.Drainer().RegisterConsul(
				context.Background(), cfg.ConsulServiceName, cfg.ConsulTag, host, port,
			); regErr != nil {
				log.Printf("[agent-gateway] consul register warning: %v", regErr)
			}
		}
		if serveErr := httpSrv.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			log.Fatalf("[agent-gateway] http listen failed: %v", serveErr)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	sig := <-sigCh
	log.Printf("[agent-gateway] received signal %v, starting graceful GOAWAY drain...", sig)

	drainCtx, drainCancel := context.WithTimeout(context.Background(), 65*time.Second)
	migrated := srv.Drainer().Execute(drainCtx, 60*time.Second)
	drainCancel()
	log.Printf("[agent-gateway] sent GOAWAY to %d sessions, shutting down http server", migrated)

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
	_ = httpSrv.Shutdown(shutCtx)
	shutCancel()
	_ = srv.Close()
}

func parseAdvertiseHostPort(adv string) (string, int, bool) {
	u, err := url.Parse(adv)
	if err != nil {
		return "", 0, false
	}
	h, pStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		return "", 0, false
	}
	port, err := strconv.Atoi(pStr)
	if err != nil {
		return "", 0, false
	}
	return h, port, true
}
