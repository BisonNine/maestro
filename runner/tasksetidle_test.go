/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package runner

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"go.bison9.com/maestro/global"
)

func addOtherSet(t *testing.T, tr *testRunner) *global.Task {
	t.Helper()
	if _, err := tr.tasks.CreateTaskSet(recProject, "other", "Other", "", nil, false, global.Limits{}, true, ""); err != nil {
		t.Fatal(err)
	}
	task, err := tr.tasks.CreateTask(recProject, "other", "Task", "", &global.WorkExecution{Prompt: "Do the work."}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// TestTaskSetIdle_LiveRun: a reset of a task set a live run or dispatch works
// on is refused; a reset of another set of the project is not.
func TestTaskSetIdle_LiveRun(t *testing.T) {
	dir := t.TempDir()
	blocked := newStageDispatcher(global.RunStageWorker)
	alice := newRecordRunner(t, dir, blocked, "")
	addTask(t, alice, "", false)
	addOtherSet(t, alice)
	if _, err := alice.Run(context.Background(), &global.RunRequest{Project: recProject, Path: "main"}, nil); err != nil {
		t.Fatal(err)
	}
	waitReached(t, blocked, global.RunStageWorker)
	defer func() { close(blocked.release); alice.Wait() }()

	bob := newRecordRunner(t, dir, newStageDispatcher(""), "")
	called := false
	err := bob.WithTaskSetIdle(recProject, "main", "reset task set", func() error { called = true; return nil })
	want := "cannot reset task set: a run or dispatch is in progress on task set: main; wait for it to finish"
	if err == nil || err.Error() != want || called {
		t.Errorf("err %v, called %t; want %q and not called", err, called, want)
	}
	called = false
	if err := bob.WithTaskSetIdle(recProject, "other", "reset task set", func() error { called = true; return nil }); err != nil || !called {
		t.Errorf("reset of another set: err %v, called %t", err, called)
	}
}

// TestTaskSetIdle_DeadRecord: a reset of a task set an interrupted run owes
// takes the set out of its record: the run neither works in it nor reports on
// it, and a record left owing nothing is removed.
func TestTaskSetIdle_DeadRecord(t *testing.T) {
	d := newStageDispatcher("")
	tr := newRecordRunner(t, t.TempDir(), d, "")
	addTask(t, tr, "", false)
	addOtherSet(t, tr)
	writeDeadRecord(t, tr, RunRecord{ID: "dead0501a-run", TaskSets: []string{"main", "other"}})
	writeDeadRecord(t, tr, RunRecord{ID: "dead0501b-run", Path: "main", TaskSets: []string{"main"}})

	if err := tr.WithTaskSetIdle(recProject, "main", "reset task set", func() error {
		_, _, err := tr.tasks.ResetTaskSet(recProject, "main", "all", true)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if rec := onlyRecord(t, tr); rec.ID != "dead0501a-run" || !slices.Equal(rec.TaskSets, []string{"other"}) {
		t.Errorf("record %s with %v, want dead0501a-run with [other]", rec.ID, rec.TaskSets)
	}

	sink := &sinkRecorder{}
	tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(new([]RunInfo))})
	tr.Wait()
	wantOneCallback(t, sink.got(), "other", callbackEventCompleted)
	if n := d.callCount(global.RunStageWorker); n != 1 {
		t.Errorf("%d worker call(s), want 1 (only the set it still owns)", n)
	}
	wantNoRunFiles(t, tr)
}

// TestTaskSetIdle_DeadRecordOutbox: a notice for the reset set already
// awaiting delivery is still handed over; the set is not worked in.
func TestTaskSetIdle_DeadRecordOutbox(t *testing.T) {
	d := newStageDispatcher("")
	tr := newRecordRunner(t, t.TempDir(), d, "")
	addTask(t, tr, "", false)
	addOtherSet(t, tr)
	payload, _ := json.Marshal(CallbackPayload{Event: callbackEventCompleted, Project: recProject, Path: "main", RunID: "dead0502-run"})
	writeDeadRecord(t, tr, RunRecord{ID: "dead0502-run", TaskSets: []string{"main", "other"}, ConfirmDelivery: true,
		Outbox: map[string]json.RawMessage{"main": payload}, Notified: []string{"main"}})

	if err := tr.WithTaskSetIdle(recProject, "main", "reset task set", func() error {
		_, _, err := tr.tasks.ResetTaskSet(recProject, "main", "all", true)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var paths []string
	attach := func(RunInfo) Attachment {
		return Attachment{Notify: func(p []byte) {
			var cp CallbackPayload
			_ = json.Unmarshal(p, &cp)
			paths = append(paths, cp.Path)
			tr.Delivered(cp.Project, cp.RunID, cp.Path)
		}}
	}
	tr.Recover(RecoverOptions{Resume: true, Attach: attach})
	tr.Wait()
	slices.Sort(paths)
	if !slices.Equal(paths, []string{"main", "other"}) {
		t.Errorf("notices for %v, want [main other]", paths)
	}
	if n := d.callCount(global.RunStageWorker); n != 1 {
		t.Errorf("%d worker call(s), want 1 (not in the reset set)", n)
	}
	wantNoRunFiles(t, tr)
}

// TestTaskIdle_LiveRun: deleting a task of a set a live run works on is
// refused, and an interrupted run keeps a set one of its tasks was deleted
// from.
func TestTaskIdle_LiveRun(t *testing.T) {
	dir := t.TempDir()
	blocked := newStageDispatcher(global.RunStageWorker)
	alice := newRecordRunner(t, dir, blocked, "")
	addTask(t, alice, "", false)
	if _, err := alice.Run(context.Background(), &global.RunRequest{Project: recProject, Path: "main"}, nil); err != nil {
		t.Fatal(err)
	}
	waitReached(t, blocked, global.RunStageWorker)
	bob := newRecordRunner(t, dir, newStageDispatcher(""), "")
	err := bob.WithTaskIdle(recProject, "main", func() error { t.Error("deleted under a live run"); return nil })
	want := "cannot delete task: a run or dispatch is in progress on task set: main; wait for it to finish"
	if err == nil || err.Error() != want {
		t.Errorf("err %v, want %q", err, want)
	}
	close(blocked.release)
	alice.Wait()

	writeDeadRecord(t, alice, RunRecord{ID: "dead0503-run", TaskSets: []string{"main"}})
	if err := bob.WithTaskIdle(recProject, "main", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if rec := onlyRecord(t, alice); !slices.Equal(rec.TaskSets, []string{"main"}) {
		t.Errorf("task sets %v, want [main]", rec.TaskSets)
	}
}
