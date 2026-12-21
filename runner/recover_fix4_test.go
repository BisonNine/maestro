/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package runner

import (
	"context"
	"testing"
	"time"

	"go.bison9.com/maestro/global"
)

// TestTakeOver_RunHeldByRecover: a run that starts while a Recover holds an
// interrupted run (the host is asked about it) does that run's work and
// reports it; the interrupted run never reports the same task set again.
func TestTakeOver_RunHeldByRecover(t *testing.T) {
	dir := t.TempDir()
	alice := newRecordRunner(t, dir, newStageDispatcher(""), "")
	addTask(t, alice, "", false)
	writeDeadRecord(t, alice, RunRecord{ID: "dead0401-run", TaskSets: []string{"main"}})

	bob := newRecordRunner(t, dir, newStageDispatcher(""), "")
	runSink := &sinkRecorder{}
	interruptedSink := &sinkRecorder{}
	attach := func(RunInfo) Attachment {
		if _, err := alice.Run(context.Background(), &global.RunRequest{Project: recProject}, runSink.sink); err != nil {
			t.Errorf("Run: %v", err)
		}
		for deadline := time.Now().Add(10 * time.Second); len(runSink.got()) == 0 && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
		return Attachment{Notify: interruptedSink.sink}
	}
	bob.Recover(RecoverOptions{Resume: true, Attach: attach})
	alice.Wait()
	bob.Recover(RecoverOptions{Resume: true, Attach: func(RunInfo) Attachment { return Attachment{Notify: interruptedSink.sink} }})
	bob.Wait()

	wantOneCallback(t, runSink.got(), "main", callbackEventCompleted)
	if got := interruptedSink.got(); len(got) != 0 {
		t.Errorf("interrupted run reported %+v, want nothing", got)
	}
	wantNoRunFiles(t, alice)
}

// TestDispatch_ReasonNamesPath: stand-alone, an interrupted dispatch says
// which path to give task_run.
func TestDispatch_ReasonNamesPath(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	addDeadDispatch(t, tr, false)
	tr.Recover(RecoverOptions{})
	want := `automatic resume is off; call task_run with path "` + deadDispatchPath + `" to continue`
	if rec := onlyRecord(t, tr); rec.Reason != want {
		t.Errorf("reason %q, want %q", rec.Reason, want)
	}
}

// TestDispatch_ResumedWhileRunRuns: an interrupted dispatch is resumed, and
// tells its caller, while an unrelated run of its project is running.
func TestDispatch_ResumedWhileRunRuns(t *testing.T) {
	dir := t.TempDir()
	blocked := newStageDispatcher(global.RunStageWorker)
	alice := newRecordRunner(t, dir, blocked, "")
	addTask(t, alice, "", false)
	if _, err := alice.Run(context.Background(), &global.RunRequest{Project: recProject, Path: "main"}, nil); err != nil {
		t.Fatal(err)
	}
	waitReached(t, blocked, global.RunStageWorker)

	bob := newRecordRunner(t, dir, newStageDispatcher(""), "")
	addDeadDispatch(t, bob, false)
	sink := &sinkRecorder{}
	bob.Recover(RecoverOptions{Resume: true, Attach: sink.attach(new([]RunInfo))})
	bob.Wait()
	wantOneCallback(t, sink.got(), deadDispatchPath, callbackEventCompleted)

	close(blocked.release)
	alice.Wait()
	wantNoRunFiles(t, alice)
}

// TestDispatch_StoppedBeforeCreatingItsSet: a dispatch that stopped before it
// created its task set is removed, and a task set already at its path (not
// its own) is left alone.
func TestDispatch_StoppedBeforeCreatingItsSet(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	if _, err := tr.tasks.CreateTaskSet(recProject, "mine", "Mine", "", nil, false, global.Limits{}, true, ""); err != nil {
		t.Fatal(err)
	}
	writeDeadRecord(t, tr, RunRecord{ID: "dead0403-dispatch", Kind: global.RunKindDispatch, Path: "mine", TaskSets: []string{"mine"}})
	sink := &sinkRecorder{}
	tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(new([]RunInfo))})
	tr.Wait()
	if _, err := tr.tasks.GetTaskSet(recProject, "mine"); err != nil {
		t.Errorf("the task set at the dispatch's path was removed: %v", err)
	}
	if got := sink.got(); len(got) != 0 {
		t.Errorf("notices %+v, want none", got)
	}
	wantNoRunFiles(t, tr)
}

// TestGiveUp_NothingLeftSettlesSupersedes: a run at its resume limit with
// nothing left, which had taken over another interrupted run, settles that
// run as it ends: only one completion is sent.
func TestGiveUp_NothingLeftSettlesSupersedes(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	addTask(t, tr, "", false)
	runWithSink(t, tr)
	writeDeadRecord(t, tr, RunRecord{ID: "dead0404a-run", TaskSets: []string{"main"}, Resumes: 3, Supersedes: []string{"dead0404z-run"}})
	writeDeadRecord(t, tr, RunRecord{ID: "dead0404z-run", TaskSets: []string{"main"}})

	sink := &sinkRecorder{}
	tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(new([]RunInfo))})
	tr.Wait()
	wantOneCallback(t, sink.got(), "main", callbackEventCompleted)
	wantNoRunFiles(t, tr)
}
