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

	"go.bison9.com/maestro/config"
	"go.bison9.com/maestro/global"
)

// writeDeadRecord puts the record of a run whose process has gone (its lock
// file exists and nobody holds it) in the project's runs directory.
func writeDeadRecord(t *testing.T, tr *testRunner, rec RunRecord) {
	t.Helper()
	if rec.Project == "" {
		rec.Project = recProject
	}
	if rec.Kind == "" {
		rec.Kind = global.RunKindRun
	}
	if rec.State == "" {
		rec.State = global.RunStateRunning
	}
	if rec.StartedAt.IsZero() {
		rec.StartedAt = time.Now().Add(-time.Hour)
		rec.LastStartedAt = rec.StartedAt
	}
	dir := tr.runsDir(recProject)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(dir, rec.ID+global.RunRecordSuffix), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, rec.ID+global.RunLockSuffix), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestRecover_GivesUpAtLimit: a run interrupted after its last resume is
// given up: its caller is told once (event interrupted), it stays on disk as
// interrupted, and a task_run covering it removes it.
func TestRecover_GivesUpAtLimit(t *testing.T) {
	d := newStageDispatcher("")
	tr := newRecordRunner(t, t.TempDir(), d, "")
	task := addTask(t, tr, "", false)
	writeDeadRecord(t, tr, RunRecord{ID: "dead0001-run", TaskSets: []string{"main"}, Resumes: 3, Target: json.RawMessage(`{"chat":"bob"}`)})

	sink := &sinkRecorder{}
	var asked []RunInfo
	for i := 0; i < 2; i++ {
		tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
	}
	got := sink.got()
	if len(got) != 1 {
		t.Fatalf("callbacks = %+v, want one", got)
	}
	cp := got[0]
	if cp.Event != callbackEventInterrupted || cp.ErrorCode != callbackErrorInterrupted ||
		cp.ErrorMessage != "gave up after 3 interrupted resumes" || cp.RunID != "dead0001-run" || cp.Resumes != 3 {
		t.Errorf("callback = %+v", cp)
	}
	if len(cp.Tasks) != 1 || cp.Tasks[0].Status != global.ExecutionStatusWaiting {
		t.Errorf("callback tasks = %+v", cp.Tasks)
	}
	if d.callCount(global.RunStageWorker) != 0 {
		t.Error("a given-up run made a model call")
	}
	rec := onlyRecord(t, tr)
	if rec.State != global.RunStateGivenUp || rec.Reason != "gave up after 3 interrupted resumes" || rec.MaxResumes != 3 {
		t.Errorf("record: state %q, reason %q, max %d", rec.State, rec.Reason, rec.MaxResumes)
	}
	status, err := tr.GetTaskStatus(recProject, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Runs) != 1 || status.Runs[0].State != global.RunStateInterrupted || status.Runs[0].Reason != rec.Reason || status.Runs[0].Resumes != 3 {
		t.Errorf("task_status runs = %+v", status.Runs)
	}
	wantLogLines(t, tr, "Run dead0001 not resumed: gave up after 3 interrupted resumes. 1 task(s) are still waiting; call task_run to continue.")

	if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	tr.Wait()
	wantNoRunFiles(t, tr)
	if getTaskIn(t, tr, task.UUID).Work.Status != global.ExecutionStatusDone {
		t.Error("task_run after the give-up did not finish the task")
	}
}

// TestRecover_NotResumed: a cancelled project, or a run the host abandons,
// is marked interrupted with the reason; nothing runs and nobody is told.
func TestRecover_NotResumed(t *testing.T) {
	tests := []struct {
		name       string
		cancel     bool
		abandon    string
		wantReason string
		wantAsked  int
	}{
		{name: "cancelled project", cancel: true, wantReason: reasonCancelled},
		{name: "abandoned by the host", abandon: "the task that started it was interrupted too", wantReason: "the task that started it was interrupted too", wantAsked: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newStageDispatcher("")
			tr := newRecordRunner(t, t.TempDir(), d, "")
			addTask(t, tr, "", false)
			writeDeadRecord(t, tr, RunRecord{ID: "dead0002-run", TaskSets: []string{"main"}})
			if tt.cancel {
				status := global.ProjectStatusCancelled
				if _, err := tr.projects.Update(recProject, nil, nil, nil, &status, nil); err != nil {
					t.Fatalf("cancel project: %v", err)
				}
			}
			sink := &sinkRecorder{}
			asked := 0
			for i := 0; i < 2; i++ {
				tr.Recover(RecoverOptions{Resume: true, Attach: func(RunInfo) Attachment {
					asked++
					return Attachment{Notify: sink.sink, Abandon: tt.abandon}
				}})
			}
			tr.Wait()
			if asked != 2*tt.wantAsked {
				t.Errorf("Attach called %d times, want %d", asked, 2*tt.wantAsked)
			}
			if len(sink.got()) != 0 || d.callCount(global.RunStageWorker) != 0 {
				t.Errorf("callbacks %v, worker calls %d; want none", sink.got(), d.callCount(global.RunStageWorker))
			}
			rec := onlyRecord(t, tr)
			if rec.State != global.RunStateInterrupted || rec.Reason != tt.wantReason {
				t.Errorf("record: state %q, reason %q", rec.State, rec.Reason)
			}
			if n := strings.Count(projectLog(t, tr, recProject), "Run dead0002 not resumed: "+tt.wantReason+"."); n != 1 {
				t.Errorf("'not resumed' logged %d times, want once", n)
			}
		})
	}
}

// TestRecover_ResumeDelay: inside the resume delay the run waits, shown as
// resume_pending with when it may resume; after it, it resumes.
func TestRecover_ResumeDelay(t *testing.T) {
	d := newStageDispatcher("")
	tr := newRecordRunner(t, t.TempDir(), d, "")
	task := addTask(t, tr, "", false)
	now := time.Now()
	writeDeadRecord(t, tr, RunRecord{ID: "dead0003-run", TaskSets: []string{"main"}, StartedAt: now, LastStartedAt: now})

	sink := &sinkRecorder{}
	var asked []RunInfo
	tr.Recover(RecoverOptions{Resume: true, ResumeDelay: time.Hour, Attach: sink.attach(&asked)})
	rec := onlyRecord(t, tr)
	if rec.State != global.RunStateResumePending || rec.NextResumeAt == nil || !rec.NextResumeAt.Equal(rec.LastStartedAt.Add(time.Hour)) {
		t.Errorf("record: state %q, next resume %v", rec.State, rec.NextResumeAt)
	}
	status, _ := tr.GetTaskStatus(recProject, "", "")
	if len(status.Runs) != 1 || status.Runs[0].State != global.RunStateResumePending || status.Runs[0].NextResumeAt == nil || status.Runs[0].MaxResumes != 3 {
		t.Errorf("task_status runs = %+v", status.Runs)
	}
	if d.callCount(global.RunStageWorker) != 0 {
		t.Error("the run resumed inside its delay")
	}

	tr.Recover(RecoverOptions{Resume: true, ResumeDelay: time.Nanosecond, Attach: sink.attach(&asked)})
	tr.Wait()
	wantNoRunFiles(t, tr)
	if getTaskIn(t, tr, task.UUID).Work.Status != global.ExecutionStatusDone || len(sink.got()) != 1 {
		t.Errorf("after the delay: task %s, callbacks %v", getTaskIn(t, tr, task.UUID).Work.Status, sink.got())
	}
}

// TestRecover_LeavesLiveAndBlockedRuns: a run live in another runner (process)
// is not touched, and an interrupted run is not resumed while another run of
// its project is running.
func TestRecover_LeavesLiveAndBlockedRuns(t *testing.T) {
	dir := t.TempDir()
	blocked := newStageDispatcher(global.RunStageWorker)
	alice := newRecordRunner(t, dir, blocked, "")
	addTask(t, alice, "", false)
	if _, err := alice.tasks.CreateTaskSet(recProject, "other", "Other", "", nil, false, global.Limits{}, true, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.tasks.CreateTask(recProject, "other", "Task", "", &global.WorkExecution{Prompt: "Do the work."}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.Run(context.Background(), &global.RunRequest{Project: recProject, Path: "main"}, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitReached(t, blocked, global.RunStageWorker)
	live := onlyRecord(t, alice)
	writeDeadRecord(t, alice, RunRecord{ID: "dead0004-run", Path: "other", TaskSets: []string{"other"}})

	d := newStageDispatcher("")
	bob := newRecordRunner(t, dir, d, "")
	sink := &sinkRecorder{}
	var asked []RunInfo
	bob.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
	bob.Wait()
	if len(asked) != 0 || d.callCount(global.RunStageWorker) != 0 {
		t.Errorf("Recover acted while a run was live: asked %+v, %d worker call(s)", asked, d.callCount(global.RunStageWorker))
	}
	recs, _ := runFiles(t, bob)
	for _, rec := range recs {
		switch rec.ID {
		case live.ID:
			if rec.State != global.RunStateRunning || len(rec.InFlight) != 1 {
				t.Errorf("live record changed: %+v", rec)
			}
		case "dead0004-run":
			if rec.InterruptedAt != nil || rec.State != global.RunStateRunning {
				t.Errorf("interrupted run settled while another ran: %+v", rec)
			}
		}
	}

	close(blocked.release)
	alice.Wait()
	bob.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
	bob.Wait()
	wantNoRunFiles(t, bob)
	if len(asked) != 1 || asked[0].ID != "dead0004-run" || len(sink.got()) != 1 {
		t.Errorf("after the live run ended: asked %+v, callbacks %v", asked, sink.got())
	}
}

// TestRecover_Concurrent: several runners (processes) recovering the same
// interrupted run at once resume it once.
func TestRecover_Concurrent(t *testing.T) {
	dir := t.TempDir()
	setup := newRecordRunner(t, dir, &stageDispatcher{}, "")
	task := addTask(t, setup, "", false)
	writeDeadRecord(t, setup, RunRecord{ID: "dead0005-run", TaskSets: []string{"main"}})

	const n = 6
	dispatchers := make([]*stageDispatcher, n)
	runners := make([]*testRunner, n)
	for i := range runners {
		dispatchers[i] = newStageDispatcher("")
		runners[i] = newRecordRunner(t, dir, dispatchers[i], "")
	}
	sink := &sinkRecorder{}
	var mu sync.Mutex
	var asked []RunInfo
	attach := sink.attach(&asked)
	var wg sync.WaitGroup
	for _, tr := range runners {
		wg.Add(1)
		go func(tr *testRunner) {
			defer wg.Done()
			tr.Recover(RecoverOptions{Resume: true, Attach: func(info RunInfo) Attachment {
				mu.Lock()
				defer mu.Unlock()
				return attach(info)
			}})
		}(tr)
	}
	wg.Wait()
	calls := 0
	for i, tr := range runners {
		tr.Wait()
		calls += dispatchers[i].callCount(global.RunStageWorker)
	}
	if calls != 1 || len(asked) != 1 || len(sink.got()) != 1 {
		t.Errorf("%d worker call(s), %d attach(es), %d callback(s); want 1 each", calls, len(asked), len(sink.got()))
	}
	if got := getTaskIn(t, setup, task.UUID); got.Work.Status != global.ExecutionStatusDone || got.Work.Invocations != 1 {
		t.Errorf("task %s/%d, want done/1", got.Work.Status, got.Work.Invocations)
	}
	wantNoRunFiles(t, setup)
}

// TestRecover_UncoveredRecordStays: a task_run that does not cover an
// interrupted run leaves it pending; the run's record names its project's
// directory even when it was moved with a rename.
func TestRecover_UncoveredRecordStays(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), &stageDispatcher{}, "")
	addTask(t, tr, "", false)
	if _, err := tr.tasks.CreateTaskSet(recProject, "other", "Other", "", nil, false, global.Limits{}, true, ""); err != nil {
		t.Fatal(err)
	}
	writeDeadRecord(t, tr, RunRecord{ID: "dead0006-run", Project: "old-name", Path: "other", TaskSets: []string{"other"}})

	if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject, Path: "main"}, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	tr.Wait()
	rec := onlyRecord(t, tr)
	if rec.ID != "dead0006-run" || rec.InterruptedAt == nil {
		t.Errorf("uncovered record: %+v, want kept and marked interrupted", rec)
	}

	sink := &sinkRecorder{}
	var asked []RunInfo
	tr.Recover(RecoverOptions{Resume: true, Attach: sink.attach(&asked)})
	tr.Wait()
	if len(asked) != 1 || asked[0].Project != recProject {
		t.Errorf("Attach asked about %+v, want project %s", asked, recProject)
	}
	wantNoRunFiles(t, tr)
}

// TestRecover_RecordWithoutTaskSets: a run stopped before it picked its tasks
// is removed; nothing ran and nobody was told.
func TestRecover_RecordWithoutTaskSets(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), &stageDispatcher{}, "")
	addTask(t, tr, "", false)
	writeDeadRecord(t, tr, RunRecord{ID: "dead0007-run"})
	var asked []RunInfo
	tr.Recover(RecoverOptions{Resume: true, Attach: (&sinkRecorder{}).attach(&asked)})
	tr.Wait()
	wantNoRunFiles(t, tr)
	if len(asked) != 0 {
		t.Errorf("Attach asked about %+v", asked)
	}
}

// TestRunCallback_PreflightAndRecoveryAbort: a run whose pre-flight check fails tells
// its caller, with the reason; a run aborted by the recovery timeout tells it
// too.
func TestRunCallback_PreflightAndRecoveryAbort(t *testing.T) {
	tests := []struct {
		name        string
		setup       func(d *stageDispatcher)
		runnerExtra string
		wantCode    string
		wantMessage string
	}{
		{name: "pre-flight unavailable", setup: func(d *stageDispatcher) { d.unavailable = true },
			wantCode: callbackErrorPreflight, wantMessage: "Pre-flight check: LLM test-llm is not available (possibly rate limited)"},
		{name: "recovery timeout", runnerExtra: `"round_delay_seconds": 2,`,
			setup: func(d *stageDispatcher) {
				d.failWorker = true
				d.recovery = &config.LLMRecoveryConfig{TestPrompt: "probe", TestScheduleSeconds: []int{0}, AbortAfterSeconds: 1}
			},
			wantCode: "task_failed", wantMessage: "LLM exited with code 1: unavailable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newStageDispatcher("")
			tt.setup(d)
			tr := newRecordRunner(t, t.TempDir(), d, tt.runnerExtra)
			addTask(t, tr, "", false)
			sink := &sinkRecorder{}
			if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, sink.sink); err != nil {
				t.Fatalf("Run: %v", err)
			}
			tr.Wait()
			got := sink.got()
			if len(got) != 1 || got[0].Event != callbackEventFailed || got[0].ErrorCode != tt.wantCode || got[0].ErrorMessage != tt.wantMessage {
				t.Errorf("callbacks = %+v, want one failed with %s: %s", got, tt.wantCode, tt.wantMessage)
			}
			wantNoRunFiles(t, tr)
		})
	}
}

// TestDelivered_InProcess: a run with ConfirmDelivery keeps its record, live,
// until the host confirms each task set's notification; meanwhile it is not a
// run in progress. Confirmations for unknown runs or paths are ignored.
func TestDelivered_InProcess(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), &stageDispatcher{}, "")
	addTask(t, tr, "", false)
	if _, err := tr.tasks.CreateTaskSet(recProject, "second", "Second", "", nil, false, global.Limits{}, true, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.tasks.CreateTask(recProject, "second", "Task", "", &global.WorkExecution{Prompt: "Do the work."}, nil); err != nil {
		t.Fatal(err)
	}
	sink := &sinkRecorder{}
	if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject, ConfirmDelivery: true}, sink.sink); err != nil {
		t.Fatalf("Run: %v", err)
	}
	tr.Wait()
	got := sink.got()
	if len(got) != 2 {
		t.Fatalf("callbacks = %+v, want two", got)
	}
	rec := onlyRecord(t, tr)
	if rec.State != global.RunStateAwaitingDelivery || len(rec.Outbox) != 2 || got[0].RunID != rec.ID {
		t.Fatalf("record: state %q, outbox %d, payload run %q", rec.State, len(rec.Outbox), got[0].RunID)
	}
	if live, _ := tr.liveRun(recProject); live {
		t.Error("a run awaiting delivery counts as in progress")
	}

	tr.Delivered(recProject, "no-such-run", "main")
	tr.Delivered("other-project", rec.ID, "main")
	tr.Delivered(recProject, rec.ID, "no-such-set")
	if len(onlyRecord(t, tr).Outbox) != 2 {
		t.Error("an unknown confirmation changed the outbox")
	}
	tr.Delivered(recProject, rec.ID, "main")
	if r := onlyRecord(t, tr); len(r.Outbox) != 1 || r.Outbox["second"] == nil {
		t.Errorf("outbox after confirming main: %v", r.Outbox)
	}
	tr.Delivered(recProject, rec.ID, "second")
	wantNoRunFiles(t, tr)
}

// sinkRecorder collects the payloads handed to a CompletionSink.
type sinkRecorder struct {
	mu       sync.Mutex
	payloads []CallbackPayload
}

func (s *sinkRecorder) sink(payload []byte) {
	var cp CallbackPayload
	if err := json.Unmarshal(payload, &cp); err != nil {
		panic(err)
	}
	s.mu.Lock()
	s.payloads = append(s.payloads, cp)
	s.mu.Unlock()
}

func (s *sinkRecorder) got() []CallbackPayload {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]CallbackPayload(nil), s.payloads...)
}

// attach returns RecoverOptions.Attach giving every run rec's sink, and
// recording the runs it was asked about.
func (s *sinkRecorder) attach(asked *[]RunInfo) func(RunInfo) Attachment {
	var mu sync.Mutex
	return func(info RunInfo) Attachment {
		mu.Lock()
		*asked = append(*asked, info)
		mu.Unlock()
		return Attachment{Notify: s.sink}
	}
}

func wantLogLines(t *testing.T, tr *testRunner, lines ...string) {
	t.Helper()
	log := projectLog(t, tr, recProject)
	for _, line := range lines {
		if !strings.Contains(log, line) {
			t.Errorf("project log lacks %q:\n%s", line, log)
		}
	}
}

// wantWorkerHistory fails unless the task's result file keeps the worker's
// first prompt and response.
func wantWorkerHistory(t *testing.T, tr *testRunner, uuid string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(tr.tasks.GetResultsDir(recProject), uuid+".json"))
	if err != nil {
		t.Fatalf("read result: %v", err)
	}
	var res global.TaskResult
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	var prompt, response bool
	for _, m := range res.History {
		if m.Role == "worker" && m.Invocation == 1 {
			prompt = prompt || m.Type == "prompt"
			response = response || m.Type == "response"
		}
	}
	if !prompt || !response {
		t.Errorf("history lost the first worker call (prompt %t, response %t)", prompt, response)
	}
}
