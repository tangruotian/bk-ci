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
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestServiceJWTRefresh(t *testing.T) {
	path := t.TempDir() + "/key"
	writeKey := func() *rsa.PublicKey {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, []byte(base64.StdEncoding.EncodeToString(der)), 0600); err != nil {
			t.Fatal(err)
		}
		return &k.PublicKey
	}
	check := func(k *rsa.PublicKey, token string, now time.Time) {
		t.Helper()
		claims := &jwt.RegisteredClaims{}
		_, err := jwt.ParseWithClaims(token, claims, func(*jwt.Token) (any, error) {
			return k, nil
		}, jwt.WithValidMethods([]string{"RS512"}), jwt.WithExpirationRequired(), jwt.WithTimeFunc(func() time.Time { return now }))
		if err != nil {
			t.Fatal(err)
		}
		if claims.ExpiresAt.Unix() != now.Unix()+600 {
			t.Fatal("incorrect expiry")
		}
		var subject struct {
			IP, ApplicationName, ActiveProfile string
			ServerPort                         int
		}
		if json.Unmarshal([]byte(claims.Subject), &subject) != nil || subject.IP != "127.0.0.1" ||
			subject.ApplicationName != "agent-gateway" || subject.ActiveProfile != "dev-rbac" || subject.ServerPort != 8090 {
			t.Fatal("incorrect service identity")
		}
	}
	k := writeKey()
	s, err := NewServiceJWT(path, "127.0.0.1", "dev-rbac", 8090)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "http://environment/api/service/thirdPartyAgent/v2/verify", nil)
	if err = s.Authorize(req); err != nil {
		t.Fatal(err)
	}
	start := s.issued
	first := req.Header.Get("X-DEVOPS-JWT-TOKEN")
	check(k, first, start)
	k = writeKey()
	if v, e := s.current(start.Add(239 * time.Second)); e != nil || v != first {
		t.Fatal("early refresh")
	}
	next := start.Add(4 * time.Minute)
	v, e := s.current(next)
	if e != nil || v == first {
		t.Fatal("missing refresh")
	}
	check(k, v, next)
	if err = os.WriteFile(path, []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if v, e = s.current(next.Add(refreshEvery)); e == nil || v != "" {
		t.Fatal("invalid signing key accepted")
	}
}
