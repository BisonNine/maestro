/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package runner

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.bison9.com/maestro/global"
)

const deadDispatchPath = "dispatch/dead0301"

// addDeadDispatch creates a dispatch's task set (with its task unless empty)
// and the record of the dispatch, interrupted.
func addDeadDispatch(t *testing.T, tr *testRunner, empty bool) *global.Task {
	t.Helper()
	if _, err := tr.tasks.CreateTaskSet(recProject, deadDispatchPath, "Dispatch", "", nil, false, global.Limits{}, true, ""); err != nil {
		t.Fatal(err)
	}
	var task *global.Task
	if !empty {
		var err error
		if task, err = tr.tasks.CreateTask(recProject, deadDispatchPath, "Dispatch", "", &global.WorkExecution{Prompt: "Do the work."}, nil); err != nil {
			t.Fatal(err)
		}
	}
	writeDeadRecord(t, tr, RunRecord{ID: "dead0301-dispatch", Kind: global.RunKindDispatch, Path: deadDispatchPath, TaskSets: []string{deadDispatchPath}, CreatedTaskSet: true})
	return task
}

func runPathWithSink(t *testing.T, tr *testRunner, path string) (*global.RunResult, []CallbackPayload) {
	t.Helper()
	sink := &sinkRecorder{}
	res, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject, Path: path}, sink.sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	tr.Wait()
	return res, sink.got()
}

// TestDispatch_NotTakenByRun: a task_run without a path leaves alone an
// interrupted dispatch waiting out its resume delay (its record started an
// hour ago); the dispatch is resumed later and tells its own caller.
func TestDispatch_NotTakenByRun(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	task := addDeadDispatch(t, tr, false)
	tr.Recover(RecoverOptions{Resume: true, ResumeDelay: 2 * time.Hour, Attach: (&sinkRecorder{}).attach(new([]RunInfo))})

	res, got := runPathWithSink(t, tr, "")
	if res.TasksFound != 0 || len(got) != 0 {
		t.Errorf("run found %d task(s) and sent %+v; want none", res.TasksFound, got)
	}
	if st := getTaskIn(t, tr, task.UUID).Work.Status; st != global.ExecutionStatusWaiting {
		t.Errorf("dispatch's task is %s, want waiting", st)
	}
	if rec := onlyRecord(t, tr); rec.ID != "dead0301-dispatch" {
		t.Errorf("record %s left, want the dispatch's", rec.ID)
	}

	sink := &sinkRecorder{}
	tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(new([]RunInfo))})
	tr.Wait()
	wantOneCallback(t, sink.got(), deadDispatchPath, callbackEventCompleted)
	wantNoRunFiles(t, tr)
}

// TestDispatch_ExplicitPathTakesOver: stand-alone, an interrupted dispatch is
// continued only by a task_run naming its path, which reports to its own
// caller.
func TestDispatch_ExplicitPathTakesOver(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	task := addDeadDispatch(t, tr, false)
	tr.Recover(RecoverOptions{})

	if res, got := runPathWithSink(t, tr, ""); res.TasksFound != 0 || len(got) != 0 {
		t.Errorf("path-less run found %d task(s) and sent %+v; want none", res.TasksFound, got)
	}
	if st := getTaskIn(t, tr, task.UUID).Work.Status; st != global.ExecutionStatusWaiting {
		t.Errorf("dispatch's task is %s, want waiting", st)
	}

	res, got := runPathWithSink(t, tr, deadDispatchPath)
	if res.TasksFound != 1 {
		t.Errorf("run of the dispatch's path found %d task(s), want 1", res.TasksFound)
	}
	wantOneCallback(t, got, deadDispatchPath, callbackEventCompleted)
	wantNoRunFiles(t, tr)
}

// TestDispatch_StoppedBeforeItsTask: a dispatch that stopped before its task
// was created never started: its record and empty task set are removed and
// nobody is told.
func TestDispatch_StoppedBeforeItsTask(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	addDeadDispatch(t, tr, true)
	sink := &sinkRecorder{}
	tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(new([]RunInfo))})
	tr.Wait()
	if got := sink.got(); len(got) != 0 {
		t.Errorf("notices %+v, want none", got)
	}
	if _, err := tr.tasks.GetTaskSet(recProject, deadDispatchPath); err == nil {
		t.Error("the empty task set is still there")
	}
	wantNoRunFiles(t, tr)
}

// TestRecover_NoSinkWithOutbox: a run that owes a notice awaiting
// confirmation is not resumed without a sink; a later Recover with one hands
// the notice over, once.
func TestRecover_NoSinkWithOutbox(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	addTask(t, tr, "", false)
	runWithSink(t, tr)
	payload, _ := json.Marshal(CallbackPayload{Event: callbackEventCompleted, Project: recProject, Path: "main", RunID: "dead0302-run"})
	writeDeadRecord(t, tr, RunRecord{ID: "dead0302-run", TaskSets: []string{"main"}, ConfirmDelivery: true,
		Outbox: map[string]json.RawMessage{"main": payload}, Notified: []string{"main"}})

	tr.Recover(RecoverOptions{Resume: true, Attach: func(RunInfo) Attachment { return Attachment{} }})
	tr.Wait()

	var notices []CallbackPayload
	attach := func(RunInfo) Attachment {
		return Attachment{Notify: func(p []byte) {
			var cp CallbackPayload
			_ = json.Unmarshal(p, &cp)
			notices = append(notices, cp)
			tr.Delivered(cp.Project, cp.RunID, cp.Path)
		}}
	}
	for i := 0; i < 3; i++ {
		tr.Recover(RecoverOptions{Resume: true, Attach: attach})
		tr.Wait()
	}
	if len(notices) != 1 {
		t.Errorf("%d notice(s), want 1: %+v", len(notices), notices)
	}
	wantNoRunFiles(t, tr)
}

// TestSupersede_PartialCover: a run that takes over some of an interrupted
// run's task sets reports on them; the interrupted run reports only on the
// rest.
func TestSupersede_PartialCover(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	addTask(t, tr, "", false)
	if _, err := tr.tasks.CreateTaskSet(recProject, "other", "Other", "", nil, false, global.Limits{}, true, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.tasks.CreateTask(recProject, "other", "Task", "", &global.WorkExecution{Prompt: "Do the work."}, nil); err != nil {
		t.Fatal(err)
	}
	writeDeadRecord(t, tr, RunRecord{ID: "dead0303-run", TaskSets: []string{"main", "other"}})

	_, got := runPathWithSink(t, tr, "other")
	wantOneCallback(t, got, "other", callbackEventCompleted)
	if rec := onlyRecord(t, tr); !slices.Equal(rec.TaskSets, []string{"main"}) {
		t.Errorf("interrupted run's task sets %v, want [main]", rec.TaskSets)
	}

	sink := &sinkRecorder{}
	tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(new([]RunInfo))})
	tr.Wait()
	wantOneCallback(t, sink.got(), "main", callbackEventCompleted)
	wantNoRunFiles(t, tr)
}

// TestGiveUp_NothingLeft: a run at its resume limit whose work is all done
// (it stopped while reporting) sends its normal completion, not a give-up.
func TestGiveUp_NothingLeft(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	addTask(t, tr, "", false)
	runWithSink(t, tr)
	writeDeadRecord(t, tr, RunRecord{ID: "dead0304-run", TaskSets: []string{"main"}, Resumes: 3})

	sink := &sinkRecorder{}
	tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(new([]RunInfo))})
	tr.Wait()
	wantOneCallback(t, sink.got(), "main", callbackEventCompleted)
	wantNoRunFiles(t, tr)
}

// TestGiveUp_RunStartedDuringAttach: a run that starts while the host is
// asked about an interrupted run at its limit does its work; the interrupted
// run is not given up meanwhile, and its task set, done by that run, is not
// reported twice.
func TestGiveUp_RunStartedDuringAttach(t *testing.T) {
	dir := t.TempDir()
	blocked := newStageDispatcher(global.RunStageWorker)
	alice := newRecordRunner(t, dir, blocked, "")
	addTask(t, alice, "", false)
	writeDeadRecord(t, alice, RunRecord{ID: "dead0305-run", TaskSets: []string{"main"}, Resumes: 3})

	bob := newRecordRunner(t, dir, newStageDispatcher(""), "")
	runSink := &sinkRecorder{}
	attach := func(RunInfo) Attachment {
		if _, err := alice.Run(context.Background(), &global.RunRequest{Project: recProject}, runSink.sink); err != nil {
			t.Errorf("Run: %v", err)
		}
		waitReached(t, blocked, global.RunStageWorker)
		return Attachment{Notify: func([]byte) { t.Error("the interrupted run was given up while a run was running") }}
	}
	bob.Recover(RecoverOptions{Resume: true, Attach: attach})
	close(blocked.release)
	alice.Wait()
	wantOneCallback(t, runSink.got(), "main", callbackEventCompleted)

	bob.Recover(RecoverOptions{Resume: true, Attach: func(RunInfo) Attachment {
		return Attachment{Notify: func(p []byte) { t.Errorf("interrupted run reported after the run did its work: %s", p) }}
	}})
	bob.Wait()
	wantNoRunFiles(t, alice)
}

// TestRun_RefundsRunAwaitingDelivery: a task_run normalises an interrupted
// run that still owes a notice: the call the stop cut off is not counted.
func TestRun_RefundsRunAwaitingDelivery(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	task := addTask(t, tr, "", false)
	if _, err := tr.tasks.UpdateTask(recProject, task.UUID, map[string]interface{}{
		"work": map[string]interface{}{"status": global.ExecutionStatusWaiting, "invocations": 1},
	}); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(CallbackPayload{Event: callbackEventCompleted, Project: recProject, Path: "other", RunID: "dead0306-run"})
	writeDeadRecord(t, tr, RunRecord{ID: "dead0306-run", TaskSets: []string{"main"}, ConfirmDelivery: true,
		Outbox: map[string]json.RawMessage{"other": payload}, InFlight: map[string]string{task.UUID: global.RunStageWorker}})

	runWithSink(t, tr)
	if inv := getTaskIn(t, tr, task.UUID).Work.Invocations; inv != 1 {
		t.Errorf("work invocations %d, want 1 (the cut-off call given back)", inv)
	}
}

// TestDelivered_WhileRecoverHoldsRecord: a confirmation arriving while a
// Recover of this process holds the run's record is applied, not dropped.
func TestDelivered_WhileRecoverHoldsRecord(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	payload, _ := json.Marshal(CallbackPayload{Event: callbackEventCompleted, Project: recProject, Path: "main", RunID: "dead0307-run"})
	writeDeadRecord(t, tr, RunRecord{ID: "dead0307-run", TaskSets: []string{"main"}, ConfirmDelivery: true,
		State: global.RunStateAwaitingDelivery, Outbox: map[string]json.RawMessage{"main": payload}, Notified: []string{"main"}})
	recordPath := filepath.Join(tr.runsDir(recProject), "dead0307-run"+global.RunRecordSuffix)

	// As Delivered does when it missed the record in heldRuns just before
	// Recover claimed it.
	ar := tr.claimRecord(recordPath)
	if ar == nil {
		t.Fatal("claim failed")
	}
	tr.confirmOnDisk(recProject, recordPath, "main")
	ar.release()
	if len(ar.record().Outbox) != 0 {
		t.Errorf("confirmation dropped: outbox %v", ar.record().Outbox)
	}
}

// TestGiveUp_NothingLeftNoSink: without a sink, a run at its resume limit
// whose work is all done is kept, and a later Recover with one reports it.
func TestGiveUp_NothingLeftNoSink(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	addTask(t, tr, "", false)
	runWithSink(t, tr)
	writeDeadRecord(t, tr, RunRecord{ID: "dead0308-run", TaskSets: []string{"main"}, Resumes: 3})

	tr.Recover(RecoverOptions{Resume: true, Attach: func(RunInfo) Attachment { return Attachment{} }})
	tr.Wait()
	if rec := onlyRecord(t, tr); rec.ID != "dead0308-run" {
		t.Fatalf("record %s, want the interrupted run's", rec.ID)
	}
	sink := &sinkRecorder{}
	tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(new([]RunInfo))})
	tr.Wait()
	wantOneCallback(t, sink.got(), "main", callbackEventCompleted)
	wantNoRunFiles(t, tr)
}
