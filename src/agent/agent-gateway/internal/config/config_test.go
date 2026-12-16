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
	"encoding/base64"
	"testing"
)

func TestSharedPrivateKeyRequired(t *testing.T) {
	for _, key := range []string{
		"SERVICE_TOKEN", "SECRET_HASH_SALT", "ADMIN_TOKEN", "ENVIRONMENT_TOKEN", "DISPATCH_TOKEN", "PEER_TOKEN",
	} {
		t.Setenv("AGW_"+key, key)
	}
	t.Setenv("AGW_TOKEN_ACTIVE_PRIVKEY_B64", "")
	if _, err := LoadFromEnv(); err == nil {
		t.Fatal("accepted ephemeral signing key")
	}
	t.Setenv("AGW_TOKEN_ACTIVE_PRIVKEY_B64", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if _, err := LoadFromEnv(); err != nil {
		t.Fatal(err)
	}
	for input, want := range map[string]int32{"": 60, "20": 20, "0": 0, "3601": 0, "bad": 0} {
		t.Run("metrics-"+input, func(t *testing.T) {
			t.Setenv("AGW_METRICS_INTERVAL_SEC", input)
			cfg, err := LoadFromEnv()
			if want == 0 {
				if err == nil {
					t.Fatal("invalid metrics interval accepted")
				}
				return
			}
			if err != nil || cfg.MetricsIntervalSec != want {
				t.Fatalf("metrics interval want %d, err %v", want, err)
			}
		})
	}
	t.Setenv("AGW_ADMIN_TOKEN", "DISPATCH_TOKEN")
	if _, err := LoadFromEnv(); err == nil {
		t.Fatal("reused caller token")
	}
}
