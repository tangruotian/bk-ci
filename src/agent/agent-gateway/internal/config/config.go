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

package config

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Config 保存 agent-gateway 实例的运行期配置。
// PodInstanceID 在每次进程启动时动态生成全局唯一 UUID，绝不复用 K8s Pod 名称，
// 防止 Pod 同名重建后旧连接残留路由被误判为仍然在线。
type Config struct {
	MetricsIntervalSec int32
	PodInstanceID      string
	ListenAddr         string
	AdvertiseAddr      string

	// Ed25519 密钥对与双 kid 平滑轮转配置
	ActiveKeyID     string
	ActivePrivKey   ed25519.PrivateKey
	PreviousKeyID   string
	PreviousPubKey  ed25519.PublicKey
	TokenTTL        time.Duration
	HashSalt        string
	ServiceToken    string
	CallerTokens    map[string]string
	HandshakeRatePS int
	VerifyMaxConc   int

	// 外部基础设施地址
	EnvironmentBaseURL string
	RedisAddr          string
	RedisPassword      string
	RedisDB            int
	AMQPURL            string
	MQExchange         string
	MQRoutingKey       string
	ConsulAddr         string
	ConsulServiceName  string
	ConsulTag          string

	// 保活、宽限期与批量参数
	PingInterval       time.Duration
	ReadIdleTimeout    time.Duration
	OfflineGracePeriod time.Duration
	EventFlushInterval time.Duration
	PodLeaseTTL        time.Duration
	PodRenewInterval   time.Duration
	RouteFallbackTTL   time.Duration
}

// LoadFromEnv 从环境变量加载网关配置，启动时校验所有跨副本共享的认证材料。
func LoadFromEnv() (*Config, error) {
	if strings.TrimSpace(os.Getenv("AGW_SERVICE_TOKEN")) == "" {
		return nil, errors.New("AGW_SERVICE_TOKEN is required")
	}
	salt := strings.TrimSpace(os.Getenv("AGW_SECRET_HASH_SALT"))
	if salt == "" || salt == "bkci-agw-default-salt" {
		return nil, errors.New("AGW_SECRET_HASH_SALT is required")
	}
	tokens := map[string]string{}
	seen := map[string]bool{os.Getenv("AGW_SERVICE_TOKEN"): true}
	for _, caller := range []string{"dispatch", "environment", "diag", "ai-bridge", "admin", "peer"} {
		key := "AGW_" + strings.ToUpper(strings.ReplaceAll(caller, "-", "_")) + "_TOKEN"
		value := strings.TrimSpace(os.Getenv(key))
		if value == "" && (caller == "diag" || caller == "ai-bridge") {
			continue
		}
		if value == "" || seen[value] {
			return nil, fmt.Errorf("%s must be configured and unique", key)
		}
		seen[value] = true
		tokens[caller] = value
	}
	listen := envOrDefault("AGW_LISTEN_ADDR", ":8090")
	adv := envOrDefault("AGW_ADVERTISE_ADDR", "http://127.0.0.1"+listen)

	activeKID := envOrDefault("AGW_TOKEN_ACTIVE_KID", "k1")
	priv, err := loadPrivKey(os.Getenv("AGW_TOKEN_ACTIVE_PRIVKEY_B64"))
	if err != nil {
		return nil, err
	}

	var prevPub ed25519.PublicKey
	prevKID := os.Getenv("AGW_TOKEN_PREV_KID")
	if prevB64 := os.Getenv("AGW_TOKEN_PREV_PUBKEY_B64"); prevB64 != "" {
		raw, decErr := base64.StdEncoding.DecodeString(prevB64)
		if decErr != nil {
			return nil, decErr
		}
		if len(raw) == ed25519.PublicKeySize {
			prevPub = ed25519.PublicKey(raw)
		}
	}

	interval, err := strconv.Atoi(envOrDefault("AGW_METRICS_INTERVAL_SEC", "60"))
	if err != nil || interval < 5 || interval > 3600 {
		return nil, errors.New("AGW_METRICS_INTERVAL_SEC must be between 5 and 3600")
	}
	return &Config{
		MetricsIntervalSec: int32(interval),
		PodInstanceID:      uuid.NewString(),
		ListenAddr:         listen,
		AdvertiseAddr:      adv,
		ActiveKeyID:        activeKID,
		ActivePrivKey:      priv,
		PreviousKeyID:      prevKID,
		PreviousPubKey:     prevPub,
		TokenTTL:           envDuration("AGW_TOKEN_TTL", 72*time.Hour),
		HashSalt:           salt,
		CallerTokens:       tokens,
		ServiceToken:       os.Getenv("AGW_SERVICE_TOKEN"),
		HandshakeRatePS:    envInt("AGW_HANDSHAKE_RATE_PS", 500),
		VerifyMaxConc:      envInt("AGW_VERIFY_MAX_CONC", 128),
		EnvironmentBaseURL: os.Getenv("AGW_ENVIRONMENT_URL"),
		RedisAddr:          os.Getenv("AGW_REDIS_ADDR"),
		RedisPassword:      os.Getenv("AGW_REDIS_PASSWORD"),
		RedisDB:            envInt("AGW_REDIS_DB", 0),
		AMQPURL:            os.Getenv("AGW_AMQP_URL"),
		MQExchange:         envOrDefault("AGW_MQ_EXCHANGE", "e.engine.agent.v2.event"),
		MQRoutingKey:       envOrDefault("AGW_MQ_ROUTING_KEY", "r.engine.agent.v2.event"),
		ConsulAddr:         os.Getenv("AGW_CONSUL_ADDR"),
		ConsulServiceName:  envOrDefault("AGW_CONSUL_SERVICE", "agent-gateway"),
		ConsulTag:          envOrDefault("AGW_CONSUL_TAG", "ci"),
		PingInterval:       envDuration("AGW_PING_INTERVAL", 30*time.Second),
		ReadIdleTimeout:    envDuration("AGW_READ_IDLE_TIMEOUT", 90*time.Second),
		OfflineGracePeriod: envDuration("AGW_OFFLINE_GRACE", 60*time.Second),
		EventFlushInterval: envDuration("AGW_EVENT_FLUSH_INTERVAL", 5*time.Second),
		PodLeaseTTL:        15 * time.Second,
		PodRenewInterval:   5 * time.Second,
		RouteFallbackTTL:   7 * 24 * time.Hour,
	}, nil
}

func loadPrivKey(b64 string) (ed25519.PrivateKey, error) {
	if b64 != "" {
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, err
		}
		if len(raw) == ed25519.SeedSize {
			return ed25519.NewKeyFromSeed(raw), nil
		}
		if len(raw) == ed25519.PrivateKeySize && bytes.Equal(raw, ed25519.NewKeyFromSeed(raw[:ed25519.SeedSize])) {
			return ed25519.PrivateKey(raw), nil
		}
	}
	return nil, errors.New("AGW_TOKEN_ACTIVE_PRIVKEY_B64 must contain an Ed25519 seed or private key")
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func envDuration(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def
	}
	return d
}
