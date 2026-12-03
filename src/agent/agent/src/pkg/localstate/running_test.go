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

package localstate

import (
	"testing"
	"time"

	"github.com/TencentBlueKing/bk-ci/agent/src/pkg/api"
)

func TestUnstartedReservationExpiresOnRestart(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err = s.RememberRunning("build-1"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Accepted("build-1"); err != nil || !ok {
		t.Fatal("reservation lost before restart", err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now = now.Add(4 * time.Hour)
	s.nowFn = func() time.Time { return now }
	if ok, err := s.Accepted("build-1"); ok || err != nil {
		t.Fatal("previous reservation without a worker survived restart", err)
	}
	if err = s.RememberAccepted("build-1", 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	now = now.Add(16 * time.Minute)
	if ok, err := s.Accepted("build-1"); ok || err != nil {
		t.Fatal("completed build never expired", err)
	}
}

func TestRunningMarkerAndLegacyFormat(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	st.nowFn = func() time.Time { return now }
	if err = st.RememberRunning("live"); err != nil {
		t.Fatal(err)
	}
	info := &api.ThirdPartyBuildInfo{
		BuildId: "live", ProjectId: "own", Workspace: "private",
		DockerBuildInfo: &api.ThirdPartyDockerBuildInfo{SecretKey: "private"},
	}
	if err = st.BindWorker("live", info, 0, "full-container-id"); err != nil {
		t.Fatal(err)
	}
	if err = st.RememberAccepted("legacy", 90*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	now = now.Add(4 * time.Hour)
	for i := 0; i < 64; i++ {
		if err = st.RememberAccepted("done", FinishedBuildTTL); err != nil {
			t.Fatal(err)
		}
	}
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	reopened.nowFn = func() time.Time { return now }
	if keys, err := reopened.PreviousWorkerKeys(); err != nil || len(keys) != 1 || keys[0] != "live" {
		t.Fatal(keys, err)
	}
	ok, worker, err := reopened.BuildAcceptance("live")
	if err != nil || ok || worker == nil || worker.ContainerID != "full-container-id" ||
		worker.Build.ProjectId != "own" || worker.Build.Workspace != "" || worker.Build.DockerBuildInfo != nil {
		t.Fatal(ok, worker, err)
	}
	if ok, err := reopened.Accepted("legacy"); err != nil || ok {
		t.Fatal("old 90-day marker blocked retry", err)
	}
	if ok, err := reopened.Accepted("done"); err != nil || !ok {
		t.Fatal("lost completion", err)
	}
	if err = reopened.BindWorker("done", &api.ThirdPartyBuildInfo{}, 0, "late"); err == nil {
		t.Fatal("late bind overwrote completion")
	}
}
