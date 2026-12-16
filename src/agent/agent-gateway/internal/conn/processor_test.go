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
	"errors"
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
	processor := NewFrameProcessor("pod", time.Minute, "", nil, sessions, store, nil, nil, nil, 0)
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

func TestRegistrationRequiresConfiguration(t *testing.T) {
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
		name                 string
		unavailable, failAck bool
	}{
		{"success", false, false}, {"unavailable", true, false}, {"ack failed", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get(tunnelv1.HeaderProjectID) != "p" {
					t.Error("project routing header missing")
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["runningBuildsJson"] != tasks {
					t.Error(body, err)
				}
				if tc.unavailable {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_, _ = w.Write([]byte(`{"status":0,"data":{"parallelTaskCount":4,"dockerParallelTaskCount":2}}`))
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
				NewHTTPConfigFetcher(backend.URL, "", nil), nil, 20,
			)
			var sess *session.Session
			sender := registerSender{enqueue: func(ack *tunnelv1.Envelope) error {
				if tc.unavailable {
					if ack.Code != tunnelv1.CodeDependencyUnavailable || sess.IsRegistered() {
						t.Fatal("failed register accepted")
					}
					return nil
				}
				if ack.Code != 0 || !sess.IsRegistered() || sess.Fingerprint() != "fingerprint" || sess.RefreshAt.Load() == 0 {
					t.Fatal("ACK visible before registration state")
				}
				var registered tunnelv1.RegisterAck
				if err := proto.Unmarshal(ack.Payload, &registered); err != nil || registered.MetricsIntervalSec != 20 {
					t.Fatal("unexpected metrics interval")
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
			if tc.failAck || tc.unavailable {
				if sess.IsRegistered() || current != old || len(sink.messages) != 0 {
					t.Fatal("failed ACK replaced live session")
				}
				return
			}
			if current != sess || len(sink.messages) != 0 {
				t.Fatal("registration must replace the session without polling Dispatch")
			}
		})
	}
}

func TestRouteLossClosesSessionOnlyAfterRedisRecovers(t *testing.T) {
	store := route.NewMemoryStore()
	p := NewFrameProcessor("pod", time.Hour, "", nil, session.NewManager(), store, nil, nil, nil, 0)
	sess := session.NewSession("p", "a", testSender{})
	sess.MarkRegistered(nil)
	metrics := &tunnelv1.Envelope{Type: tunnelv1.FrameType_EVENT, Method: tunnelv1.MethodSysMetricsReport}
	for _, down := range []bool{true, false} {
		store.SetDown(down)
		sess.RouteCheckAt.Store(1)
		p.HandleFrame(context.Background(), sess, auth.AgentIdentity{}, metrics)
		if err := sess.SendFrame(metrics); (err == nil) != down {
			t.Fatalf("down=%v send=%v", down, err)
		}
	}
}

// 队列里过期的请求不能在网络恢复后重新获得完整执行时间。
func TestWriteBudget(t *testing.T) {
	now := time.Now()
	s := newWSSender(nil, time.Minute)
	env := &tunnelv1.Envelope{RequestId: "id", Type: tunnelv1.FrameType_REQ, Method: "ci.build.start",
		DeadlineUnixMs: now.Add(8 * time.Second).UnixMilli(), Meta: map[string]string{tunnelv1.MetaKeyTimeoutMs: "8000"}}
	if err := s.Enqueue(env); err != nil {
		t.Fatal(err)
	}
	var frame queuedFrame
	select {
	case frame = <-s.highCh:
	case frame = <-s.lowCh:
	default:
		t.Fatal("request not enqueued")
	}
	got, err := tunnelv1.UnmarshalEnvelope(frame.forWrite(now.Add(3 * time.Second)))
	if err != nil || got.Meta[tunnelv1.MetaKeyTimeoutMs] != "5000" || frame.forWrite(now.Add(9*time.Second)) != nil {
		t.Fatal(got, err)
	}
}

// 编码失败发生在入队之前，不能和发出后未收到 ACK 混淆。
func TestOversizedRequestNotSent(t *testing.T) {
	sender := newWSSender(nil, time.Minute)
	s := session.NewSession("p", "a", sender)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := s.Invoke(ctx, "ci.build.start", make([]byte, tunnelv1.MaxEnvelopeBytes), "trace", "dispatch", "", time.Now().Add(time.Second))
	if !errors.Is(err, session.ErrNotSent) || len(sender.highCh)+len(sender.lowCh) != 0 {
		t.Fatal(err)
	}
}
