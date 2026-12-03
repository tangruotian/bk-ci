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

package route

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/auth"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

func TestRecoveryDoesNotLoseNewRoute(t *testing.T) {
	addr := os.Getenv("AGW_TEST_REDIS")
	if addr == "" {
		t.Skip("set AGW_TEST_REDIS for Redis integration")
	}
	s := NewRedisStore(addr, "", 0, time.Minute)
	defer s.Close()
	ctx := context.Background()
	id := uuid.NewString()
	defer s.rdb.Del(ctx, keyPrefixRoute+id, keyPrefixPod+id)
	if err := s.RegisterPodLease(ctx, id, "addr", time.Minute); err != nil {
		t.Fatal(err)
	}
	rec := Record{AgentID: id, SessionID: "old", PodInstanceID: id, ConnectedAt: 100}
	if _, err := s.SaveRoute(ctx, rec, time.Minute); err != nil {
		t.Fatal(err)
	}
	for _, ts := range []int64{300, 200} {
		pending := rec
		pending.ConnectedAt = ts
		if ts == 300 {
			pending.SessionID = "new"
		}
		s.pendingSaves[id] = pending
		s.flushPendingRoutes(ctx)
		actual, _, online, err := s.GetRoute(ctx, id)
		if err != nil || !online || actual == nil || actual.SessionID != "new" || len(s.pendingSaves) != 0 {
			t.Fatal(actual, err)
		}
	}
}

type changingVerifier struct{ state int }

func (v *changingVerifier) VerifySecret(context.Context, string, string, string) (auth.AgentIdentity, bool, error) {
	switch v.state {
	case 0:
		return auth.AgentIdentity{ProjectID: "p", AgentID: "a"}, false, nil
	case 1:
		return auth.AgentIdentity{}, true, auth.ErrUnauthorized
	default:
		return auth.AgentIdentity{}, false, auth.ErrVerifyDegraded
	}
}

func TestExplicitRejectInvalidatesFallback(t *testing.T) {
	store := NewMemoryStore()
	v := &changingVerifier{}
	a := auth.NewHandshakeAuthenticator(nil, v, store, "test", 100, 2)
	header := http.Header{}
	header.Set(tunnelv1.HeaderAgentID, "a")
	header.Set(tunnelv1.HeaderProjectID, "p")
	header.Set(tunnelv1.HeaderAgentSecret, "s")
	for _, state := range []int{0, 2, 1, 2} {
		v.state = state
		_, err := a.AuthenticateRequest(context.Background(), header)
		if state == 0 && err != nil {
			t.Fatal(err)
		}
		if state == 1 && err == nil {
			t.Fatal("accepted revoked secret")
		}
		if state == 2 {
			_, cached, _ := store.LoadSecretHash(context.Background(), "a")
			if cached != (err == nil) {
				t.Fatal("unexpected fallback", cached, err)
			}
		}
		if state == 1 {
			if _, cached, _ := store.LoadSecretHash(context.Background(), "a"); cached {
				t.Fatal("rejected hash still cached")
			}
		}
	}
}
