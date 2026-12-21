/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.bison9.com/maestro/global"
)

// TestSupersede_AlreadyReported: a task_run covering an interrupted run does
// not report again on a task set that run had already reported on, unless
// it does work in it.
func TestSupersede_AlreadyReported(t *testing.T) {
	t.Run("no work in it", func(t *testing.T) {
		tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
		addTask(t, tr, "", false)
		runWithSink(t, tr)
		writeDeadRecord(t, tr, RunRecord{ID: "dead0201-run", TaskSets: []string{"main"}, Notified: []string{"main"}})

		res, got := runWithSink(t, tr)
		if res.TasksFound != 0 || res.Message != "no eligible tasks found" || len(got) != 0 {
			t.Errorf("found %d, message %q, callbacks %+v; want 0, no eligible tasks found, none", res.TasksFound, res.Message, got)
		}
		wantNoRunFiles(t, tr)
	})
	t.Run("work in it", func(t *testing.T) {
		tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
		addTask(t, tr, "", false)
		runWithSink(t, tr)
		writeDeadRecord(t, tr, RunRecord{ID: "dead0202-run", TaskSets: []string{"main"}, Notified: []string{"main"}})
		addTask(t, tr, "", false)

		res, got := runWithSink(t, tr)
		if res.TasksFound != 1 {
			t.Errorf("found %d task(s), want 1", res.TasksFound)
		}
		wantOneCallback(t, got, "main", callbackEventCompleted)
		wantNoRunFiles(t, tr)
	})
}

// TestRevisionSaved_QAVerdictNotInFile: a QA verdict "fail" saved on the task
// but not yet in the result file (the process stopped in between) still gets
// its revision: the earlier revision in the file is not mistaken for it.
func TestRevisionSaved_QAVerdictNotInFile(t *testing.T) {
	d := newStageDispatcher("")
	tr := newRecordRunner(t, t.TempDir(), d, "")
	if _, err := tr.tasks.CreateTaskSet(recProject, "three", "Three", "", nil, false, global.Limits{MaxWorker: 3, MaxQA: 3}, true, ""); err != nil {
		t.Fatal(err)
	}
	task, err := tr.tasks.CreateTask(recProject, "three", "Task", "", &global.WorkExecution{Prompt: "Do the work."},
		&global.QAExecution{Enabled: true, Prompt: "Review the work."})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.tasks.UpdateTask(recProject, task.UUID, map[string]interface{}{
		"work": map[string]interface{}{"status": global.ExecutionStatusWaiting, "invocations": 2, "result": "revised"},
		"qa":   map[string]interface{}{"status": global.ExecutionStatusDone, "verdict": global.QAVerdictFail, "invocations": 2},
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	writeResultFile(t, tr, global.TaskResult{
		TaskID: task.ID, TaskUUID: task.UUID, TaskTitle: task.Title, CreatedAt: task.CreatedAt, CompletedAt: now,
		Worker: global.WorkerResult{Response: "revised", Invocations: 2, Status: global.ExecutionStatusDone},
		History: []global.Message{
			{Timestamp: now, Role: "worker", Type: "response", Invocation: 1},
			{Timestamp: now, Role: "qa", Type: "response", Invocation: 1},
			{Timestamp: now, Role: "worker", Type: "response", Invocation: 2},
		},
	})

	runWithSink(t, tr)
	if d.callCount(global.RunStageRevision) != 1 || d.callCount(global.RunStageQA) != 1 || d.callCount(global.RunStageWorker) != 0 {
		t.Errorf("calls: revision %d, qa %d, worker %d; want 1, 1, 0",
			d.callCount(global.RunStageRevision), d.callCount(global.RunStageQA), d.callCount(global.RunStageWorker))
	}
	final := getTaskIn(t, tr, task.UUID)
	if final.Work.Invocations != 3 || final.QA.Invocations != 3 || final.QA.Verdict != global.QAVerdictPass {
		t.Errorf("task: work %d, qa %d %q; want 3, 3 pass", final.Work.Invocations, final.QA.Invocations, final.QA.Verdict)
	}
}

func writeResultFile(t *testing.T, tr *testRunner, result global.TaskResult) {
	t.Helper()
	data, _ := json.Marshal(result)
	dir := tr.tasks.GetResultsDir(recProject)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, result.TaskUUID+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestGiveUp_ConfirmDeliveryOnce: a given-up run whose notice awaited
// confirmation when the process stopped hands it over once more, and never
// builds a second one, however often Recover runs.
func TestGiveUp_ConfirmDeliveryOnce(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	addTask(t, tr, "", false)
	payload, _ := json.Marshal(CallbackPayload{Event: callbackEventInterrupted, Project: recProject, Path: "main", RunID: "dead0203-run"})
	writeDeadRecord(t, tr, RunRecord{ID: "dead0203-run", TaskSets: []string{"main"}, Resumes: 3, MaxResumes: 3,
		State: global.RunStateGivenUp, Reason: "gave up after 3 interrupted resumes", ConfirmDelivery: true,
		Outbox: map[string]json.RawMessage{"main": payload}})

	var mu sync.Mutex
	var notices []CallbackPayload
	attach := func(RunInfo) Attachment {
		return Attachment{Notify: func(p []byte) {
			var cp CallbackPayload
			_ = json.Unmarshal(p, &cp)
			mu.Lock()
			notices = append(notices, cp)
			mu.Unlock()
			tr.Delivered(cp.Project, cp.RunID, cp.Path)
		}}
	}
	for i := 0; i < 3; i++ {
		tr.Recover(RecoverOptions{Resume: true, Attach: attach})
	}
	if len(notices) != 1 {
		t.Errorf("%d notice(s), want 1: %+v", len(notices), notices)
	}
}

// TestGiveUp_NotWhileRunning: a given-up run whose notice is still owed is not
// told while another run of its project is running (it may be the run that
// takes it over).
func TestGiveUp_NotWhileRunning(t *testing.T) {
	dir := t.TempDir()
	blocked := newStageDispatcher(global.RunStageWorker)
	alice := newRecordRunner(t, dir, blocked, "")
	addTask(t, alice, "", false)
	if _, err := alice.Run(context.Background(), &global.RunRequest{Project: recProject}, nil); err != nil {
		t.Fatal(err)
	}
	waitReached(t, blocked, global.RunStageWorker)
	writeDeadRecord(t, alice, RunRecord{ID: "dead0204-run", TaskSets: []string{"main"}, Resumes: 3, MaxResumes: 3,
		State: global.RunStateGivenUp, Reason: "gave up after 3 interrupted resumes"})

	bob := newRecordRunner(t, dir, newStageDispatcher(""), "")
	sink := &sinkRecorder{}
	var asked []RunInfo
	bob.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
	if len(sink.got()) != 0 || len(asked) != 0 {
		t.Errorf("given-up run handled while a run was running: asked %+v, notices %+v", asked, sink.got())
	}
	close(blocked.release)
	alice.Wait()
}

// TestSupersede_LeftRecordRemovedAtEnd: a record the covering run could not
// remove when it started is removed when that run ends, so it is never
// resumed later and reported to its old caller.
func TestSupersede_LeftRecordRemovedAtEnd(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	addTask(t, tr, "", false)
	writeDeadRecord(t, tr, RunRecord{ID: "dead0205-run", TaskSets: []string{"main"}})
	ar, start, err := tr.startRun(RunRecord{Kind: global.RunKindRun, Project: recProject})
	if err != nil {
		t.Fatal(err)
	}
	if err := ar.commitTaskSets([]string{"main"}, []string{start.covered[0].ID}); err != nil {
		t.Fatal(err)
	}
	// supersede could not take the old record's lock; the run ends.
	tr.takeOverAtEnd(ar)
	ar.end()
	wantNoRunFiles(t, tr)
}

// TestRecover_QAResultSavedStatusNot: a QA call whose result reached the
// result file before the process stopped, but whose status did not, counts:
// its verdict stands and the revision it asked for is made with its feedback.
func TestRecover_QAResultSavedStatusNot(t *testing.T) {
	d := newStageDispatcher("")
	tr := newRecordRunner(t, t.TempDir(), d, "")
	if _, err := tr.tasks.CreateTaskSet(recProject, "three", "Three", "", nil, false, global.Limits{MaxWorker: 3, MaxQA: 3}, true, ""); err != nil {
		t.Fatal(err)
	}
	task, err := tr.tasks.CreateTask(recProject, "three", "Task", "", &global.WorkExecution{Prompt: "Do the work."},
		&global.QAExecution{Enabled: true, Prompt: "Review the work."})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.tasks.UpdateTask(recProject, task.UUID, map[string]interface{}{
		"work": map[string]interface{}{"status": global.ExecutionStatusDone, "invocations": 2, "result": "revised"},
		"qa":   map[string]interface{}{"status": global.ExecutionStatusProcessing, "verdict": global.QAVerdictFail, "invocations": 2},
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	writeResultFile(t, tr, global.TaskResult{
		TaskID: task.ID, TaskUUID: task.UUID, TaskTitle: task.Title, CreatedAt: task.CreatedAt, CompletedAt: now,
		Worker: global.WorkerResult{Response: "revised", Invocations: 2, Status: global.ExecutionStatusDone},
		QA:     &global.QAResult{Response: `{"verdict":"fail","note":"second"}`, Verdict: global.QAVerdictFail, Invocations: 2, Status: global.ExecutionStatusDone},
		History: []global.Message{
			{Timestamp: now, Role: "worker", Type: "response", Invocation: 1},
			{Timestamp: now, Role: "qa", Type: "response", Invocation: 1},
			{Timestamp: now, Role: "worker", Type: "response", Invocation: 2},
			{Timestamp: now, Role: "qa", Type: "response", Invocation: 2},
		},
	})
	writeDeadRecord(t, tr, RunRecord{ID: "dead0206-run", Path: "three", TaskSets: []string{"three"},
		InFlight: map[string]string{task.UUID: global.RunStageQA}})
	var revisionPrompt string
	d.onCall = func(stage, prompt string) {
		if stage == global.RunStageRevision {
			revisionPrompt = prompt
		}
	}
	sink := &sinkRecorder{}
	var asked []RunInfo
	tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
	tr.Wait()

	if d.callCount(global.RunStageRevision) != 1 || d.callCount(global.RunStageQA) != 1 {
		t.Errorf("calls: revision %d, qa %d; want 1, 1", d.callCount(global.RunStageRevision), d.callCount(global.RunStageQA))
	}
	if !strings.Contains(revisionPrompt, `"note":"second"`) {
		t.Error("the revision did not get the saved QA call's feedback")
	}
	final := getTaskIn(t, tr, task.UUID)
	if final.Work.Invocations != 3 || final.QA.Invocations != 3 || final.QA.Verdict != global.QAVerdictPass {
		t.Errorf("task: work %d, qa %d %q; want 3, 3 pass", final.Work.Invocations, final.QA.Invocations, final.QA.Verdict)
	}
}
