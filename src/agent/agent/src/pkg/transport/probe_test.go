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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/config"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

func TestProbeAndDeleteConfirmation(t *testing.T) {
	old := config.GAgentConfig
	config.GAgentConfig = &config.AgentConfig{ProjectId: "p", AgentId: "a", SecretKey: "secret"}
	defer func() { config.GAgentConfig = old }()
	for _, mode := range []string{"offline", "invalid", "deleted", "session", "ws"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/ms/environment/api/buildAgent/agent/thirdPartyAgent/status" {
					if mode == "deleted" {
						w.Write([]byte(`{"status":0,"data":"DELETE"}`))
					} else {
						w.Write([]byte(`{"status":1,"data":"DELETE"}`))
					}
					return
				}
				if r.Header.Get(tunnelv1.HeaderAgentSecret) != "secret" ||
					r.Header.Get(tunnelv1.HeaderProjectID) != "p" ||
					r.Header.Get(tunnelv1.HeaderAgentID) != "a" {
					t.Error("missing credentials")
				}
				switch {
				case mode == "session" && r.URL.Path == "/agent-v2/session" && r.Method == http.MethodPost:
					w.Write([]byte(`{"sid":"s","sessionToken":"token"}`))
				case mode == "ws" && r.URL.Path == "/agent-v2/ws":
					up := websocket.Upgrader{}
					conn, err := up.Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					if _, _, err := conn.ReadMessage(); err == nil {
						t.Error("probe must not register")
					}
				case mode == "invalid":
					w.Write([]byte(`{}`))
				default:
					w.WriteHeader(401)
				}
			}))
			defer server.Close()
			c := NewClient(Options{GatewayHTTPBase: server.URL}, nil, nil, nil, nil)
			if err := c.Probe(context.Background()); (err == nil) != (mode == "session" || mode == "ws") {
				t.Fatal(err)
			}
			if c.confirmDeleted(context.Background()) != (mode == "deleted") {
				t.Fatal("unsafe deletion")
			}
		})
	}
}
