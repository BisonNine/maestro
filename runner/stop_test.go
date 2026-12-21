/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.bison9.com/maestro/config"
	"go.bison9.com/maestro/global"
)

// stopRun calls Stop and fails the test on an error.
func stopRun(t *testing.T, tr *testRunner, path string, force bool) *StopResult {
	t.Helper()
	res, err := tr.Stop(recProject, path, force)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	return res
}

// wantStopped fails unless sink got exactly one notification, for the stop.
func wantStopped(t *testing.T, sink *sinkRecorder) CallbackPayload {
	t.Helper()
	got := sink.got()
	if len(got) != 1 {
		t.Fatalf("notifications = %+v, want one", got)
	}
	cp := got[0]
	if cp.Event != callbackEventStopped || cp.ErrorCode != callbackErrorStopped || cp.ErrorMessage != reasonStopped {
		t.Errorf("notification event %q code %q message %q, want %s/%s/%s",
			cp.Event, cp.ErrorCode, cp.ErrorMessage, callbackEventStopped, callbackErrorStopped, reasonStopped)
	}
	return cp
}

// waitFor polls cond until it holds or 10 s pass.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitDone waits for every run of tr to end, failing after 10 s.
func waitDone(t *testing.T, tr *testRunner) {
	t.Helper()
	done := make(chan struct{})
	go func() { tr.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("runs did not end")
	}
}

func resultFileExists(tr *testRunner, uuid string) bool {
	_, err := os.Stat(filepath.Join(tr.tasks.GetResultsDir(recProject), uuid+".json"))
	return err == nil
}

// TestStop_LiveRun: without force, the call that is out returns and its result
// is kept; no task, QA or revision starts after the stop; the run ends with one
// stopped notification; the guards refuse while it stops and allow after; and
// the next task_run continues with nothing lost or counted twice.
func TestStop_LiveRun(t *testing.T) {
	d := newStageDispatcher(global.RunStageWorker)
	tr := newRecordRunner(t, t.TempDir(), d, "")
	alice := addTask(t, tr, "", true)
	bob := addTask(t, tr, "", false)
	sink := &sinkRecorder{}
	if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, sink.sink); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitReached(t, d, global.RunStageWorker)

	res := stopRun(t, tr, "", false)
	if len(res.Runs) != 1 || res.Runs[0].State != global.StopStateStopping || res.Runs[0].InFlight != 1 ||
		res.Runs[0].Kind != global.RunKindRun || res.Force {
		t.Fatalf("Stop = %+v, want one run stopping with 1 call out", res)
	}
	if again := stopRun(t, tr, "", false); len(again.Runs) != 1 || again.Runs[0].State != global.StopStateAlreadyStopping {
		t.Errorf("second Stop = %+v, want already_stopping", again)
	}
	status, err := tr.GetTaskStatus(recProject, "", "")
	if err != nil || len(status.Runs) != 1 || status.Runs[0].State != global.RunStateStopping {
		t.Errorf("task_status runs = %+v (%v), want one stopping", status.Runs, err)
	}
	if err := tr.WithTaskSetIdle(recProject, "main", "reset task set", func() error { return nil }); err == nil {
		t.Error("reset allowed while the run is stopping")
	}

	close(d.release)
	waitDone(t, tr)
	wantStopped(t, sink)
	wantNoRunFiles(t, tr)
	if n := d.callCount(global.RunStageQA); n != 0 {
		t.Errorf("QA calls after the stop = %d, want 0", n)
	}
	if n := d.callCount(global.RunStageWorker); n != 1 {
		t.Errorf("worker calls = %d, want 1 (no task started after the stop)", n)
	}
	a := getTaskIn(t, tr, alice.UUID)
	if a.Work.Status != global.ExecutionStatusWaiting || a.Work.Invocations != 1 || a.QA.Invocations != 0 || !resultFileExists(tr, alice.UUID) {
		t.Errorf("returned task: work %s/%d, QA %d, result saved %t; want waiting/1, 0, true",
			a.Work.Status, a.Work.Invocations, a.QA.Invocations, resultFileExists(tr, alice.UUID))
	}
	if b := getTaskIn(t, tr, bob.UUID); b.Work.Status != global.ExecutionStatusWaiting || b.Work.Invocations != 0 {
		t.Errorf("task not started: %s/%d, want waiting/0", b.Work.Status, b.Work.Invocations)
	}
	if err := tr.WithTaskSetIdle(recProject, "main", "reset task set", func() error { return nil }); err != nil {
		t.Errorf("reset refused after the run stopped: %v", err)
	}

	next := &sinkRecorder{}
	if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, next.sink); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	waitDone(t, tr)
	if got := next.got(); len(got) != 1 || got[0].Event != callbackEventCompleted {
		t.Errorf("second run notifications = %+v, want one completed", got)
	}
	a = getTaskIn(t, tr, alice.UUID)
	if a.Work.Status != global.ExecutionStatusDone || a.Work.Invocations != 1 || a.QA.Invocations != 1 {
		t.Errorf("continued task: work %s/%d, QA %d; want done/1, 1", a.Work.Status, a.Work.Invocations, a.QA.Invocations)
	}
	if n := d.callCount(global.RunStageWorker); n != 2 {
		t.Errorf("worker calls in all = %d, want 2 (the kept result is not redone)", n)
	}
}

// TestStop_WithoutForce_Stages: a stop while QA or a revision is out lets it
// return, starts nothing after it, and leaves the task where the next run
// picks it up.
func TestStop_WithoutForce_Stages(t *testing.T) {
	tests := []struct {
		name      string
		blockAt   string
		verdicts  []string
		wantWork  int // work invocations after the stopped run
		wantQA    int // QA invocations after the stopped run
		wantCalls map[string]int
	}{
		{name: "QA out", blockAt: global.RunStageQA, verdicts: []string{"fail", "pass"}, wantWork: 1, wantQA: 1,
			wantCalls: map[string]int{global.RunStageWorker: 1, global.RunStageQA: 1, global.RunStageRevision: 0}},
		{name: "revision out", blockAt: global.RunStageRevision, verdicts: []string{"fail", "pass"}, wantWork: 2, wantQA: 1,
			wantCalls: map[string]int{global.RunStageWorker: 1, global.RunStageQA: 1, global.RunStageRevision: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newStageDispatcher(tt.blockAt)
			d.qaVerdicts = tt.verdicts
			tr := newRecordRunner(t, t.TempDir(), d, "")
			task := addTask(t, tr, "", true)
			sink := &sinkRecorder{}
			if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, sink.sink); err != nil {
				t.Fatalf("Run: %v", err)
			}
			waitReached(t, d, tt.blockAt)
			stopRun(t, tr, "", false)
			close(d.release)
			waitDone(t, tr)
			wantStopped(t, sink)
			for stage, n := range tt.wantCalls {
				if got := d.callCount(stage); got != n {
					t.Errorf("%s calls = %d, want %d", stage, got, n)
				}
			}
			got := getTaskIn(t, tr, task.UUID)
			if got.Work.Status != global.ExecutionStatusWaiting || got.Work.Invocations != tt.wantWork || got.QA.Invocations != tt.wantQA {
				t.Errorf("task: work %s/%d, QA %d; want waiting/%d, %d", got.Work.Status, got.Work.Invocations, got.QA.Invocations, tt.wantWork, tt.wantQA)
			}

			if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, nil); err != nil {
				t.Fatalf("second Run: %v", err)
			}
			waitDone(t, tr)
			got = getTaskIn(t, tr, task.UUID)
			if got.Work.Status != global.ExecutionStatusDone || got.Work.Invocations != 2 || got.QA.Invocations != 2 || got.QA.Verdict != global.QAVerdictPass {
				t.Errorf("continued task: work %s/%d, QA %d %s; want done/2, 2 pass", got.Work.Status, got.Work.Invocations, got.QA.Invocations, got.QA.Verdict)
			}
			if n := d.callCount(global.RunStageRevision); n != 1 {
				t.Errorf("revision calls in all = %d, want 1", n)
			}
		})
	}
}

// TestStop_Force: the call that is out is aborted at once, without being
// counted and with nothing saved, at every stage; the next run does it again.
func TestStop_Force(t *testing.T) {
	tests := []struct {
		name     string
		blockAt  string
		verdicts []string
		wantWork int
		wantQA   int
		wantLog  string
	}{
		{name: "worker", blockAt: global.RunStageWorker, wantWork: 0, wantQA: 0, wantLog: "stopped during its worker call; the attempt is not counted"},
		{name: "QA", blockAt: global.RunStageQA, wantWork: 1, wantQA: 0, wantLog: "stopped during QA; the attempt is not counted"},
		{name: "revision", blockAt: global.RunStageRevision, verdicts: []string{"fail", "pass"}, wantWork: 1, wantQA: 1,
			wantLog: "stopped during a revision; the attempt is not counted"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newStageDispatcher(tt.blockAt)
			d.qaVerdicts = tt.verdicts
			tr := newRecordRunner(t, t.TempDir(), d, "")
			task := addTask(t, tr, "", true)
			sink := &sinkRecorder{}
			if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, sink.sink); err != nil {
				t.Fatalf("Run: %v", err)
			}
			waitReached(t, d, tt.blockAt)
			res := stopRun(t, tr, "", true)
			if len(res.Runs) != 1 || res.Runs[0].State != global.StopStateStopping || !res.Force {
				t.Fatalf("Stop = %+v", res)
			}
			waitDone(t, tr) // the blocked call is never released: it must be aborted
			wantStopped(t, sink)
			wantNoRunFiles(t, tr)
			got := getTaskIn(t, tr, task.UUID)
			if got.Work.Status != global.ExecutionStatusWaiting || got.Work.Invocations != tt.wantWork || got.QA.Invocations != tt.wantQA {
				t.Errorf("task: work %s/%d, QA %s/%d; want waiting/%d, %d",
					got.Work.Status, got.Work.Invocations, got.QA.Status, got.QA.Invocations, tt.wantWork, tt.wantQA)
			}
			if got.Work.InfraRetries != 0 || got.Work.Error != "" {
				t.Errorf("an aborted call was recorded as a failure: infra %d, error %q", got.Work.InfraRetries, got.Work.Error)
			}
			if tt.blockAt == global.RunStageWorker && resultFileExists(tr, task.UUID) {
				t.Error("an aborted worker call left a result file")
			}
			wantLogLines(t, tr, fmt.Sprintf("Task %d: %s", task.ID, tt.wantLog))

			close(d.release)
			if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, nil); err != nil {
				t.Fatalf("second Run: %v", err)
			}
			waitDone(t, tr)
			if got := getTaskIn(t, tr, task.UUID); got.Work.Status != global.ExecutionStatusDone {
				t.Errorf("continued task: %s, want done", got.Work.Status)
			}
		})
	}
}

// TestStop_PathAndProject: with a path only the run or dispatch working on
// that task set is stopped; without, every one in the project. A stopped
// dispatch's task stays waiting, and task_run with its path continues it.
func TestStop_PathAndProject(t *testing.T) {
	d := newStageDispatcher(global.RunStageWorker)
	tr := newRecordRunner(t, t.TempDir(), d, "")
	sinks := []*sinkRecorder{{}, {}}
	var paths, uuids []string
	for i := range sinks {
		res, err := tr.RunDispatch(context.Background(), &DispatchRequest{Project: recProject, Prompt: "Do the work."}, sinks[i].sink)
		if err != nil {
			t.Fatalf("RunDispatch: %v", err)
		}
		paths = append(paths, res.Path)
		uuids = append(uuids, res.UUID)
	}
	waitFor(t, "both calls out", func() bool { return d.callCount(global.RunStageWorker) == 2 })

	first := stopRun(t, tr, paths[0], false)
	if len(first.Runs) != 1 || first.Runs[0].Path != paths[0] || first.Runs[0].Kind != global.RunKindDispatch {
		t.Fatalf("Stop(%s) = %+v, want that dispatch only", paths[0], first)
	}
	all := stopRun(t, tr, "", true)
	states := map[string]string{}
	for _, info := range all.Runs {
		states[info.Path] = info.State
	}
	if states[paths[0]] != global.StopStateStopping || states[paths[1]] != global.StopStateStopping || len(all.Runs) != 2 {
		t.Fatalf("Stop(project, force) = %+v", all)
	}
	waitDone(t, tr)
	for i := range sinks {
		wantStopped(t, sinks[i])
		if task := getTaskIn(t, tr, uuids[i]); task.Work.Status != global.ExecutionStatusWaiting || task.Work.Invocations != 0 {
			t.Errorf("dispatch %d task: %s/%d, want waiting/0", i, task.Work.Status, task.Work.Invocations)
		}
	}
	wantNoRunFiles(t, tr)

	close(d.release)
	if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject, Path: paths[1]}, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitDone(t, tr)
	if task := getTaskIn(t, tr, uuids[1]); task.Work.Status != global.ExecutionStatusDone {
		t.Errorf("continued dispatch task: %s, want done", task.Work.Status)
	}
}

// TestStop_NothingRunning: nothing to stop is a plain answer, and no change.
func TestStop_NothingRunning(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), &stageDispatcher{}, "")
	res := stopRun(t, tr, "", false)
	if len(res.Runs) != 0 || res.Message != "Nothing is running in project rp." {
		t.Errorf("Stop = %+v", res)
	}
	res = stopRun(t, tr, "main", false)
	if len(res.Runs) != 0 || res.Message != "Nothing is running on task set main in project rp." {
		t.Errorf("Stop(main) = %+v", res)
	}
	if _, err := tr.Stop("nope", "", false); err == nil || err.Error() != "project not found: nope" {
		t.Errorf("Stop(unknown project) error = %v", err)
	}
	wantNoRunFiles(t, tr)
}

// TestStop_MarkerFromAnotherProcess: a run notices a stop request written by
// another process (its marker file) while a call is out, and with force
// aborts the call.
func TestStop_MarkerFromAnotherProcess(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%t", force), func(t *testing.T) {
			d := newStageDispatcher(global.RunStageWorker)
			tr := newRecordRunner(t, t.TempDir(), d, "")
			task := addTask(t, tr, "", false)
			sink := &sinkRecorder{}
			if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, sink.sink); err != nil {
				t.Fatalf("Run: %v", err)
			}
			waitReached(t, d, global.RunStageWorker)
			rec := onlyRecord(t, tr)
			marker := filepath.Join(tr.runsDir(recProject), rec.ID+global.RunStopSuffix)
			data, _ := json.Marshal(stopMarker{Force: force})
			if err := os.WriteFile(marker, data, 0o600); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "the run to see the request", func() bool {
				recs, _ := runFiles(t, tr)
				return len(recs) == 0 || recs[0].Stopping
			})
			if !force {
				close(d.release)
			}
			waitDone(t, tr)
			wantStopped(t, sink)
			wantNoRunFiles(t, tr)
			if got := getTaskIn(t, tr, task.UUID); force && got.Work.Invocations != 0 {
				t.Errorf("aborted call counted: invocations %d", got.Work.Invocations)
			}
			if force {
				close(d.release)
			}
		})
	}
}

// TestStop_TwoRunners: a runner other than the one running the run (as a
// second Maestro on the same directory) stops it.
func TestStop_TwoRunners(t *testing.T) {
	dir := t.TempDir()
	d := newStageDispatcher(global.RunStageWorker)
	alice := newRecordRunner(t, dir, d, "")
	addTask(t, alice, "", false)
	addTask(t, alice, "", false)
	sink := &sinkRecorder{}
	if _, err := alice.Run(context.Background(), &global.RunRequest{Project: recProject}, sink.sink); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitReached(t, d, global.RunStageWorker)
	bob := newRecordRunner(t, dir, &stageDispatcher{}, "")
	if res := stopRun(t, bob, "", false); len(res.Runs) != 1 || res.Runs[0].State != global.StopStateStopping {
		t.Fatalf("Stop from the other runner = %+v", res)
	}
	close(d.release)
	waitDone(t, alice)
	wantStopped(t, sink)
	if n := d.callCount(global.RunStageWorker); n != 1 {
		t.Errorf("worker calls = %d, want 1", n)
	}
	wantNoRunFiles(t, alice)
}

// TestStop_InterruptedRun: an interrupted run or dispatch is marked stopped
// and never resumed; the call it had out is given back; its caller is told
// once through Recover; a second Stop says it is already stopped.
func TestStop_InterruptedRun(t *testing.T) {
	for _, state := range []string{global.RunStateRunning, global.RunStateResumePending, global.RunStateInterrupted} {
		t.Run(state, func(t *testing.T) {
			d := newStageDispatcher("")
			tr := newRecordRunner(t, t.TempDir(), d, "")
			task := addTask(t, tr, "", false)
			if _, err := tr.tasks.UpdateTask(recProject, task.UUID, map[string]interface{}{
				"work": map[string]interface{}{"invocations": 1},
			}); err != nil {
				t.Fatal(err)
			}
			rec := RunRecord{ID: "dead-stop", State: state, TaskSets: []string{"main"},
				InFlight: map[string]string{task.UUID: global.RunStageWorker}}
			if state != global.RunStateRunning {
				now := time.Now() // already normalised when it was found
				rec.InterruptedAt = &now
				rec.InFlight = nil
				if _, err := tr.tasks.UpdateTask(recProject, task.UUID, map[string]interface{}{
					"work": map[string]interface{}{"invocations": 0},
				}); err != nil {
					t.Fatal(err)
				}
			}
			writeDeadRecord(t, tr, rec)

			res := stopRun(t, tr, "main", false)
			if len(res.Runs) != 1 || res.Runs[0].State != global.StopStateStopped || res.Runs[0].InFlight != 0 {
				t.Fatalf("Stop = %+v, want the run stopped", res)
			}
			after := onlyRecord(t, tr)
			if after.State != global.RunStateStopped || after.Reason != reasonStopped || after.InterruptedAt == nil {
				t.Errorf("record state %q reason %q interrupted %v", after.State, after.Reason, after.InterruptedAt)
			}
			if got := getTaskIn(t, tr, task.UUID); got.Work.Invocations != 0 || got.Work.Status != global.ExecutionStatusWaiting {
				t.Errorf("task %s/%d, want waiting/0", got.Work.Status, got.Work.Invocations)
			}
			if again := stopRun(t, tr, "", false); len(again.Runs) != 1 || again.Runs[0].State != global.StopStateAlreadyStopped {
				t.Errorf("second Stop = %+v, want already_stopped", again)
			}
			if status, err := tr.GetTaskStatus(recProject, "", ""); err != nil || len(status.Runs) != 1 || status.Runs[0].State != global.RunStateStopped {
				t.Errorf("task_status runs = %+v (%v), want one stopped", status.Runs, err)
			}

			// Recover without a sink keeps it; with one, tells its caller once.
			tr.Recover(RecoverOptions{Resume: true})
			if recs, _ := runFiles(t, tr); len(recs) != 1 {
				t.Fatalf("records after Recover without a sink = %d, want 1", len(recs))
			}
			sink := &sinkRecorder{}
			var asked []RunInfo
			tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
			tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
			waitDone(t, tr)
			wantStopped(t, sink)
			wantNoRunFiles(t, tr)
			if n := d.callCount(global.RunStageWorker); n != 0 {
				t.Errorf("a stopped run was resumed: %d worker calls", n)
			}
		})
	}
}

// TestStop_RecoveryOff: a stopped interrupted run is told about even when
// automatic resume is off, and a task_run covering it continues its tasks.
func TestStop_RecoveryOffAndTaskRun(t *testing.T) {
	d := newStageDispatcher("")
	tr := newRecordRunner(t, t.TempDir(), d, "")
	task := addTask(t, tr, "", false)
	writeDeadRecord(t, tr, RunRecord{ID: "dead-off", TaskSets: []string{"main"}})
	stopRun(t, tr, "", false)

	tr.Recover(RecoverOptions{Resume: false})
	if recs, _ := runFiles(t, tr); len(recs) != 1 || recs[0].State != global.RunStateStopped {
		t.Fatalf("records = %+v, want the stopped one", recs)
	}
	if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitDone(t, tr)
	wantNoRunFiles(t, tr)
	if got := getTaskIn(t, tr, task.UUID); got.Work.Status != global.ExecutionStatusDone {
		t.Errorf("task %s, want done", got.Work.Status)
	}
}

// TestStop_RecoveryWait: a stop ends a run waiting for a failed model to come
// back at once.
func TestStop_RecoveryWait(t *testing.T) {
	d := newStageDispatcher("")
	d.failWorker = true
	d.recovery = &config.LLMRecoveryConfig{TestPrompt: "probe", TestScheduleSeconds: []int{600}, AbortAfterSeconds: 3600}
	tr := newRecordRunner(t, t.TempDir(), d, "")
	addTask(t, tr, "", false)
	sink := &sinkRecorder{}
	if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, sink.sink); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitFor(t, "recovery mode", func() bool {
		return strings.Contains(projectLog(t, tr, recProject), "Recovery mode: waiting")
	})
	stopRun(t, tr, "", false)
	waitDone(t, tr)
	wantStopped(t, sink)
	wantNoRunFiles(t, tr)
}

// TestStop_RacesNaturalEnd: a stop that arrives as the run ends never adds a
// notification or loses one: the run ends with exactly one, stopped or not.
// One arriving while the run is reporting says it is finishing.
func TestStop_RacesNaturalEnd(t *testing.T) {
	d := &stageDispatcher{}
	tr := newRecordRunner(t, t.TempDir(), d, `"rate_limit": {"max_requests": 1000, "period_seconds": 60},`)
	events := map[string]int{}
	for i := 0; i < 30; i++ {
		addTask(t, tr, "", false)
		sink := &sinkRecorder{}
		if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, sink.sink); err != nil {
			t.Fatalf("Run: %v", err)
		}
		time.Sleep(time.Duration(rand.Intn(3000)) * time.Microsecond)
		if _, err := tr.Stop(recProject, "", i%2 == 0); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		waitDone(t, tr)
		got := sink.got()
		if len(got) != 1 || (got[0].Event != callbackEventCompleted && got[0].Event != callbackEventStopped) {
			t.Fatalf("round %d: notifications = %+v, want one", i, got)
		}
		events[got[0].Event]++
		wantNoRunFiles(t, tr)
	}
	t.Logf("ends: %v", events)

	addTask(t, tr, "", false)
	sink := &sinkRecorder{}
	var during *StopResult
	notify := func(payload []byte) {
		during, _ = tr.Stop(recProject, "", false)
		sink.sink(payload)
	}
	if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, notify); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitDone(t, tr)
	if got := sink.got(); len(got) != 1 || got[0].Event != callbackEventCompleted {
		t.Errorf("notifications = %+v, want one completed", got)
	}
	if during == nil || len(during.Runs) != 1 || during.Runs[0].State != global.StopStateFinishing {
		t.Errorf("Stop while reporting = %+v, want finishing", during)
	}
	wantNoRunFiles(t, tr)
}

// TestStop_AwaitingDelivery: a run whose work is over and only awaits the
// host's confirmation is left alone.
func TestStop_AwaitingDelivery(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), &stageDispatcher{}, "")
	addTask(t, tr, "", false)
	sink := &sinkRecorder{}
	if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject, ConfirmDelivery: true}, sink.sink); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitDone(t, tr)
	before := onlyRecord(t, tr)
	res := stopRun(t, tr, "", true)
	if len(res.Runs) != 1 || res.Runs[0].State != global.StopStateAwaitingDelivery {
		t.Fatalf("Stop = %+v, want awaiting_delivery", res)
	}
	after := onlyRecord(t, tr)
	if after.State != before.State || len(after.Outbox) != 1 || after.Stopping {
		t.Errorf("record changed: %+v", after)
	}
	if _, others := runFiles(t, tr); len(others) != 1 { // its lock file only
		t.Errorf("files beside the record: %v", others)
	}
	tr.Delivered(recProject, before.ID, "main")
	wantNoRunFiles(t, tr)
}
