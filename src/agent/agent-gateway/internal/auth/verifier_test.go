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

package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 业务错误、空应答和身份不符均不可使用旧缓存放行。
func TestVerifyRejectsMissingOrDifferentIdentity(t *testing.T) {
	for _, tc := range []struct {
		data  string
		valid bool
	}{
		{`{}`, false},
		{`{"status":0,"data":null}`, false},
		{`{"status":0,"data":{"projectId":"other","agentId":"a"}}`, false},
		{`{"status":0,"data":{"projectId":"p","agentId":"b"}}`, false},
		{`{"status":1,"data":{"projectId":"p","agentId":"a"}}`, false},
		{`{"status":0,"data":{"projectId":"p","agentId":"a"}}`, true},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-DEVOPS-PROJECT-ID") != "p" {
				t.Error("missing project routing header")
			}
			_, _ = w.Write([]byte(tc.data))
		}))
		_, reject, err := NewHTTPUpstreamVerifier(srv.URL, "test", nil).VerifySecret(context.Background(), "p", "a", "key")
		srv.Close()
		if reject == tc.valid || (err == nil) != tc.valid {
			t.Errorf("response=%s reject=%v err=%v", tc.data, reject, err)
		}
	}
}
