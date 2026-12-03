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

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/policy"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

func TestServiceIdentityBoundToCredential(t *testing.T) {
	s := &GatewayServer{guard: policy.NewGuard(map[string]string{
		"diag":     "reader",
		"admin":    "admin",
		"peer":     "peer",
		"dispatch": "scheduler",
	})}
	for _, action := range []string{"kick", "drain", "revoke"} {
		for _, token := range []string{"reader", "scheduler", "admin", "peer", ""} {
			r := httptest.NewRequest(http.MethodPost, "/internal/v1/admin/"+action, nil)
			r.Header.Set(tunnelv1.HeaderServiceToken, token)
			w := httptest.NewRecorder()
			s.withServiceAuth(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })(w, r)
			if (w.Code == 204) != (token == "admin" || action == "kick" && token == "peer") {
				t.Fatal(action, token, w.Code)
			}
		}
	}
	caps := httptest.NewRequest(http.MethodGet, "/internal/v1/agents/p/a/capabilities", nil)
	caps.Header.Set(tunnelv1.HeaderServiceToken, "scheduler")
	denied := httptest.NewRecorder()
	s.withServiceAuth(s.handleAgentSubroutes)(denied, caps)
	if denied.Code != http.StatusForbidden {
		t.Fatal("capabilities access not scoped")
	}
	r := httptest.NewRequest(
		http.MethodPost, "/internal/v1/agents/p/a/invoke",
		strings.NewReader(`{"caller":"dispatch","method":"ci.build.start"}`),
	)
	r.Header.Set(tunnelv1.HeaderServiceToken, "reader")
	w := httptest.NewRecorder()
	s.withServiceAuth(s.handleAgentSubroutes)(w, r)
	var resp tunnelv1.InternalInvokeResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Code != tunnelv1.CodeForbidden {
		t.Fatal(w.Body.String())
	}
}
