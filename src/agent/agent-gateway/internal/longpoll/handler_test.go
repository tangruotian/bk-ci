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

package longpoll

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/auth"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/conn"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/route"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/session"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

func TestInvalidFrameForcesNewSession(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewTokenSigner("test", priv, "", nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := signer.Issue("p", "a", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	verifier := auth.NewHandshakeAuthenticator(signer, nil, nil, "test", 10, 2)
	sessions := session.NewManager()
	processor := conn.NewFrameProcessor("pod", time.Minute, "", verifier, sessions, nil, nil, nil, nil)
	h := NewHandler("pod", verifier, processor, nil, time.Second, time.Minute)
	defer h.Close()
	lp := newLPSession("pod.id", auth.AgentIdentity{ProjectID: "p", AgentID: "a"})
	lp.sess = session.NewSession("p", "a", lp)
	sessions.Replace(lp.sess)
	h.sessions["pod.id"] = lp
	r := httptest.NewRequest(
		http.MethodPost, "/agent-v2/send?sid=pod.id",
		strings.NewReader(`{"items":[{"seq":1,"envelope":"/w=="}]}`),
	)
	r.Header.Set(tunnelv1.HeaderAuthorization, "Bearer "+token)
	w := httptest.NewRecorder()
	h.HandleSend(w, r)
	if w.Code != http.StatusGone || !lp.closed || lp.inLastSeq != 0 || sessions.Count() != 0 {
		t.Fatal(w.Code, w.Body.String(), lp.closed, lp.inLastSeq)
	}
}

func testLongPoll(t *testing.T, store auth.VerifyCacheStore, fetch conn.ConfigFetcher) (*Handler, *lpSession, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewTokenSigner("test", priv, "", nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := signer.Issue("p", "a", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	verifier := auth.NewHandshakeAuthenticator(signer, nil, store, "test", 1, 1)
	processor := conn.NewFrameProcessor("pod", time.Minute, "", verifier, session.NewManager(), nil, nil, fetch, nil)
	h := NewHandler("pod", verifier, processor, nil, time.Second, time.Minute)
	t.Cleanup(h.Close)
	lp := newLPSession("pod.id", auth.AgentIdentity{ProjectID: "p", AgentID: "a"})
	lp.sess = session.NewSession("p", "a", lp)
	lp.sess.SessionID = lp.sid
	h.sessions[lp.sid] = lp
	return h, lp, "Bearer " + token
}

func pollRequest(h *Handler, token string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/agent-v2/poll?sid=pod.id", nil)
	req.Header.Set(tunnelv1.HeaderAuthorization, token)
	h.HandlePoll(w, req)
	return w
}

func sendRequest(h *Handler, token string, seq uint64, method string) *httptest.ResponseRecorder {
	env, _ := tunnelv1.MarshalEnvelope(&tunnelv1.Envelope{RequestId: "req", Method: method, Type: tunnelv1.FrameType_REQ})
	raw, _ := json.Marshal(tunnelv1.LongPollSendReq{Items: []tunnelv1.LongPollItem{{Seq: seq, Envelope: env}}})
	req := httptest.NewRequest(http.MethodPost, "/agent-v2/send?sid=pod.id", bytes.NewReader(raw))
	req.Header.Set(tunnelv1.HeaderAuthorization, token)
	w := httptest.NewRecorder()
	h.HandleSend(w, req)
	return w
}

func TestRevocationAfterSessionCreation(t *testing.T) {
	store := route.NewMemoryStore()
	h, lp, token := testLongPoll(t, store, nil)
	if w := sendRequest(h, token, 1, tunnelv1.MethodSysRegister); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := pollRequest(h, token); w.Code != 200 {
		t.Fatal(w.Code)
	}
	// 模拟另一副本修改共享吊销表，此处不直接刷新本机缓存。
	if err := store.RevokeAgent(context.Background(), "a", time.Hour); err != nil {
		t.Fatal(err)
	}
	if w := sendRequest(h, token, 2, "unknown"); w.Code != 401 || lp.inLastSeq != 1 {
		t.Fatal(w.Code, lp.inLastSeq)
	}
	if w := pollRequest(h, token); w.Code != 401 {
		t.Fatal(w.Code)
	}
}

type pollRevocations struct {
	*route.MemoryStore
	checked chan struct{}
	once    sync.Once
}

func (s *pollRevocations) IsRevoked(ctx context.Context, id string) (bool, error) {
	revoked, err := s.MemoryStore.IsRevoked(ctx, id)
	s.once.Do(func() { close(s.checked) })
	return revoked, err
}

func TestRevokedWhilePollWaits(t *testing.T) {
	store := &pollRevocations{MemoryStore: route.NewMemoryStore(), checked: make(chan struct{})}
	h, lp, token := testLongPoll(t, store, nil)
	lp.notifyCh = make(chan struct{})
	ch := make(chan int, 1)
	go func() { ch <- pollRequest(h, token).Code }()
	select {
	case <-store.checked:
	case <-time.After(2 * time.Second):
		t.Fatal("missing revocation check")
	}
	// 用无缓冲通知唤醒等待中的 poll，避免依赖 sleep。
	if err := store.RevokeAgent(context.Background(), "a", time.Hour); err != nil {
		t.Fatal(err)
	}
	select {
	case lp.notifyCh <- struct{}{}:
	case <-time.After(2 * time.Second):
		t.Fatal("poll did not wait")
	}
	if status := <-ch; status != 401 {
		t.Fatal(status)
	}
}

type blockingConfig struct{ entered, release chan struct{} }

func (f blockingConfig) FetchInitialConfig(context.Context, string, string, *tunnelv1.RegisterRequest) ([]byte, error) {
	close(f.entered)
	<-f.release
	return []byte("{}"), nil
}

func TestConcurrentSendsDoNotAcknowledgeLostFrame(t *testing.T) {
	f := blockingConfig{make(chan struct{}), make(chan struct{})}
	h, lp, token := testLongPoll(t, nil, f)
	done := make(chan int, 2)
	go func() { done <- sendRequest(h, token, 1, tunnelv1.MethodSysRegister).Code }()
	select {
	case <-f.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("registration not started")
	}
	go func() { done <- sendRequest(h, token, 2, "unexpected.method").Code }()
	close(f.release)
	for range 2 {
		if s := <-done; s != 200 {
			t.Fatal(s)
		}
	}
	items, _, _ := lp.ackAndDrain(0)
	if len(items) != 2 || lp.inLastSeq != 2 {
		t.Fatal("first frame silently lost", len(items), lp.inLastSeq)
	}
	reply, err := tunnelv1.UnmarshalEnvelope(items[1].Envelope)
	if err != nil || reply.Code != tunnelv1.CodeMethodNotFound {
		t.Fatal(reply, err)
	}
}
