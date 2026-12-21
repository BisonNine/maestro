/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.bison9.com/maestro/global"
)

// runWithSink starts a task_run of the whole project with a fresh sink, waits
// for it, and returns what it found and the callbacks it sent.
func runWithSink(t *testing.T, tr *testRunner) (*global.RunResult, []CallbackPayload) {
	t.Helper()
	sink := &sinkRecorder{}
	res, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, sink.sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	tr.Wait()
	return res, sink.got()
}

func wantOneCallback(t *testing.T, got []CallbackPayload, path, event string) {
	t.Helper()
	if len(got) != 1 || got[0].Path != path || got[0].Event != event {
		t.Errorf("callbacks = %+v, want one %s for %s", got, event, path)
	}
}

// TestCallback_EveryRunReports: every run that does work ends with one
// message to whoever started it, whatever earlier runs of the same task sets
// sent.
func TestCallback_EveryRunReports(t *testing.T) {
	t.Run("task_run after a give-up", func(t *testing.T) {
		tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
		addTask(t, tr, "", false)
		writeDeadRecord(t, tr, RunRecord{ID: "dead0101-run", TaskSets: []string{"main"}, Resumes: 3})
		sink := &sinkRecorder{}
		var asked []RunInfo
		tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
		wantOneCallback(t, sink.got(), "main", callbackEventInterrupted)

		res, got := runWithSink(t, tr)
		if res.TasksFound != 1 {
			t.Fatalf("task_run found %d task(s), want 1", res.TasksFound)
		}
		wantOneCallback(t, got, "main", callbackEventCompleted)
	})

	t.Run("task_run after a pre-flight failure", func(t *testing.T) {
		d := newStageDispatcher("")
		d.unavailable = true
		tr := newRecordRunner(t, t.TempDir(), d, "")
		addTask(t, tr, "", false)
		_, got := runWithSink(t, tr)
		wantOneCallback(t, got, "main", callbackEventFailed)

		d.unavailable = false
		res, got := runWithSink(t, tr)
		if res.TasksFound != 1 {
			t.Fatalf("re-run found %d task(s), want 1", res.TasksFound)
		}
		wantOneCallback(t, got, "main", callbackEventCompleted)
	})

	t.Run("task_run after a resumed run failed its pre-flight check", func(t *testing.T) {
		d := newStageDispatcher("")
		d.unavailable = true
		tr := newRecordRunner(t, t.TempDir(), d, "")
		addTask(t, tr, "", false)
		writeDeadRecord(t, tr, RunRecord{ID: "dead0102-run", TaskSets: []string{"main"}})
		sink := &sinkRecorder{}
		var asked []RunInfo
		tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
		tr.Wait()
		wantOneCallback(t, sink.got(), "main", callbackEventFailed)

		d.unavailable = false
		_, got := runWithSink(t, tr)
		wantOneCallback(t, got, "main", callbackEventCompleted)
	})

	t.Run("task_run after new tasks were added to a finished set", func(t *testing.T) {
		tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
		addTask(t, tr, "", false)
		_, got := runWithSink(t, tr)
		wantOneCallback(t, got, "main", callbackEventCompleted)

		addTask(t, tr, "", false)
		_, got = runWithSink(t, tr)
		wantOneCallback(t, got, "main", callbackEventCompleted)
		if len(got) == 1 && len(got[0].Tasks) != 2 {
			t.Errorf("callback lists %d task(s), want 2", len(got[0].Tasks))
		}
	})
}

// TestCallback_OncePerRunSet: a resumed run does not tell its caller again
// about a task set it already reported on before the process stopped.
func TestCallback_OncePerRunSet(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	addTask(t, tr, "", false)
	if _, err := tr.tasks.CreateTaskSet(recProject, "second", "Second", "", nil, false, global.Limits{}, true, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.tasks.CreateTask(recProject, "second", "Task", "", &global.WorkExecution{Prompt: "Do the work."}, nil); err != nil {
		t.Fatal(err)
	}
	if _, got := runWithSink(t, tr); len(got) != 2 {
		t.Fatalf("first run sent %d callback(s), want 2", len(got))
	}
	// The process stopped after reporting on main, before second.
	writeDeadRecord(t, tr, RunRecord{ID: "dead0103-run", TaskSets: []string{"main", "second"}, Notified: []string{"main"}})
	sink := &sinkRecorder{}
	var asked []RunInfo
	tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
	tr.Wait()
	wantOneCallback(t, sink.got(), "second", callbackEventCompleted)
	wantNoRunFiles(t, tr)
}

// TestCallback_GiveUpNotSentBeforeStop: a run whose give-up notice was not
// handed over before the process stopped hands it over at the next Recover,
// once.
func TestCallback_GiveUpNotSentBeforeStop(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	addTask(t, tr, "", false)
	writeDeadRecord(t, tr, RunRecord{ID: "dead0104-run", TaskSets: []string{"main"}, Resumes: 3,
		State: global.RunStateGivenUp, Reason: "gave up after 3 interrupted resumes", MaxResumes: 3})
	sink := &sinkRecorder{}
	var asked []RunInfo
	for i := 0; i < 2; i++ {
		tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
	}
	wantOneCallback(t, sink.got(), "main", callbackEventInterrupted)
}

// TestSupersede_NoEligibleTasks: a task_run covering a run that stopped after
// its last task, before telling its caller, finds nothing to do but still
// reports on the task sets that run owed.
func TestSupersede_NoEligibleTasks(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	addTask(t, tr, "", false)
	if _, got := runWithSink(t, tr); len(got) != 1 {
		t.Fatalf("first run sent %d callback(s)", len(got))
	}
	writeDeadRecord(t, tr, RunRecord{ID: "dead0105-run", TaskSets: []string{"main"}})

	res, got := runWithSink(t, tr)
	if res.TasksFound != 0 || res.Message != "no eligible tasks found; reporting on the interrupted run it replaces" {
		t.Errorf("result: found %d, message %q", res.TasksFound, res.Message)
	}
	wantOneCallback(t, got, "main", callbackEventCompleted)
	wantNoRunFiles(t, tr)
	wantLogLines(t, tr, "Interrupted run dead0105 superseded by a new run")
}

// TestSupersede_RefusedRunKeepsRecord: a task_run refused by template
// validation leaves the interrupted run it would have replaced as it was, to
// be resumed (and report) later.
func TestSupersede_RefusedRunKeepsRecord(t *testing.T) {
	d := newStageDispatcher("")
	tr := newRecordRunner(t, t.TempDir(), d, "")
	addTask(t, tr, "", false)
	missing := &global.DefaultTemplates{WorkerResponseTemplate: "nope/response.json", WorkerReportTemplate: "nope/report.md"}
	if _, err := tr.tasks.CreateTaskSet(recProject, "strict", "Strict", "", missing, false, global.Limits{}, false, ""); err != nil {
		t.Fatal(err)
	}
	writeDeadRecord(t, tr, RunRecord{ID: "dead0106-run", TaskSets: []string{"main"}})

	if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, nil); err == nil {
		t.Fatal("Run with a missing template was not refused")
	}
	rec := onlyRecord(t, tr)
	if rec.ID != "dead0106-run" || !slicesEqual(rec.TaskSets, []string{"main"}) {
		t.Fatalf("record after the refused run: %+v", rec)
	}

	sink := &sinkRecorder{}
	var asked []RunInfo
	tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
	tr.Wait()
	wantOneCallback(t, sink.got(), "main", callbackEventCompleted)
	wantNoRunFiles(t, tr)
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestSupersede_CrashWhileStarting: a task_run that stops while starting
// loses nothing the run it was replacing owed: before it has recorded its
// task sets the old run is resumed as it was; after, the new run takes over
// and the old record goes.
func TestSupersede_CrashWhileStarting(t *testing.T) {
	for _, committed := range []bool{false, true} {
		name := "before recording its task sets"
		if committed {
			name = "after recording its task sets"
		}
		t.Run(name, func(t *testing.T) {
			tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
			addTask(t, tr, "", false)
			writeDeadRecord(t, tr, RunRecord{ID: "dead0107-run", TaskSets: []string{"main"}, Target: json.RawMessage(`{"chat":"alice"}`)})

			ar, start, err := tr.startRun(RunRecord{Kind: global.RunKindRun, Project: recProject, Target: json.RawMessage(`{"chat":"bob"}`)})
			if err != nil {
				t.Fatalf("startRun: %v", err)
			}
			if len(start.covered) != 1 || start.covered[0].ID != "dead0107-run" {
				t.Fatalf("covered = %+v", start.covered)
			}
			if committed {
				if err := ar.commitTaskSets([]string{"main"}, []string{"dead0107-run"}); err != nil {
					t.Fatalf("commitTaskSets: %v", err)
				}
			}
			ar.release() // the process stops here

			sink := &sinkRecorder{}
			var asked []RunInfo
			for i := 0; i < 2; i++ {
				tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
				tr.Wait()
			}
			wantOneCallback(t, sink.got(), "main", callbackEventCompleted)
			wantTarget := `{"chat":"alice"}`
			if committed {
				wantTarget = `{"chat":"bob"}`
			}
			if len(asked) != 1 || compactJSON(asked[0].Target) != wantTarget {
				t.Errorf("Attach asked about %+v, want the run with target %s", asked, wantTarget)
			}
			wantNoRunFiles(t, tr)
		})
	}
}

// TestRevisionSavedStatusNot: a revision whose result was saved but whose
// task status was not (the process stopped in between) is not revised again:
// QA reviews the saved revision.
func TestRevisionSavedStatusNot(t *testing.T) {
	d := newStageDispatcher("")
	tr := newRecordRunner(t, t.TempDir(), d, "")
	task := addTask(t, tr, "", true)
	if _, err := tr.tasks.UpdateTask(recProject, task.UUID, map[string]interface{}{
		"work": map[string]interface{}{"status": global.ExecutionStatusWaiting, "invocations": 2, "result": "revised"},
		"qa":   map[string]interface{}{"status": global.ExecutionStatusDone, "verdict": global.QAVerdictFail, "invocations": 1},
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	result := global.TaskResult{
		TaskID: task.ID, TaskUUID: task.UUID, TaskTitle: task.Title, CreatedAt: task.CreatedAt, CompletedAt: now,
		Worker: global.WorkerResult{Response: "revised", Invocations: 2, Status: global.ExecutionStatusDone},
		History: []global.Message{
			{Timestamp: now, Role: "worker", Type: "prompt", Invocation: 1},
			{Timestamp: now, Role: "worker", Type: "response", Invocation: 1},
			{Timestamp: now, Role: "qa", Type: "prompt", Invocation: 1},
			{Timestamp: now, Role: "qa", Type: "response", Invocation: 1},
			{Timestamp: now, Role: "worker", Type: "prompt", Invocation: 2},
			{Timestamp: now, Role: "worker", Type: "response", Invocation: 2},
		},
	}
	data, _ := json.Marshal(result)
	resultsDir := tr.tasks.GetResultsDir(recProject)
	if err := os.MkdirAll(resultsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(resultsDir, task.UUID+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}

	runWithSink(t, tr)
	final := getTaskIn(t, tr, task.UUID)
	if d.callCount(global.RunStageRevision) != 0 || d.callCount(global.RunStageWorker) != 0 || d.callCount(global.RunStageQA) != 1 {
		t.Errorf("calls: revision %d, worker %d, qa %d; want 0, 0, 1",
			d.callCount(global.RunStageRevision), d.callCount(global.RunStageWorker), d.callCount(global.RunStageQA))
	}
	if final.Work.Status != global.ExecutionStatusDone || final.Work.Invocations != 2 || final.QA.Verdict != global.QAVerdictPass || final.QA.Invocations != 2 {
		t.Errorf("task: work %s/%d, qa %s/%d; want done/2, pass/2", final.Work.Status, final.Work.Invocations, final.QA.Verdict, final.QA.Invocations)
	}
}

// TestRun_LeavesLiveDispatchAlone: a task_run whose path covers a dispatch
// that is in progress does not run the dispatch's task too.
func TestRun_LeavesLiveDispatchAlone(t *testing.T) {
	d := newStageDispatcher(global.RunStageWorker)
	tr := newRecordRunner(t, t.TempDir(), d, "")
	disp, err := tr.RunDispatch(context.Background(), &DispatchRequest{Project: recProject, Prompt: "Do the work."}, nil)
	if err != nil {
		t.Fatalf("RunDispatch: %v", err)
	}
	waitReached(t, d, global.RunStageWorker)

	res, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.TasksFound != 0 {
		t.Errorf("task_run found %d task(s) while the dispatch ran, want 0", res.TasksFound)
	}
	close(d.release)
	tr.Wait()
	if n := d.callCount(global.RunStageWorker); n != 1 {
		t.Errorf("%d worker call(s) for the dispatched task, want 1", n)
	}
	if got := getTaskIn(t, tr, disp.UUID); got.Work.Invocations != 1 {
		t.Errorf("dispatched task has %d invocation(s), want 1", got.Work.Invocations)
	}
}

// TestResultFile_ReplacedAtomically: a result file is replaced by a new file
// (written beside it and renamed), never rewritten in place, so a stop in the
// middle of a write cannot leave it truncated.
func TestResultFile_ReplacedAtomically(t *testing.T) {
	d := newStageDispatcher("")
	tr := newRecordRunner(t, t.TempDir(), d, "")
	task := addTask(t, tr, "", true)
	resultPath := filepath.Join(tr.tasks.GetResultsDir(recProject), task.UUID+".json")
	var inodeAtQA uint64
	d.onCall = func(stage, _ string) {
		if stage == global.RunStageQA {
			inodeAtQA = inodeOf(t, resultPath)
		}
	}
	runWithSink(t, tr)
	if inodeAtQA == 0 {
		t.Fatal("no result file when QA started")
	}
	if inodeOf(t, resultPath) == inodeAtQA {
		t.Error("QA rewrote the result file in place")
	}
	if _, err := os.Stat(resultPath + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("temporary file left behind: %v", err)
	}
}

func inodeOf(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Skip("no inode on this platform")
	}
	return st.Ino
}

// TestRecover_ResumeNotRecorded: a run whose resume cannot be recorded is not
// resumed (it could otherwise be resumed for ever); it stays for the next
// Recover.
func TestRecover_ResumeNotRecorded(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	d := newStageDispatcher("")
	tr := newRecordRunner(t, t.TempDir(), d, "")
	addTask(t, tr, "", false)
	writeDeadRecord(t, tr, RunRecord{ID: "dead0108-run", TaskSets: []string{"main"}})
	runsDir := tr.runsDir(recProject)
	if err := os.WriteFile(filepath.Join(runsDir, global.RunStartLockName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// First Recover marks it interrupted; then the record cannot be written.
	tr.Recover(RecoverOptions{Resume: false})
	if err := os.Chmod(runsDir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(runsDir, 0o755) }()

	sink := &sinkRecorder{}
	var asked []RunInfo
	tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
	tr.Wait()
	if n := d.callCount(global.RunStageWorker); n != 0 || len(sink.got()) != 0 {
		t.Errorf("unrecorded resume ran: %d worker call(s), callbacks %v", n, sink.got())
	}
	if err := os.Chmod(runsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if rec := onlyRecord(t, tr); rec.Resumes != 0 {
		t.Errorf("record has %d resume(s), want 0", rec.Resumes)
	}
	tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
	tr.Wait()
	wantOneCallback(t, sink.got(), "main", callbackEventCompleted)
}

// TestDelivered_OtherRunnerAndOnDisk: a confirmation reaches the run however
// the host routes it: through another Runner on the same directory, or, for
// a run whose process stopped, through its record on disk.
func TestDelivered_OtherRunnerAndOnDisk(t *testing.T) {
	dir := t.TempDir()
	alice := newRecordRunner(t, dir, newStageDispatcher(""), "")
	addTask(t, alice, "", false)
	bob := newRecordRunner(t, dir, newStageDispatcher(""), "")
	sink := &sinkRecorder{}
	if _, err := alice.Run(context.Background(), &global.RunRequest{Project: recProject, ConfirmDelivery: true}, sink.sink); err != nil {
		t.Fatal(err)
	}
	alice.Wait()
	got := sink.got()
	if len(got) != 1 {
		t.Fatalf("callbacks = %+v", got)
	}
	bob.Delivered(recProject, got[0].RunID, "main")
	wantNoRunFiles(t, alice)

	// A dead run awaiting delivery, confirmed before any Recover.
	payload, _ := json.Marshal(CallbackPayload{Event: callbackEventCompleted, Project: recProject, Path: "main", RunID: "dead0109-run"})
	writeDeadRecord(t, bob, RunRecord{ID: "dead0109-run", TaskSets: []string{"main"}, State: global.RunStateAwaitingDelivery,
		ConfirmDelivery: true, Notified: []string{"main"}, Outbox: map[string]json.RawMessage{"main": payload}})
	bob.Delivered(recProject, "dead0109-run", "main")
	wantNoRunFiles(t, bob)

	// Ids that are not run ids are ignored.
	bob.Delivered(recProject, "../../x", "main")
}

// TestRecover_NoSinkKeepsOutbox: notifications awaiting delivery are kept
// when the host has nobody to hand them to yet, and handed over later.
func TestRecover_NoSinkKeepsOutbox(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	addTask(t, tr, "", false)
	payload, _ := json.Marshal(CallbackPayload{Event: callbackEventCompleted, Project: recProject, Path: "main", RunID: "dead0110-run"})
	writeDeadRecord(t, tr, RunRecord{ID: "dead0110-run", TaskSets: []string{"main"}, State: global.RunStateAwaitingDelivery,
		ConfirmDelivery: true, Notified: []string{"main"}, Outbox: map[string]json.RawMessage{"main": payload}})

	tr.Recover(RecoverOptions{Resume: true, Attach: func(RunInfo) Attachment { return Attachment{} }})
	if rec := onlyRecord(t, tr); len(rec.Outbox) != 1 {
		t.Fatalf("outbox dropped without a sink: %+v", rec)
	}
	sink := &sinkRecorder{}
	var asked []RunInfo
	tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
	if got := sink.got(); len(got) != 1 || got[0].RunID != "dead0110-run" {
		t.Fatalf("handed over: %+v", got)
	}
	tr.Delivered(recProject, "dead0110-run", "main")
	wantNoRunFiles(t, tr)
}

// TestRun_LimitsSetWithoutLimits: beside a set with limits of its own, a set
// created without limits runs under the defaults stored with it, and a set
// whose file has no limits at all (written by an older version) under the
// configured limits.
func TestRun_LimitsSetWithoutLimits(t *testing.T) {
	d := newStageDispatcher("")
	d.failWorker = true
	tr := newRecordRunner(t, t.TempDir(), d, `"max_rounds": 10, "limits": {"max_worker": 4, "max_qa": 1},`)
	uuids := map[string]string{}
	for path, limits := range map[string]global.Limits{"a": {MaxWorker: 1, MaxQA: 1}, "b": {}, "c": {}} {
		if _, err := tr.tasks.CreateTaskSet(recProject, path, path, "", nil, false, limits, true, ""); err != nil {
			t.Fatal(err)
		}
		task, err := tr.tasks.CreateTask(recProject, path, "Task", "", &global.WorkExecution{Prompt: "Do the work."}, nil)
		if err != nil {
			t.Fatal(err)
		}
		uuids[path] = task.UUID
	}
	stripLimits(t, tr, "c")
	runWithSink(t, tr)
	for path, want := range map[string]int{"a": 1, "b": global.DefaultMaxWorker, "c": 4} {
		if got := getTaskIn(t, tr, uuids[path]).Work.Invocations; got != want {
			t.Errorf("set %s: %d worker invocation(s), want %d", path, got, want)
		}
	}
	wantLine := fmt.Sprintf("limits per task set: a worker=1 qa=1, b worker=%d qa=%d, c worker=4 qa=1", global.DefaultMaxWorker, global.DefaultMaxQA)
	if !strings.Contains(projectLog(t, tr, recProject), wantLine) {
		t.Errorf("run start line lacks %q:\n%s", wantLine, projectLog(t, tr, recProject))
	}
}

// stripLimits removes the limits from the file of task set path, as a file
// written by an older version has none.
func stripLimits(t *testing.T, tr *testRunner, path string) {
	t.Helper()
	var file string
	_ = filepath.WalkDir(filepath.Join(tr.config.ProjectsDir(), recProject), func(p string, de os.DirEntry, err error) error {
		if err == nil && !de.IsDir() && strings.HasSuffix(p, ".json") {
			if data, rerr := os.ReadFile(p); rerr == nil && strings.Contains(string(data), `"path": "`+path+`"`) {
				file = p
			}
		}
		return nil
	})
	if file == "" {
		t.Fatalf("no file for task set %s", path)
	}
	data, _ := os.ReadFile(file)
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	delete(m, "limits")
	out, _ := json.Marshal(m)
	if err := os.WriteFile(file, out, 0o600); err != nil {
		t.Fatal(err)
	}
}
