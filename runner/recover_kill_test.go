//go:build unix

/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package runner

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.bison9.com/maestro/global"
)

// Environment of the helper process the recovery tests start.
const (
	recoverDirEnv    = "MAESTRO_RECOVER_HELPER_DIR"
	recoverModeEnv   = "MAESTRO_RECOVER_HELPER_MODE"
	recoverSignalEnv = "MAESTRO_RECOVER_HELPER_SIGNAL"
)

// Stages at which the helper process is killed.
const (
	killPreflight = "preflight" // blocked in the pre-flight check, before the first worker
	killWorker    = "worker"    // in the first worker call
	killQA        = "qa"        // in the first QA call
	killRevision  = "revision"  // in the revision after a QA verdict "fail"
	killLastQA    = "last-qa"   // in the second (last allowed) QA call, after a revision
	killSink      = "sink"      // after the last task, while the callback is handed over
	killDispatch  = "dispatch"  // in the worker call of a task_dispatch
	killConfirm   = "confirm"   // two task sets delivered, only one confirmed
	killOutbox    = "outbox"    // ConfirmDelivery: notification recorded, kept in the sink
	killIDRun     = "id-run"    // as killWorker, with run id chosenRunID
	killIDDisp    = "id-disp"   // as killDispatch, with run id chosenRunID
)

// recoverTarget is the target the helper's runs carry.
const recoverTarget = `{"chat":"alice"}`

// TestRecoverHelperProcess is not a test: run by startKillHelper in a child
// process, it starts a run (or dispatch) on the parent's directory that stops
// at the mode's stage, writes the signal file once there, and waits to be
// killed. It exits by itself when its standard input, a pipe from the parent,
// reaches end of file.
func TestRecoverHelperProcess(t *testing.T) {
	dir := os.Getenv(recoverDirEnv)
	if dir == "" {
		t.Skip("helper process for the recovery tests")
	}
	mode := os.Getenv(recoverModeEnv)
	signal := os.Getenv(recoverSignalEnv)
	signalNow := func() {
		if err := os.WriteFile(signal, []byte("blocked"), 0o600); err != nil {
			t.Errorf("write signal: %v", err)
		}
	}

	d := newStageDispatcher("")
	d.onBlock = signalNow
	switch mode {
	case killPreflight:
		d.blockTest = true
	case killWorker, killDispatch, killIDRun, killIDDisp:
		d.blockAt = global.RunStageWorker
	case killQA:
		d.blockAt = global.RunStageQA
	case killRevision:
		d.blockAt = global.RunStageRevision
		d.qaVerdicts = []string{"fail"}
	case killLastQA:
		d.blockAt = global.RunStageQA
		d.blockSkip = 1
		d.qaVerdicts = []string{"fail"}
	}
	tr := newRecordRunner(t, dir, d, "")

	req := &global.RunRequest{Project: recProject, Target: json.RawMessage(recoverTarget)}
	runID := ""
	if mode == killIDRun || mode == killIDDisp {
		runID = chosenRunID
	}
	req.RunID = runID
	var notify CompletionSink
	switch mode {
	case killOutbox:
		req.ConfirmDelivery = true
		notify = func([]byte) { signalNow(); select {} }
	case killSink:
		notify = func([]byte) { signalNow(); select {} }
	case killConfirm:
		req.ConfirmDelivery = true
		var mu sync.Mutex
		handed := 0
		notify = func(payload []byte) {
			var cp CallbackPayload
			if err := json.Unmarshal(payload, &cp); err != nil {
				t.Errorf("payload: %v", err)
			}
			if cp.Path == "main" {
				tr.Delivered(cp.Project, cp.RunID, cp.Path)
			}
			mu.Lock()
			handed++
			mu.Unlock()
		}
	}

	if mode == killDispatch || mode == killIDDisp {
		if _, err := tr.RunDispatch(context.Background(), &DispatchRequest{
			Project: recProject, Prompt: "Do the work.", Target: json.RawMessage(recoverTarget), RunID: runID,
		}, nil); err != nil {
			t.Fatalf("helper RunDispatch: %v", err)
		}
	} else if _, err := tr.Run(context.Background(), req, notify); err != nil {
		t.Fatalf("helper Run: %v", err)
	}
	if mode == killConfirm {
		tr.Wait() // the run ends; one notification stays unconfirmed
		signalNow()
	}
	_, _ = io.Copy(io.Discard, os.Stdin) // until killed, or the parent dies
	os.Exit(0)
}

// startKillHelper runs TestRecoverHelperProcess on dir in mode and returns
// once it has reached its stage. The returned function kills it (SIGKILL)
// and waits for it; it is also called when the test ends.
func startKillHelper(t *testing.T, dir, mode string) (kill func()) {
	t.Helper()
	signal := filepath.Join(t.TempDir(), "blocked")
	cmd := exec.Command(os.Args[0], "-test.run=^TestRecoverHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(), recoverDirEnv+"="+dir, recoverModeEnv+"="+mode, recoverSignalEnv+"="+signal)
	if _, err := cmd.StdinPipe(); err != nil {
		t.Fatalf("helper stdin: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	killed := false
	kill = func() {
		if !killed {
			killed = true
			_ = cmd.Process.Kill()
			t.Logf("helper ended: %v", <-exited)
		}
	}
	t.Cleanup(kill)

	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(signal); err == nil {
			return kill
		}
		select {
		case err := <-exited:
			killed = true
			t.Fatalf("helper exited before reaching %s: %v", mode, err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("helper never reached %s", mode)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestRecover_AfterKill: a run is killed at each stage, then a new process
// recovers it. Recover without resume marks it interrupted and gives back the
// cut-off call once, however often it is called; Recover with resume then
// finishes the tasks with exact invocation counts, tells the caller once,
// and removes the record.
func TestRecover_AfterKill(t *testing.T) {
	tests := []struct {
		mode       string
		refundLine string // "" when nothing was cut off
		afterKill  func(t *testing.T, task *global.Task)
		wantWork   int
		wantQA     int
		wantCalls  map[string]int // model calls made by the recovering process
		wantLeft   int
	}{
		{mode: killPreflight, wantWork: 1, wantQA: 1, wantLeft: 1,
			afterKill: func(t *testing.T, task *global.Task) {
				if task.Work.Invocations != 0 {
					t.Errorf("work invocations after the kill = %d, want 0", task.Work.Invocations)
				}
			},
			wantCalls: map[string]int{global.RunStageWorker: 1, global.RunStageQA: 1}},
		{mode: killWorker, refundLine: "Task 1: interrupted during its worker call; the attempt is not counted",
			wantWork: 1, wantQA: 1, wantLeft: 1,
			afterKill: func(t *testing.T, task *global.Task) {
				if task.Work.Invocations != 0 || task.Work.Status != global.ExecutionStatusWaiting {
					t.Errorf("after recovery: work %s/%d, want waiting/0", task.Work.Status, task.Work.Invocations)
				}
			},
			wantCalls: map[string]int{global.RunStageWorker: 1, global.RunStageQA: 1}},
		{mode: killQA, refundLine: "Task 1: interrupted during QA; the attempt is not counted",
			wantWork: 1, wantQA: 1, wantLeft: 1,
			afterKill: func(t *testing.T, task *global.Task) {
				if task.QA.Invocations != 0 || task.QA.Status != global.ExecutionStatusWaiting {
					t.Errorf("after recovery: qa %s/%d, want waiting/0", task.QA.Status, task.QA.Invocations)
				}
			},
			wantCalls: map[string]int{global.RunStageQA: 1}},
		{mode: killRevision, refundLine: "Task 1: interrupted during a revision; the attempt is not counted",
			wantWork: 2, wantQA: 2, wantLeft: 1,
			afterKill: func(t *testing.T, task *global.Task) {
				if task.Work.Invocations != 1 || task.Work.Status != global.ExecutionStatusWaiting || task.QA.Verdict != "fail" {
					t.Errorf("after recovery: work %s/%d, verdict %q; want waiting/1, fail", task.Work.Status, task.Work.Invocations, task.QA.Verdict)
				}
			},
			wantCalls: map[string]int{global.RunStageRevision: 1, global.RunStageQA: 1}},
		// The task interrupted in its last allowed QA call used to look done
		// (a revision saves work as done) with QA stuck in processing.
		{mode: killLastQA, refundLine: "Task 1: interrupted during QA; the attempt is not counted",
			wantWork: 2, wantQA: 2, wantLeft: 1,
			afterKill: func(t *testing.T, task *global.Task) {
				if task.Work.Status != global.ExecutionStatusWaiting || task.QA.Status != global.ExecutionStatusWaiting || task.QA.Invocations != 1 {
					t.Errorf("after recovery: work %s, qa %s/%d; want waiting, waiting/1", task.Work.Status, task.QA.Status, task.QA.Invocations)
				}
			},
			wantCalls: map[string]int{global.RunStageQA: 1}},
		{mode: killSink, wantWork: 1, wantQA: 1, wantLeft: 0,
			afterKill: func(t *testing.T, task *global.Task) {
				if task.Work.Status != global.ExecutionStatusDone {
					t.Errorf("after the kill the task is %s, want done", task.Work.Status)
				}
			},
			wantCalls: map[string]int{}},
	}
	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			dir := t.TempDir()
			tr := newRecordRunner(t, dir, &stageDispatcher{}, "")
			task := addTask(t, tr, "", true)

			kill := startKillHelper(t, dir, tt.mode)
			runID := onlyRecord(t, tr).ID
			kill()

			// A new process, without resume: marked interrupted, the cut-off
			// call given back once.
			d := newStageDispatcher("")
			fresh := newRecordRunner(t, dir, d, "")
			for i := 0; i < 2; i++ {
				fresh.Recover(RecoverOptions{Resume: false})
			}
			rec := onlyRecord(t, fresh)
			if rec.State != global.RunStateInterrupted || rec.Reason != reasonResumeOff || rec.InterruptedAt == nil || len(rec.InFlight) != 0 {
				t.Errorf("record after Recover without resume: state %q, reason %q, interrupted at %v, in flight %v",
					rec.State, rec.Reason, rec.InterruptedAt, rec.InFlight)
			}
			tt.afterKill(t, getTaskIn(t, fresh, task.UUID))
			status, err := fresh.GetTaskStatus(recProject, "", "")
			if err != nil {
				t.Fatalf("task status: %v", err)
			}
			if len(status.Runs) != 1 || status.Runs[0].State != global.RunStateInterrupted || status.Runs[0].Reason != reasonResumeOff || status.RunInProgress {
				t.Errorf("task_status runs = %+v, run_in_progress %t", status.Runs, status.RunInProgress)
			}
			if n := strings.Count(projectLog(t, fresh, recProject), "interrupted during"); tt.refundLine != "" && n != 1 {
				t.Errorf("%d refund log line(s), want 1", n)
			}

			// Now with resume.
			sink := &sinkRecorder{}
			var asked []RunInfo
			fresh.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
			fresh.Wait()

			wantNoRunFiles(t, fresh)
			final := getTaskIn(t, fresh, task.UUID)
			if final.Work.Status != global.ExecutionStatusDone || final.QA.Status != global.ExecutionStatusDone || final.QA.Verdict != "pass" {
				t.Errorf("task ended work %s, qa %s, verdict %q; want done, done, pass", final.Work.Status, final.QA.Status, final.QA.Verdict)
			}
			if final.Work.Invocations != tt.wantWork || final.QA.Invocations != tt.wantQA {
				t.Errorf("invocations: work %d, qa %d; want %d, %d", final.Work.Invocations, final.QA.Invocations, tt.wantWork, tt.wantQA)
			}
			for _, stage := range []string{global.RunStageWorker, global.RunStageQA, global.RunStageRevision} {
				if got := d.callCount(stage); got != tt.wantCalls[stage] {
					t.Errorf("%s calls after the restart = %d, want %d", stage, got, tt.wantCalls[stage])
				}
			}
			if len(asked) != 1 || asked[0].ID != runID || compactJSON(asked[0].Target) != recoverTarget || asked[0].Resumes != 0 {
				t.Errorf("Attach asked about %+v, want run %s with its target", asked, runID)
			}
			got := sink.got()
			if len(got) != 1 || got[0].Event != callbackEventCompleted || got[0].RunID != runID || got[0].Resumes != 1 || got[0].Path != "main" {
				t.Errorf("callbacks = %+v, want one completed for main, run %s, resumes 1", got, runID)
			}

			lines := []string{
				"Run interrupted: the process stopped while it was running (run " + runID[:8] + ").",
				"Run " + runID[:8] + " not resumed: " + reasonResumeOff + ".",
				"Run " + runID[:8] + " resumed after an interruption (resume 1 of 3): " + strconv.Itoa(tt.wantLeft) + " task(s) left",
			}
			if tt.refundLine != "" {
				lines = append(lines, tt.refundLine)
			}
			wantLogLines(t, fresh, lines...)
			if n := strings.Count(projectLog(t, fresh, recProject), "not resumed: "+reasonResumeOff); n != 1 {
				t.Errorf("'not resumed' logged %d times for two Recover calls, want once", n)
			}

			// The worker's prompt and response from the first process stay in
			// the result file's history.
			if tt.mode == killQA || tt.mode == killLastQA {
				wantWorkerHistory(t, fresh, task.UUID)
			}
		})
	}
}

// TestRecover_DispatchAfterKill: a dispatch killed in its worker call is
// resumed like a run and tells its caller once.
func TestRecover_DispatchAfterKill(t *testing.T) {
	dir := t.TempDir()
	tr := newRecordRunner(t, dir, &stageDispatcher{}, "")
	kill := startKillHelper(t, dir, killDispatch)
	rec := onlyRecord(t, tr)
	kill()

	d := newStageDispatcher("")
	fresh := newRecordRunner(t, dir, d, "")
	sink := &sinkRecorder{}
	var asked []RunInfo
	fresh.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
	fresh.Wait()

	wantNoRunFiles(t, fresh)
	if len(asked) != 1 || asked[0].Kind != global.RunKindDispatch {
		t.Errorf("Attach asked about %+v, want the dispatch", asked)
	}
	got := sink.got()
	if len(got) != 1 || got[0].Event != callbackEventCompleted || got[0].Path != rec.Path || got[0].Resumes != 1 {
		t.Fatalf("callbacks = %+v, want one completed for %s", got, rec.Path)
	}
	if len(got[0].Tasks) != 1 {
		t.Fatalf("callback tasks = %+v", got[0].Tasks)
	}
	task := getTaskIn(t, fresh, got[0].Tasks[0].UUID)
	if task.Work.Status != global.ExecutionStatusDone || task.Work.Invocations != 1 || d.callCount(global.RunStageWorker) != 1 {
		t.Errorf("task %s with %d invocation(s), %d worker call(s); want done, 1, 1",
			task.Work.Status, task.Work.Invocations, d.callCount(global.RunStageWorker))
	}
	wantLogLines(t, fresh,
		"Dispatch interrupted: the process stopped while it was running (run "+rec.ID[:8]+", path '"+rec.Path+"').",
		"Task 1: interrupted during its worker call; the attempt is not counted",
		"Dispatch "+rec.ID[:8]+" resumed after an interruption (resume 1 of 3): 1 task(s) left")
}

// TestRecover_SupersededByTaskRun: with no resume (stand-alone), a task_run
// covering a run interrupted in its last allowed QA call supersedes it: the
// call is given back, the run's record goes, and the task finishes.
func TestRecover_SupersededByTaskRun(t *testing.T) {
	dir := t.TempDir()
	tr := newRecordRunner(t, dir, &stageDispatcher{}, "")
	task := addTask(t, tr, "", true)
	kill := startKillHelper(t, dir, killLastQA)
	runID := onlyRecord(t, tr).ID
	kill()

	d := newStageDispatcher("")
	fresh := newRecordRunner(t, dir, d, "")
	sink := &sinkRecorder{}
	res, err := fresh.Run(context.Background(), &global.RunRequest{Project: recProject}, sink.sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.TasksFound != 1 {
		t.Fatalf("Run found %d task(s), want the interrupted one", res.TasksFound)
	}
	fresh.Wait()

	wantNoRunFiles(t, fresh)
	final := getTaskIn(t, fresh, task.UUID)
	if final.Work.Status != global.ExecutionStatusDone || final.QA.Verdict != "pass" || final.Work.Invocations != 2 || final.QA.Invocations != 2 {
		t.Errorf("task: work %s/%d, qa %s/%d verdict %q; want done/2, done/2 pass",
			final.Work.Status, final.Work.Invocations, final.QA.Status, final.QA.Invocations, final.QA.Verdict)
	}
	if got := sink.got(); len(got) != 1 || got[0].Event != callbackEventCompleted || got[0].Resumes != 0 {
		t.Errorf("callbacks = %+v, want one completed for the new run", got)
	}
	wantLogLines(t, fresh,
		"Interrupted run "+runID[:8]+" superseded by a new run",
		"Task 1: interrupted during QA; the attempt is not counted")
}

// TestRecover_DeliveryAcrossRestart: a run with ConfirmDelivery over two task
// sets hands both notifications over; the host confirms one and the process
// is killed. The record stays, live, until then; after the restart only the
// unconfirmed notification is handed over again, unchanged, and confirming it
// removes the record.
func TestRecover_DeliveryAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	tr := newRecordRunner(t, dir, &stageDispatcher{}, "")
	addTask(t, tr, "", false)
	if _, err := tr.tasks.CreateTaskSet(recProject, "second", "Second", "", nil, false, global.Limits{}, true, ""); err != nil {
		t.Fatalf("create task set: %v", err)
	}
	if _, err := tr.tasks.CreateTask(recProject, "second", "Task", "", &global.WorkExecution{Prompt: "Do the work."}, nil); err != nil {
		t.Fatalf("create task: %v", err)
	}

	kill := startKillHelper(t, dir, killConfirm)
	rec := onlyRecord(t, tr)
	if rec.State != global.RunStateAwaitingDelivery || len(rec.Outbox) != 1 || rec.Outbox["second"] == nil {
		t.Fatalf("record before the kill: state %q, outbox %v", rec.State, rec.Outbox)
	}
	if !lockTaken(t, filepath.Join(tr.runsDir(recProject), rec.ID+global.RunLockSuffix)) {
		t.Error("a run awaiting delivery does not hold its lock")
	}
	if status, _ := tr.GetTaskStatus(recProject, "", ""); status.RunInProgress || len(status.Runs) != 0 {
		t.Errorf("task_status shows a run awaiting delivery: in progress %t, runs %+v", status.RunInProgress, status.Runs)
	}
	var before CallbackPayload
	_ = json.Unmarshal(rec.Outbox["second"], &before)
	kill()

	fresh := newRecordRunner(t, dir, &stageDispatcher{}, "")
	sink := &sinkRecorder{}
	var asked []RunInfo
	fresh.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
	fresh.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)}) // held now: nothing more
	got := sink.got()
	if len(got) != 1 || got[0].Path != "second" || got[0].RunID != rec.ID || !got[0].CompletedAt.Equal(before.CompletedAt) {
		t.Fatalf("handed over again: %+v, want only the unconfirmed 'second' as it was", got)
	}
	if recs, _ := runFiles(t, fresh); len(recs) != 1 {
		t.Fatalf("record gone before the confirmation")
	}
	fresh.Delivered(recProject, rec.ID, "second")
	wantNoRunFiles(t, fresh)
}

// TestRecover_KilledWhileHandingOver: a run with ConfirmDelivery killed after
// recording its notification and while the host held it hands over that same
// notification once after the restart, and goes once it is confirmed.
func TestRecover_KilledWhileHandingOver(t *testing.T) {
	dir := t.TempDir()
	tr := newRecordRunner(t, dir, &stageDispatcher{}, "")
	addTask(t, tr, "", false)
	kill := startKillHelper(t, dir, killOutbox)
	rec := onlyRecord(t, tr)
	if len(rec.Outbox) != 1 || rec.Outbox["main"] == nil {
		t.Fatalf("record before the kill: %+v", rec)
	}
	var before CallbackPayload
	_ = json.Unmarshal(rec.Outbox["main"], &before)
	kill()

	d := newStageDispatcher("")
	fresh := newRecordRunner(t, dir, d, "")
	sink := &sinkRecorder{}
	var asked []RunInfo
	fresh.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
	fresh.Wait()
	got := sink.got()
	if len(got) != 1 || got[0].RunID != rec.ID || !got[0].CompletedAt.Equal(before.CompletedAt) {
		t.Fatalf("handed over after the restart: %+v, want the recorded notification once", got)
	}
	if n := d.callCount(global.RunStageWorker); n != 0 {
		t.Errorf("%d worker call(s) after the restart, want 0", n)
	}
	fresh.Delivered(recProject, rec.ID, "main")
	wantNoRunFiles(t, fresh)
}

// TestRecover_ChosenRunIDAfterKill: after a restart, a run or dispatch
// started with a chosen run id is described to the host (RunInfo) and
// reports (CallbackPayload) with that id and its project's name.
func TestRecover_ChosenRunIDAfterKill(t *testing.T) {
	for mode, kind := range map[string]string{killIDRun: global.RunKindRun, killIDDisp: global.RunKindDispatch} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			tr := newRecordRunner(t, dir, &stageDispatcher{}, "")
			if kind == global.RunKindRun {
				addTask(t, tr, "", false)
			}
			kill := startKillHelper(t, dir, mode)
			if id := onlyRecordID(t, tr); id != chosenRunID {
				t.Errorf("record id = %s, want %s", id, chosenRunID)
			}
			kill()

			fresh := newRecordRunner(t, dir, newStageDispatcher(""), "")
			sink := &sinkRecorder{}
			var asked []RunInfo
			fresh.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
			fresh.Wait()
			if len(asked) != 1 || asked[0].ID != chosenRunID || asked[0].Kind != kind || asked[0].Project != recProject {
				t.Errorf("Attach asked about %+v, want run %s (%s) of %s", asked, chosenRunID, kind, recProject)
			}
			got := sink.got()
			if len(got) != 1 || got[0].RunID != chosenRunID || got[0].Project != recProject {
				t.Errorf("callbacks = %+v, want one for run %s of %s", got, chosenRunID, recProject)
			}
		})
	}
}
