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

package conn

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/auth"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/events"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/route"
	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/session"
	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

type testSender struct{}

func (testSender) Enqueue(*tunnelv1.Envelope) error { return nil }
func (testSender) Close(string) error               { return nil }
func (testSender) TransportName() string            { return "ws" }

func TestStaleDisconnectCannotRemoveReplacement(t *testing.T) {
	store := route.NewMemoryStore()
	sessions := session.NewManager()
	processor := NewFrameProcessor("pod", time.Minute, "", nil, sessions, store, nil, nil, nil)
	old := session.NewSession("p", "a", testSender{})
	fresh := session.NewSession("p", "a", testSender{})
	sessions.Replace(old)
	sessions.Replace(fresh)
	ctx := context.Background()
	if err := store.RegisterPodLease(ctx, "pod", "addr", time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveRoute(ctx, route.Record{
		AgentID:       "a",
		ProjectID:     "p",
		SessionID:     fresh.SessionID,
		PodInstanceID: "pod",
	}, time.Minute); err != nil {
		t.Fatal(err)
	}
	processor.OnDisconnect(old)
	rec, _, online, err := store.GetRoute(ctx, "a")
	if err != nil || !online || rec == nil || rec.SessionID != fresh.SessionID || sessions.Count() != 1 {
		t.Fatal(rec, err)
	}
	processor.OnDisconnect(fresh)
	if _, _, online, _ := store.GetRoute(ctx, "a"); online || sessions.Count() != 0 {
		t.Fatal("disconnected route retained")
	}
}

type registerSender struct {
	testSender
	enqueue func(*tunnelv1.Envelope) error
}

func (s registerSender) Enqueue(env *tunnelv1.Envelope) error { return s.enqueue(env) }

type captureEvents struct{ messages []events.Message }

func (s *captureEvents) PublishBatch(_ context.Context, msgs []events.Message) error {
	s.messages = append(s.messages, msgs...)
	return nil
}
func (s *captureEvents) Close() error { return nil }

func TestRegistrationVisibilityAndOnlineCompensation(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewTokenSigner("test", priv, "", nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	verifier := auth.NewHandshakeAuthenticator(signer, nil, nil, "test", 10, 2)
	const tasks = `{"normalTasks":[{"buildId":"b"}],"dockerTasks":[]}`
	for _, tc := range []struct {
		name              string
		degraded, failAck bool
	}{
		{"success", false, false}, {"degraded", true, false}, {"ack failed", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["runningBuildsJson"] != tasks {
					t.Error(body, err)
				}
				if tc.degraded {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_, _ = w.Write([]byte(`{"status":0,"data":{"parallelTaskCount":4}}`))
			}))
			defer backend.Close()
			sink := &captureEvents{}
			publisher := events.NewPublisher(sink, nil, time.Minute, time.Hour)
			defer publisher.Close()
			m := session.NewManager()
			old := session.NewSession("p", "a", testSender{})
			m.Replace(old)
			processor := NewFrameProcessor(
				"pod", time.Minute, "", verifier, m, nil, publisher,
				NewHTTPConfigFetcher(backend.URL, ""), nil,
			)
			var sess *session.Session
			sender := registerSender{enqueue: func(ack *tunnelv1.Envelope) error {
				// Enqueue 唤醒 poll 的确切时点，无需依赖调度器制造竞争。
				if ack.Code != 0 || !sess.IsRegistered() || sess.Fingerprint() != "fingerprint" || sess.RefreshAt.Load() == 0 {
					t.Fatal("ACK visible before registration state")
				}
				if tc.failAck {
					return session.ErrQueueFull
				}
				return nil
			}}
			sess = session.NewSession("p", "a", sender)
			raw, err := proto.Marshal(&tunnelv1.RegisterRequest{
				HostFingerprint:   "fingerprint",
				RunningBuildsJson: []byte(tasks),
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			processor.HandleFrame(ctx, sess, auth.AgentIdentity{}, &tunnelv1.Envelope{
				Type: tunnelv1.FrameType_REQ, Method: tunnelv1.MethodSysRegister, RequestId: "r", Payload: raw,
			})
			publisher.FlushOnce(ctx)
			current, _ := m.Get("a")
			if tc.failAck {
				if sess.IsRegistered() || current != old || len(sink.messages) != 0 {
					t.Fatal("failed ACK replaced live session")
				}
				return
			}
			if current != sess || len(sink.messages) != 1 || sink.messages[0].Kind != events.EventAgentOnline {
				t.Fatal("missing online event")
			}
			var payload map[string]any
			if err := json.Unmarshal(sink.messages[0].Payload, &payload); err != nil ||
				payload["registrationApplied"] != (!tc.degraded) {
				t.Fatal(payload, err)
			}
		})
	}
}
