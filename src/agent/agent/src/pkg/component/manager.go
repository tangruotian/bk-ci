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
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/thejerf/suture/v4"
)

type Options struct {
	Store           *Store
	ManifestURL     string
	ManifestUpdates <-chan string
	WorkDir         string
	Bootstrap       func() (payload any, environment []string)
	Changed         <-chan struct{}
	Limits          Limits
	Log             func(string, ...any)
}

// Run installs the component next to devopsAgent and supervises it. When a
// startup update fails, the existing executable remains available.
func Run(ctx context.Context, o Options) error {
	if o.Log == nil {
		o.Log = func(string, ...any) {}
	}
	if o.Store.Log == nil {
		o.Store.Log = o.Log
	}
	lock := flock.New(filepath.Join(o.WorkDir, ".component-"+o.Store.Executable+".lock"))
	ok, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("component supervisor already running")
	}
	defer lock.Unlock()
	// Holding the lock means no other supervisor owns this installation, so any
	// process still running the executable is an orphan from a crashed Agent
	// (macOS has no parent-death signal or job object to reap it).
	terminate := o.Store.Terminate
	if terminate == nil {
		terminate = terminateExecutable
	}
	if killed := terminate(o.Store.Path()); killed > 0 {
		o.Log("killed %d orphaned process(es) running %s", killed, o.Store.Path())
	}
	path, previous := o.Store.Path(), o.Store.previousPath()
	if !executableExists(path) && executableExists(previous) {
		if err := renameWithRetry(previous, path); err != nil {
			return fmt.Errorf("recover interrupted collector replacement: %w", err)
		}
	}
	rejected := ""
	for {
		if err := waitForInstall(ctx, &o, rejected); err != nil {
			return err
		}
		service := &componentService{options: o, path: path}
		if executableExists(previous) {
			service.previous = previous
		}
		service.start = func(ctx context.Context, path string) (managedProcess, error) {
			payload, env := o.Bootstrap()
			p, err := Start(ctx, path, o.WorkDir, nil, env, payload, o.Limits, nil)
			if err != nil {
				return nil, err
			}
			return p, nil
		}
		err := supervise(ctx, service)
		// 预装与补装都可能带来坏包。只在从未 READY 且没有旧版可回退时等待新制品。
		if err == nil || service.ready || executableExists(previous) || o.ManifestUpdates == nil || service.lastErr == nil {
			return err
		}
		sum, sumErr := fileMd5(path)
		if sumErr != nil {
			return err
		}
		rejected = sum
		o.Log("collector failed before ready, waiting for a different binary")
	}
}

// 补装或等待修正制品期间接收地址变化。已有可用版本只在 Agent 启动时检查清单。
func waitForInstall(ctx context.Context, o *Options, rejected string) error {
	address := o.ManifestURL
	for ctx.Err() == nil {
		if address != "" {
			updateCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			_, err := o.Store.Download(updateCtx, address)
			cancel()
			if err == nil && ctx.Err() == nil {
				// A successful manifest check also confirms an existing cached version.
				err = o.Store.install(rejected == "")
			}
			if err != nil {
				o.Log("collector update failed: %v", err)
			}
		}
		if executableExists(o.Store.Path()) {
			if rejected == "" {
				return ctx.Err()
			}
			if sum, err := fileMd5(o.Store.Path()); err == nil && sum != rejected {
				return ctx.Err()
			}
		}
		if o.ManifestUpdates == nil {
			return fmt.Errorf("collector %s is missing", o.Store.Path())
		}
		var retry <-chan time.Time
		if address != "" {
			retry = time.After(time.Minute)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case next, ok := <-o.ManifestUpdates:
			if !ok {
				return errors.New("collector manifest updates closed")
			}
			address, o.ManifestURL = next, next
		case <-retry:
		}
	}
	return ctx.Err()
}

type managedProcess interface {
	WaitReady(context.Context) error
	Done() <-chan struct{}
	Err() error
	Stop()
}

type componentService struct {
	options    Options
	path       string
	previous   string
	start      func(context.Context, string) (managedProcess, error)
	failures   int
	lastErr    error
	ready      bool
	mu         sync.Mutex
	closed     bool
	activeDone chan struct{}
}

func (*componentService) String() string { return "independent-collector" }

func supervise(ctx context.Context, service *componentService) error {
	supervisor := suture.New("optional-components", suture.Spec{
		// Every failure is throttled, including the first. Suture adds jitter;
		// our separate lifetime budget stops after five failures, even hours apart.
		FailureThreshold:         0.5,
		FailureBackoff:           2 * time.Second,
		Timeout:                  15 * time.Second,
		DontPropagateTermination: true,
		EventHook: func(event suture.Event) {
			service.options.Log("component supervisor: %s", event)
		},
	})
	supervisor.Add(service)
	err := supervisor.Serve(ctx)
	// Suture's shutdown timeout is diagnostic, not proof of process-tree exit.
	// Keep the file lock until Stop has completed; never overlap a replacement.
	service.mu.Lock()
	service.closed = true
	done := service.activeDone
	service.mu.Unlock()
	if done != nil {
		<-done
	}
	lastErr := service.lastErr
	if ctx.Err() != nil {
		return nil
	}
	if lastErr != nil {
		return lastErr
	}
	return err
}

func (s *componentService) Serve(ctx context.Context) (err error) {
	s.mu.Lock()
	if s.closed || ctx.Err() != nil {
		s.mu.Unlock()
		return suture.ErrDoNotRestart
	}
	done := make(chan struct{})
	s.activeDone = done
	s.mu.Unlock()
	defer close(done)
	defer func() {
		// Count adapter panics too; do not let panic recovery create an unlimited
		// restart loop. runInstance's defer has already reaped the process tree.
		if panicValue := recover(); panicValue != nil {
			err = fmt.Errorf("component supervisor adapter panic: %v", panicValue)
		}
		if ctx.Err() != nil {
			err = suture.ErrDoNotRestart
			return
		}
		s.failures++
		s.options.Log("component stopped (%d/5): %v", s.failures, err)
		if s.failures >= 5 {
			s.lastErr = errors.New("component restart budget exhausted")
			err = fmt.Errorf("%v: %w", s.lastErr, suture.ErrTerminateSupervisorTree)
		}
	}()
	for ctx.Err() == nil {
		changed, instanceErr := s.runInstance(ctx)
		if !changed {
			return instanceErr
		}
		// Runtime identity changes are not failures and do not recheck the manifest.
	}
	return nil
}

func (s *componentService) startReady(ctx context.Context) (managedProcess, error) {
	process, err := s.start(ctx, s.path)
	if err != nil {
		return nil, err
	}
	if err := process.WaitReady(ctx); err != nil {
		process.Stop()
		return nil, err
	}
	return process, nil
}

func (s *componentService) runInstance(ctx context.Context) (bool, error) {
	process, err := s.startReady(ctx)
	if err != nil {
		if s.previous != "" && ctx.Err() == nil {
			if restoreErr := renameWithRetry(s.previous, s.path); restoreErr != nil {
				return false, fmt.Errorf("collector startup failed (%v), restore previous collector: %w", err, restoreErr)
			}
			s.previous = ""
			s.options.Log("collector startup failed, restored previous executable: %v", err)
		}
		return false, err
	}
	s.ready = true
	defer process.Stop()
	if s.previous != "" {
		if err := os.Remove(s.previous); err != nil {
			s.options.Log("remove previous collector: %v", err)
		}
		s.previous = ""
	}
	s.options.Log("component ready: %s", s.path)
	select {
	case <-ctx.Done():
		return false, nil
	case <-s.options.Changed:
		return true, nil
	case <-process.Done():
		return false, fmt.Errorf("component exited: %v", process.Err())
	}
}
