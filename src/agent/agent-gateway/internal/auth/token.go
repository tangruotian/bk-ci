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
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 令牌校验常见错误定义。
var (
	ErrInvalidTokenFormat = errors.New("invalid session token format")
	ErrUnknownKeyID       = errors.New("unknown signing key id")
	ErrInvalidSignature   = errors.New("invalid ed25519 token signature")
	ErrTokenExpired       = errors.New("session token expired")
)

// Claims 为网关签发给 V2 Agent 的短期重连令牌载荷。
type Claims struct {
	AgentID   string `json:"aid"`
	ProjectID string `json:"pid"`
	KeyID     string `json:"kid"`
	IssuedAt  int64  `json:"iat"`
	ExpiresAt int64  `json:"exp"`
}

// RemainingRatioNeedRefresh 判断令牌剩余有效期是否不足总有效期的 1/3，用于触发连接上主动续签。
func (c Claims) RemainingRatioNeedRefresh(now time.Time) bool {
	total := c.ExpiresAt - c.IssuedAt
	if total <= 0 {
		return true
	}
	remaining := c.ExpiresAt - now.UnixMilli()
	return remaining*3 <= total
}

// TokenSigner 封装 Ed25519 令牌签发与双 kid 平滑轮转验签。
// 结构体初始化后只读，可被任意建连协程无锁并发调用。
type TokenSigner struct {
	activeKID  string
	activePriv ed25519.PrivateKey
	pubKeys    map[string]ed25519.PublicKey
	ttl        time.Duration
}

// NewTokenSigner 创建令牌签发与校验器；支持同时挂载当前主密钥和上一版轮转公钥。
func NewTokenSigner(
	activeKID string,
	activePriv ed25519.PrivateKey,
	prevKID string,
	prevPub ed25519.PublicKey,
	ttl time.Duration,
) (*TokenSigner, error) {
	if len(activePriv) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("invalid active ed25519 private key length: %d", len(activePriv))
	}
	if ttl <= 0 {
		ttl = 72 * time.Hour
	}
	pubs := map[string]ed25519.PublicKey{
		activeKID: activePriv.Public().(ed25519.PublicKey),
	}
	if prevKID != "" && len(prevPub) == ed25519.PublicKeySize {
		pubs[prevKID] = prevPub
	}
	return &TokenSigner{
		activeKID:  activeKID,
		activePriv: activePriv,
		pubKeys:    pubs,
		ttl:        ttl,
	}, nil
}

// Issue 为通过首次握手校验的 Agent 签发新的紧凑型 Ed25519 令牌（base64url(claims).base64url(sig)）。
func (s *TokenSigner) Issue(projectID, agentID string, now time.Time) (string, Claims, error) {
	iat := now.UnixMilli()
	exp := now.Add(s.ttl).UnixMilli()
	claims := Claims{
		AgentID:   agentID,
		ProjectID: projectID,
		KeyID:     s.activeKID,
		IssuedAt:  iat,
		ExpiresAt: exp,
	}
	payloadBytes, err := json.Marshal(claims)
	if err != nil {
		return "", Claims{}, err
	}
	encodedPayload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	sig := ed25519.Sign(s.activePriv, []byte(encodedPayload))
	encodedSig := base64.RawURLEncoding.EncodeToString(sig)
	return encodedPayload + "." + encodedSig, claims, nil
}

// Verify 本地验证 Bearer Token 的签名合法性与过期时间，完全不发生任何外部网络调用。
func (s *TokenSigner) Verify(token string, now time.Time) (Claims, error) {
	token = strings.TrimSpace(token)
	if strings.HasPrefix(strings.ToLower(token), "bearer ") {
		token = strings.TrimSpace(token[7:])
	}
	parts := strings.Split(token, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return Claims{}, ErrInvalidTokenFormat
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return Claims{}, ErrInvalidTokenFormat
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return Claims{}, ErrInvalidSignature
	}
	var claims Claims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return Claims{}, ErrInvalidTokenFormat
	}
	pub, ok := s.pubKeys[claims.KeyID]
	if !ok {
		return Claims{}, ErrUnknownKeyID
	}
	if !ed25519.Verify(pub, []byte(parts[0]), sigBytes) {
		return Claims{}, ErrInvalidSignature
	}
	if now.UnixMilli() >= claims.ExpiresAt {
		return Claims{}, ErrTokenExpired
	}
	return claims, nil
}
