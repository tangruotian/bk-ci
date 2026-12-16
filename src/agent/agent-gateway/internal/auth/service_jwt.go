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
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	refreshEvery       = 4 * time.Minute
	serviceJWTLifetime = 10 * time.Minute
)

// ServiceJWT follows BK-CI JwtManager. The signing key is read from the
// projected Secret at each refresh so rotation does not require a restart.
type ServiceJWT struct {
	path, subject string
	mu            sync.Mutex
	token         string
	issued        time.Time
}

func NewServiceJWT(path, ip, profile string, port int) (*ServiceJWT, error) {
	subject, err := json.Marshal(map[string]any{
		"ip": ip, "applicationName": "agent-gateway", "activeProfile": profile, "serverPort": port,
	})
	if err != nil {
		return nil, err
	}
	s := &ServiceJWT{path: path, subject: string(subject)}
	_, err = s.current(time.Now())
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (s *ServiceJWT) current(now time.Time) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" && now.Sub(s.issued) < refreshEvery && !now.Before(s.issued) {
		return s.token, nil
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return "", err
	}
	der, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return "", errors.New("invalid service JWT key encoding")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	key, ok := parsed.(*rsa.PrivateKey)
	if err != nil || !ok || key.N.BitLen() < 2048 {
		return "", errors.New("invalid service JWT RSA key")
	}
	expires := now.Add(serviceJWTLifetime)
	token, err := jwt.NewWithClaims(jwt.SigningMethodRS512, jwt.RegisteredClaims{
		Subject:   s.subject,
		ExpiresAt: jwt.NewNumericDate(expires),
	}).SignedString(key)
	if err != nil {
		return "", err
	}
	s.token = token
	s.issued = now
	log.Printf("[agent-gateway] service JWT refreshed, expires=%s", expires.UTC().Format(time.RFC3339))
	return s.token, nil
}

func (s *ServiceJWT) Run(ctx context.Context) {
	tick := time.NewTicker(refreshEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if _, err := s.current(time.Now()); err != nil {
				log.Printf("[agent-gateway] service JWT refresh failed: %v", err)
			}
		}
	}
}

// Authorize is called only by the two Environment clients, never peer or agent requests.
func (s *ServiceJWT) Authorize(req *http.Request) error {
	if s == nil {
		return nil
	}
	token, err := s.current(time.Now())
	if err != nil {
		return err
	}
	req.Header.Set("X-DEVOPS-JWT-TOKEN", token)
	return nil
}
