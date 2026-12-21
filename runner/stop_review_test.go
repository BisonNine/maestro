/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gofrs/flock"

	"go.bison9.com/maestro/global"
)

// TestStop_DeathWhileEnding: a run that saw task_stop is stopped, never
// resumed, wherever in its ending its process dies: after endWork (or while
// reporting: the record is the same), during giveBackAborted before or after
// it saved the record, and during delivery. Its caller is told once for each
// task set it still owes, and no call is given back twice.
func TestStop_DeathWhileEnding(t *testing.T) {
	tests := []struct {
		name       string
		inFlight   bool     // the aborted worker call is still in flight in the record
		counted    int      // the task's work invocations on disk
		notified   []string // task sets already reported on
		outbox     bool     // main's notification awaits the host's confirmation
		wantCount  int      // work invocations after Recover
		wantEvents []string // notifications handed over, in order
	}{
		{name: "after endWork or while reporting", wantEvents: []string{"stopped", "stopped"}},
		{name: "in giveBackAborted before its write", inFlight: true, counted: 1, wantCount: 0, wantEvents: []string{"stopped", "stopped"}},
		{name: "in giveBackAborted after its write", counted: 1, wantCount: 1, wantEvents: []string{"stopped", "stopped"}},
		{name: "during delivery", notified: []string{"main"}, wantEvents: []string{"stopped"}},
		{name: "during delivery awaiting confirmation", notified: []string{"main"}, outbox: true, wantEvents: []string{"resent", "stopped"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newStageDispatcher("")
			tr := newRecordRunner(t, t.TempDir(), d, "")
			if _, err := tr.tasks.CreateTaskSet(recProject, "second", "Second", "", nil, false, global.Limits{}, true, ""); err != nil {
				t.Fatal(err)
			}
			task := addTask(t, tr, "", false)
			if _, err := tr.tasks.CreateTask(recProject, "second", "Task", "", &global.WorkExecution{Prompt: "Do it."}, nil); err != nil {
				t.Fatal(err)
			}
			if tt.counted > 0 {
				if _, err := tr.tasks.UpdateTask(recProject, task.UUID, map[string]interface{}{
					"work": map[string]interface{}{"invocations": tt.counted},
				}); err != nil {
					t.Fatal(err)
				}
			}
			rec := RunRecord{ID: "dying-run", TaskSets: []string{"main", "second"}, Stopping: true, WorkOver: true, Notified: tt.notified}
			if tt.inFlight {
				rec.InFlight = map[string]string{task.UUID: global.RunStageWorker}
			}
			if tt.outbox {
				rec.ConfirmDelivery = true
				rec.Outbox = map[string]json.RawMessage{"main": json.RawMessage(`{"event":"resent","path":"main"}`)}
			}
			writeDeadRecord(t, tr, rec)

			var events []string
			notify := func(payload []byte) {
				var cp CallbackPayload
				_ = json.Unmarshal(payload, &cp)
				events = append(events, cp.Event)
			}
			tr.Recover(RecoverOptions{Resume: true, Attach: func(RunInfo) Attachment { return Attachment{Notify: notify} }})
			tr.Recover(RecoverOptions{Resume: true, Attach: func(RunInfo) Attachment { return Attachment{Notify: notify} }})
			waitDone(t, tr)

			if n := d.callCount(global.RunStageWorker); n != 0 {
				t.Errorf("the stopped run was resumed: %d worker call(s)", n)
			}
			if strings.Join(events, ",") != strings.Join(tt.wantEvents, ",") {
				t.Errorf("notifications = %v, want %v", events, tt.wantEvents)
			}
			if got := getTaskIn(t, tr, task.UUID); got.Work.Invocations != tt.wantCount || got.Work.Status != global.ExecutionStatusWaiting {
				t.Errorf("task: %s/%d, want waiting/%d", got.Work.Status, got.Work.Invocations, tt.wantCount)
			}
		})
	}
}

// TestStop_AbortGuardSavedFirst: a forced stop takes the aborted calls out of
// the record before giving them back, so a crash in between can lose a
// refund but never give one twice.
func TestStop_AbortGuardSavedFirst(t *testing.T) {
	d := newStageDispatcher(global.RunStageWorker)
	tr := newRecordRunner(t, t.TempDir(), d, "")
	task := addTask(t, tr, "", false)
	checked := false
	testHookAbortGuarded = func() {
		checked = true
		rec := onlyRecord(t, tr)
		if len(rec.InFlight) != 0 {
			t.Errorf("record still lists %v in flight while the refund is being given", rec.InFlight)
		}
		if got := getTaskIn(t, tr, task.UUID); got.Work.Invocations != 1 {
			t.Errorf("invocations = %d before the refund, want 1", got.Work.Invocations)
		}
	}
	t.Cleanup(func() { testHookAbortGuarded = nil })

	sink := &sinkRecorder{}
	if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, sink.sink); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitReached(t, d, global.RunStageWorker)
	stopRun(t, tr, "", true)
	waitDone(t, tr)
	wantStopped(t, sink)
	if !checked {
		t.Fatal("giveBackAborted did not reach its guard")
	}
	if got := getTaskIn(t, tr, task.UUID); got.Work.Invocations != 0 {
		t.Errorf("invocations = %d after the refund, want 0", got.Work.Invocations)
	}
	close(d.release)
}

// TestStop_OtherProcessResult: for a run in another process, task_stop says
// finishing when its record shows its work is over (and asks nothing), and
// otherwise says stopping without promising event stopped.
func TestStop_OtherProcessResult(t *testing.T) {
	for _, workOver := range []bool{true, false} {
		tr := newRecordRunner(t, t.TempDir(), &stageDispatcher{}, "")
		rec := RunRecord{ID: "other-run", TaskSets: []string{"main"}, WorkOver: workOver}
		writeDeadRecord(t, tr, rec)
		holder := flock.New(filepath.Join(tr.runsDir(recProject), rec.ID+global.RunLockSuffix))
		if ok, err := holder.TryLock(); !ok || err != nil {
			t.Fatalf("hold lock: %v %v", ok, err)
		}
		res := stopRun(t, tr, "", false)
		_ = holder.Unlock()
		if len(res.Runs) != 1 {
			t.Fatalf("Stop = %+v", res)
		}
		info := res.Runs[0]
		_, markerErr := os.Stat(filepath.Join(tr.runsDir(recProject), rec.ID+global.RunStopSuffix))
		if workOver {
			if info.State != global.StopStateFinishing || !os.IsNotExist(markerErr) {
				t.Errorf("work over: state %q, marker %v; want finishing and no marker", info.State, markerErr)
			}
			continue
		}
		if info.State != global.StopStateStopping || markerErr != nil {
			t.Errorf("running: state %q, marker %v; want stopping and a marker", info.State, markerErr)
		}
		if !strings.Contains(info.Note, "or its normal completion if its work finished before it saw the request") {
			t.Errorf("note promises what may not come: %q", info.Note)
		}
	}
}

// TestStop_WatchEndsOnDispatchLoadFailure: a dispatch whose task cannot be
// loaded ends its stop watch, also while its notification awaits the host's
// confirmation (its record stays).
func TestStop_WatchEndsOnDispatchLoadFailure(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), &stageDispatcher{}, "")
	task := addTask(t, tr, "", false)
	ar, _, err := tr.startRun(RunRecord{Kind: global.RunKindDispatch, Project: recProject, Path: "main",
		TaskSets: []string{"main"}, ConfirmDelivery: true, CreatedTaskSet: true})
	if err != nil {
		t.Fatal(err)
	}
	failing := func(_, _ string) (*global.Task, string, error) { return nil, "", errors.New("simulated load failure") }
	sink := &sinkRecorder{}
	tr.activeRuns.Add(1)
	tr.runDispatchExecution(withActiveRun(context.Background(), ar), &DispatchRequest{Project: recProject, Path: "main"}, task, "main", failing, sink.sink)

	if rec := onlyRecord(t, tr); rec.State != global.RunStateAwaitingDelivery {
		t.Fatalf("record state %q, want awaiting_delivery", rec.State)
	}
	ar.mu.Lock()
	done := ar.watchDone
	ar.mu.Unlock()
	select {
	case <-done:
	default:
		t.Error("the stop watch is still polling")
	}
	tr.Delivered(recProject, ar.record().ID, "main")
	wantNoRunFiles(t, tr)
}
