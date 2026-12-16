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

package component

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func ensureInstalled(ctx context.Context, o Options) error {
	return waitForInstall(ctx, &o, "")
}

func TestFirstInstallAcceptsHeartbeatManifest(t *testing.T) {
	s := newStore(t)
	srv := newReleaseServer(t, "v1", []byte("first collector"))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	updates := make(chan string, 1)
	updates <- srv.URL + "/manifest.json"
	opts := Options{Store: s, ManifestUpdates: updates, Log: t.Logf}
	if err := ensureInstalled(ctx, opts); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(s.Path()); err != nil || string(got) != "first collector" {
		t.Fatalf("installed %q, err=%v", got, err)
	}
	srv.version.Store("v2")
	updates <- srv.URL + "/manifest.json"
	if err := ensureInstalled(ctx, opts); err != nil {
		t.Fatal(err)
	}
	if srv.downloads.Load() != 1 || len(updates) != 1 {
		t.Fatal("installed collector consumed a runtime manifest change")
	}
}

// 首次补装从未就绪，收到相同制品不能重置重启预算，内容改正后才重新启动。
func TestFirstInstallWaitsForCorrectedArtifact(t *testing.T) {
	s := newStore(t)
	bad := newReleaseServer(t, "bad", []byte("wrong"))
	good := newReleaseServer(t, "good", []byte("correct"))
	updates := make(chan string, 1)
	opts := Options{Store: s, ManifestURL: bad.URL + "/manifest.json", ManifestUpdates: updates, Log: t.Logf}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := ensureInstalled(ctx, opts); err != nil {
		t.Fatal(err)
	}
	rejected, err := fileMd5(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	updates <- good.URL + "/manifest.json"
	if err := waitForInstall(ctx, &opts, rejected); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(s.Path()); err != nil || string(data) != "correct" || executableExists(s.previousPath()) {
		t.Fatalf("不应复用或备份错误制品: %q %v", data, err)
	}
}

func TestFailedUpdatePreservesInstalledCollector(t *testing.T) {
	s := newStore(t)
	srv := newReleaseServer(t, "v1", []byte("stale cache"))
	if _, err := s.Download(t.Context(), srv.URL+"/manifest.json"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.Path(), []byte("working collector"), 0755); err != nil {
		t.Fatal(err)
	}
	srv.version.Store("v3")
	srv.payload.Store([]byte{})
	if err := ensureInstalled(t.Context(), Options{
		Store: s, ManifestURL: srv.URL + "/manifest.json", Log: t.Logf,
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(s.Path()); err != nil || string(got) != "working collector" {
		t.Fatalf("failed download replaced installed binary with %q, err=%v", got, err)
	}
}

type supervisedFixture struct {
	done     chan struct{}
	readyErr error
	stop     func()
}

func TestUpgradeRetainsPreviousCollectorUntilReady(t *testing.T) {
	for _, failure := range []string{"start", "ready", "none"} {
		t.Run(failure, func(t *testing.T) {
			store := newStore(t)
			if err := os.WriteFile(store.Path(), []byte("old"), 0755); err != nil {
				t.Fatal(err)
			}
			srv := newReleaseServer(t, "v2", []byte("new"))
			if err := ensureInstalled(t.Context(), Options{
				Store: store, ManifestURL: srv.URL + "/manifest.json", Log: t.Logf,
			}); err != nil {
				t.Fatal(err)
			}
			service := &componentService{path: store.Path(), previous: store.previousPath(), options: Options{Log: t.Logf}}
			done := make(chan struct{})
			close(done)
			service.start = func(_ context.Context, path string) (managedProcess, error) {
				if data, err := os.ReadFile(path); err != nil || string(data) != "new" {
					t.Fatalf("candidate = %q, err = %v", data, err)
				}
				if failure == "start" {
					return nil, errors.New("start failed")
				}
				p := &supervisedFixture{done: done, stop: func() {}}
				if failure == "ready" {
					p.readyErr = errors.New("invalid readiness")
				}
				return p, nil
			}
			_, _ = service.runInstance(t.Context())
			want := "old"
			if failure == "none" {
				want = "new"
			}
			if data, err := os.ReadFile(store.Path()); err != nil || string(data) != want {
				t.Fatalf("installed = %q, want %q, err = %v", data, want, err)
			}
			if _, err := os.Stat(store.previousPath()); !os.IsNotExist(err) {
				t.Fatalf("backup still present: %v", err)
			}
		})
	}
}

func (p *supervisedFixture) WaitReady(context.Context) error { return p.readyErr }
func (p *supervisedFixture) Done() <-chan struct{}           { return p.done }
func (p *supervisedFixture) Err() error                      { return errors.New("fixture exit") }
func (p *supervisedFixture) Stop()                           { p.stop() }

func TestSutureBoundsFailuresAndWaitsForCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var active, calls atomic.Int32
		s := &componentService{options: Options{Log: func(string, ...any) {}}, path: "fixture"}
		s.start = func(context.Context, string) (managedProcess, error) {
			if active.Add(1) != 1 {
				t.Error("overlapping child instances")
			}
			calls.Add(1)
			return &supervisedFixture{done: make(chan struct{}), readyErr: errors.New("bad ready"), stop: func() {
				time.Sleep(time.Second)
				active.Add(-1)
			}}, nil
		}
		if err := supervise(context.Background(), s); err == nil {
			t.Fatal("expected exhausted budget")
		}
		if calls.Load() != 5 || active.Load() != 0 {
			t.Fatalf("calls=%d active=%d", calls.Load(), active.Load())
		}
	})
}

func TestSutureAdapterPanicAlsoConsumesBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		s := &componentService{options: Options{Log: func(string, ...any) {}},
			start: func(context.Context, string) (managedProcess, error) { calls++; panic("fixture panic") },
		}
		if err := supervise(context.Background(), s); err == nil || calls != 5 {
			t.Fatalf("panic budget: calls=%d err=%v", calls, err)
		}
	})
}

func TestSutureCancellationDoesNotStartReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		calls, stopped := 0, false
		s := &componentService{options: Options{Log: func(string, ...any) {}}}
		s.start = func(context.Context, string) (managedProcess, error) {
			calls++
			cancel()
			return &supervisedFixture{done: make(chan struct{}), stop: func() {
				time.Sleep(20 * time.Second)
				stopped = true
			}}, nil
		}
		if err := supervise(ctx, s); err != nil {
			t.Fatal(err)
		}
		if calls != 1 || !stopped {
			t.Fatalf("cleanup not complete: calls=%d stopped=%v", calls, stopped)
		}
	})
}

func TestSutureRuntimeChangeReapsBeforeRestartWithoutFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		changed := make(chan struct{}, 1)
		calls, stopped := 0, 0
		s := &componentService{options: Options{Log: func(string, ...any) {}, Changed: changed}}
		s.start = func(context.Context, string) (managedProcess, error) {
			if calls != stopped {
				t.Error("replacement before cleanup")
			}
			calls++
			if calls == 1 {
				changed <- struct{}{}
			} else {
				cancel()
			}
			return &supervisedFixture{done: make(chan struct{}), stop: func() { stopped++ }}, nil
		}
		if err := supervise(ctx, s); err != nil {
			t.Fatal(err)
		}
		if calls != 2 || stopped != 2 || s.failures != 0 {
			t.Fatalf("calls=%d stopped=%d failures=%d", calls, stopped, s.failures)
		}
	})
}

// 模拟重启后盘上已有坏包。跑完整监管流程，耗尽五次预算后才推送新清单。
func TestRunReplacesNeverReadyPreinstalledCollector(t *testing.T) {
	s := newStore(t)
	if err := os.WriteFile(s.Path(), []byte("broken"), 0755); err != nil {
		t.Fatal(err)
	}
	good := newReleaseServer(t, "fixed", []byte("corrected"))
	updates := make(chan string, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	var starts atomic.Int32
	err := Run(ctx, Options{
		Store: s, WorkDir: s.WorkDir, ManifestUpdates: updates,
		Bootstrap: func() (any, []string) {
			if starts.Add(1) == 5 {
				updates <- good.URL + "/manifest.json"
			}
			if starts.Load() == 6 {
				cancel()
			}
			return struct{}{}, nil
		},
	})
	data, readErr := os.ReadFile(s.Path())
	if err != nil || readErr != nil || string(data) != "corrected" || starts.Load() != 6 || executableExists(s.previousPath()) {
		t.Fatalf("starts=%d, binary=%q, read=%v, run=%v", starts.Load(), data, readErr, err)
	}
}
