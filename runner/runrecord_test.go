/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"go.bison9.com/maestro/config"
	"go.bison9.com/maestro/global"
	"go.bison9.com/maestro/llm"
)

const recProject = "rp"

// stageDispatcher answers worker, QA and revision calls and can hold, fail or
// panic in one of them. QA calls get the next verdict from qaVerdicts ("pass"
// once they run out). Probe calls (recovery) always fail.
type stageDispatcher struct {
	blockAt     string        // stage whose calls wait until release is closed
	reached     chan string   // gets the stage when a call starts waiting (buffered)
	release     chan struct{} // closed to let blocked calls go on
	onBlock     func()        // called when a call starts waiting, if set
	panicAt     string        // stage whose calls panic
	failWorker  bool          // worker calls fail with exit code 1
	unavailable bool          // TestLLM reports the model unavailable
	testLLMErr  error         // TestLLM fails with this error
	recovery    *config.LLMRecoveryConfig
	onCall      func(stage, prompt string) // called at the start of every task call, if set
	blockSkip   int                        // calls of blockAt let through before one blocks
	blockTest   bool                       // TestLLM (the pre-flight check) waits like a blocked call

	mu         sync.Mutex
	qaVerdicts []string
	calls      map[string]int // task calls made, by stage
}

// callCount returns how many task calls were made at stage.
func (d *stageDispatcher) callCount(stage string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls[stage]
}

// wait blocks like a call at stage blockAt: signals, then waits for release,
// or for ctx to be cancelled (an aborted call), when it returns ctx's error.
func (d *stageDispatcher) wait(ctx context.Context, stage string) error {
	if d.onBlock != nil {
		d.onBlock()
	}
	select {
	case d.reached <- stage:
	default:
	}
	select {
	case <-d.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func stageOf(prompt string) string {
	switch {
	case prompt == "probe":
		return "probe"
	case strings.Contains(prompt, "=== WORK RESULT TO REVIEW ==="):
		return global.RunStageQA
	case strings.Contains(prompt, "=== QA FEEDBACK ==="):
		return global.RunStageRevision
	}
	return global.RunStageWorker
}

func (d *stageDispatcher) Dispatch(ctx context.Context, req *llm.DispatchRequest) (*llm.DispatchResult, error) {
	stage := stageOf(req.Prompt)
	if stage != "probe" && d.onCall != nil {
		d.onCall(stage, req.Prompt)
	}
	if stage == d.panicAt {
		panic("simulated dispatcher panic")
	}
	d.mu.Lock()
	if d.calls == nil {
		d.calls = make(map[string]int)
	}
	d.calls[stage]++
	block := stage == d.blockAt && d.calls[stage] > d.blockSkip
	d.mu.Unlock()
	if block {
		if err := d.wait(ctx, stage); err != nil {
			return nil, err
		}
	}

	fail := &llm.DispatchResult{ExitCode: 1, Stderr: "unavailable"}
	text := "ok"
	switch {
	case stage == "probe":
		return fail, nil
	case stage == global.RunStageWorker && d.failWorker:
		return fail, nil
	case stage == global.RunStageQA:
		d.mu.Lock()
		verdict := "pass"
		if len(d.qaVerdicts) > 0 {
			verdict, d.qaVerdicts = d.qaVerdicts[0], d.qaVerdicts[1:]
		}
		d.mu.Unlock()
		text = `{"verdict":"` + verdict + `"}`
	}
	return &llm.DispatchResult{
		ExitCode: 0, Stdout: text, Text: text,
		ResponseParsed: true, NormalTermination: true, Success: true,
	}, nil
}

func (d *stageDispatcher) GetLLM(id string) *config.LLM {
	return &config.LLM{ID: id, RecoveryConfig: d.recovery}
}
func (d *stageDispatcher) GetExecInfo(string) *llm.LLMExecInfo { return &llm.LLMExecInfo{} }
func (d *stageDispatcher) TestLLM(string) (bool, error) {
	if d.blockTest {
		_ = d.wait(context.Background(), "preflight")
	}
	return !d.unavailable, d.testLLMErr
}

func newStageDispatcher(blockAt string) *stageDispatcher {
	return &stageDispatcher{blockAt: blockAt, reached: make(chan string, 1), release: make(chan struct{})}
}

// newRecordRunner builds a host-dispatched runner in dir with project "rp"
// and an unvalidated task set "main". runnerExtra is as for
// setupTestRunnerInDirWithRunner.
func newRecordRunner(t *testing.T, dir string, d llm.Dispatcher, runnerExtra string) *testRunner {
	t.Helper()
	tr := setupTestRunnerInDirWithRunner(t, dir, runnerExtra)
	tr.llm = d
	tr.SetHostDispatched(true)
	if !tr.projects.ProjectExists(recProject) {
		if _, err := tr.projects.Create(recProject, "Run Records", "run record tests", "", "", "none"); err != nil {
			t.Fatalf("create project: %v", err)
		}
		if _, err := tr.tasks.CreateTaskSet(recProject, "main", "Main", "", nil, false, global.Limits{}, true, ""); err != nil {
			t.Fatalf("create task set: %v", err)
		}
	}
	return tr
}

func addTask(t *testing.T, tr *testRunner, taskType string, withQA bool) *global.Task {
	t.Helper()
	var qa *global.QAExecution
	if withQA {
		qa = &global.QAExecution{Enabled: true, Prompt: "Review the work."}
	}
	task, err := tr.tasks.CreateTask(recProject, "main", "Task", taskType, &global.WorkExecution{Prompt: "Do the work."}, qa)
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	return task
}

// runFiles returns the run records in the project's runs directory, and the
// names of every other file there except the start lock.
func runFiles(t *testing.T, tr *testRunner) ([]RunRecord, []string) {
	t.Helper()
	entries, err := os.ReadDir(tr.runsDir(recProject))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		t.Fatalf("read runs dir: %v", err)
	}
	var recs []RunRecord
	var others []string
	for _, e := range entries {
		name := e.Name()
		switch {
		case name == global.RunStartLockName:
		case strings.HasSuffix(name, global.RunRecordSuffix):
			data, err := os.ReadFile(filepath.Join(tr.runsDir(recProject), name))
			if err != nil {
				t.Fatalf("read %s: %v", name, err)
			}
			var rec RunRecord
			if err := json.Unmarshal(data, &rec); err != nil {
				t.Fatalf("parse %s: %v", name, err)
			}
			if name != rec.ID+global.RunRecordSuffix {
				t.Errorf("record file %s holds run %s", name, rec.ID)
			}
			recs = append(recs, rec)
		default:
			others = append(others, name)
		}
	}
	return recs, others
}

// onlyRecord returns the one run record on disk.
func onlyRecord(t *testing.T, tr *testRunner) RunRecord {
	t.Helper()
	recs, _ := runFiles(t, tr)
	if len(recs) != 1 {
		t.Fatalf("found %d run record(s), want 1", len(recs))
	}
	return recs[0]
}

// wantNoRunFiles fails unless the runs directory holds nothing but the start
// lock.
func wantNoRunFiles(t *testing.T, tr *testRunner) {
	t.Helper()
	recs, others := runFiles(t, tr)
	if len(recs) != 0 || len(others) != 0 {
		t.Errorf("runs directory still holds %d record(s) and %v", len(recs), others)
	}
}

func waitReached(t *testing.T, d *stageDispatcher, want string) {
	t.Helper()
	select {
	case got := <-d.reached:
		if got != want {
			t.Fatalf("blocked in %s, want %s", got, want)
		}
	case <-time.After(10 * time.Second):
		close(d.release)
		t.Fatalf("run never reached %s", want)
	}
}

func compactJSON(raw json.RawMessage) string {
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		return "invalid JSON: " + string(raw)
	}
	return b.String()
}

func lockTaken(t *testing.T, path string) bool {
	t.Helper()
	lock := flock.New(path)
	ok, err := lock.TryLock()
	if err != nil {
		t.Fatalf("TryLock %s: %v", path, err)
	}
	if ok {
		_ = lock.Unlock()
	}
	return !ok
}

// TestRunRecord_FieldsAndLock: a run has a record with the request's details
// and a lock that is held while it runs; both go when it ends.
func TestRunRecord_FieldsAndLock(t *testing.T) {
	d := newStageDispatcher(global.RunStageWorker)
	tr := newRecordRunner(t, t.TempDir(), d, "")
	tr.SetHostBilling(func(context.Context) string { return "host-code" })
	task := addTask(t, tr, "check", false)
	addTask(t, tr, "other", false)

	parallel := false
	target := json.RawMessage(`{"chat":"alice"}`)
	before := time.Now()
	res, err := tr.Run(context.Background(), &global.RunRequest{
		Project: recProject, Path: "main", Type: "check", Parallel: &parallel, Target: target,
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.TasksFound != 1 {
		t.Fatalf("TasksFound = %d, want 1", res.TasksFound)
	}
	waitReached(t, d, global.RunStageWorker)

	rec := onlyRecord(t, tr)
	if rec.ID == "" || rec.Kind != global.RunKindRun || rec.Project != recProject || rec.Path != "main" || rec.Type != "check" {
		t.Errorf("identity = %q %q %q %q %q", rec.ID, rec.Kind, rec.Project, rec.Path, rec.Type)
	}
	if rec.Parallel == nil || *rec.Parallel {
		t.Errorf("Parallel = %v, want false", rec.Parallel)
	}
	if rec.Billing != "" || rec.HostBilling != "host-code" {
		t.Errorf("billing = %q, host billing = %q; want \"\" and host-code", rec.Billing, rec.HostBilling)
	}
	if !reflect.DeepEqual(rec.TaskSets, []string{"main"}) {
		t.Errorf("TaskSets = %v, want [main]", rec.TaskSets)
	}
	if compactJSON(rec.Target) != compactJSON(target) {
		t.Errorf("Target = %s, want %s", rec.Target, target)
	}
	if rec.State != global.RunStateRunning || rec.Reason != "" || rec.Resumes != 0 || rec.InterruptedAt != nil {
		t.Errorf("state = %q, reason = %q, resumes = %d, interrupted at %v", rec.State, rec.Reason, rec.Resumes, rec.InterruptedAt)
	}
	if rec.StartedAt.Before(before) || !rec.LastStartedAt.Equal(rec.StartedAt) {
		t.Errorf("started %v, last started %v, test began %v", rec.StartedAt, rec.LastStartedAt, before)
	}
	if want := map[string]string{task.UUID: global.RunStageWorker}; !reflect.DeepEqual(rec.InFlight, want) {
		t.Errorf("InFlight = %v, want %v", rec.InFlight, want)
	}
	lockPath := filepath.Join(tr.runsDir(recProject), rec.ID+global.RunLockSuffix)
	if !lockTaken(t, lockPath) {
		t.Error("the run's lock is not held while it runs")
	}

	close(d.release)
	tr.Wait()
	wantNoRunFiles(t, tr)
}

// TestRunRecord_InFlightStage: the record names the stage of a task's model
// call while the call is out, and only that one.
func TestRunRecord_InFlightStage(t *testing.T) {
	for _, stage := range []string{global.RunStageWorker, global.RunStageQA, global.RunStageRevision} {
		t.Run(stage, func(t *testing.T) {
			d := newStageDispatcher(stage)
			d.qaVerdicts = []string{"fail", "pass"}
			tr := newRecordRunner(t, t.TempDir(), d, "")
			task := addTask(t, tr, "", true)

			if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, nil); err != nil {
				t.Fatalf("Run: %v", err)
			}
			waitReached(t, d, stage)
			if got, want := onlyRecord(t, tr).InFlight, map[string]string{task.UUID: stage}; !reflect.DeepEqual(got, want) {
				t.Errorf("InFlight = %v, want %v", got, want)
			}

			close(d.release)
			tr.Wait()
			wantNoRunFiles(t, tr)
			if got := getTaskIn(t, tr, task.UUID); got.Work.Status != global.ExecutionStatusDone {
				t.Errorf("task ended %s, want done", got.Work.Status)
			}
		})
	}
}

func getTaskIn(t *testing.T, tr *testRunner, uuid string) *global.Task {
	t.Helper()
	task, _, err := tr.tasks.GetTask(recProject, uuid)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	return task
}

// TestRunRecord_RemovedOnEveryExit: however a run ends, its record and lock
// are gone and the project is free for the next run.
func TestRunRecord_RemovedOnEveryExit(t *testing.T) {
	tests := []struct {
		name        string
		setup       func(t *testing.T, tr *testRunner, d *stageDispatcher)
		runnerExtra string
		path        string
		wantErr     bool
		wantMessage string
		wantLog     string
	}{
		{
			name:  "completed",
			setup: func(t *testing.T, tr *testRunner, _ *stageDispatcher) { addTask(t, tr, "", true) },
		},
		{
			name:        "no eligible tasks",
			setup:       func(*testing.T, *testRunner, *stageDispatcher) {},
			wantMessage: "no eligible tasks found",
		},
		{
			name: "template validation fails",
			setup: func(t *testing.T, tr *testRunner, _ *stageDispatcher) {
				if _, err := tr.tasks.CreateTaskSet(recProject, "checked", "Checked", "", nil, false, global.Limits{}, false, ""); err != nil {
					t.Fatalf("create task set: %v", err)
				}
			},
			path:    "checked",
			wantErr: true,
		},
		{
			name: "pre-flight: model unavailable",
			setup: func(t *testing.T, tr *testRunner, d *stageDispatcher) {
				addTask(t, tr, "", false)
				d.unavailable = true
			},
			wantLog: "Pre-flight check: LLM test-llm is not available",
		},
		{
			name: "pre-flight: check fails",
			setup: func(t *testing.T, tr *testRunner, d *stageDispatcher) {
				addTask(t, tr, "", false)
				d.testLLMErr = errors.New("no route")
			},
			wantLog: "Pre-flight check failed for test-llm",
		},
		{
			name: "recovery timeout",
			setup: func(t *testing.T, tr *testRunner, d *stageDispatcher) {
				addTask(t, tr, "", false)
				d.failWorker = true
				d.recovery = &config.LLMRecoveryConfig{TestPrompt: "probe", TestScheduleSeconds: []int{0}, AbortAfterSeconds: 1}
			},
			runnerExtra: `"round_delay_seconds": 2,`,
			wantLog:     "Recovery timeout reached, aborting run",
		},
		{
			name: "task panics",
			setup: func(t *testing.T, tr *testRunner, d *stageDispatcher) {
				addTask(t, tr, "", false)
				d.panicAt = global.RunStageWorker
			},
			wantLog: "crashed: simulated dispatcher panic",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newStageDispatcher("")
			tr := newRecordRunner(t, t.TempDir(), d, tt.runnerExtra)
			tt.setup(t, tr, d)

			res, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject, Path: tt.path}, nil)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Run error = %v, want error %t", err, tt.wantErr)
			}
			if tt.wantMessage != "" && res.Message != tt.wantMessage {
				t.Errorf("message = %q, want %q", res.Message, tt.wantMessage)
			}
			tr.Wait()

			wantNoRunFiles(t, tr)
			if _, busy := tr.runningProjects.Load(recProject); busy {
				t.Error("project still marked running")
			}
			if tt.wantLog != "" {
				logRes, err := tr.projects.GetLog(recProject, "", 0, 0)
				if err != nil {
					t.Fatalf("read log: %v", err)
				}
				log := strings.Join(logRes.Events, "\n")
				if !strings.Contains(log, tt.wantLog) {
					t.Errorf("project log lacks %q:\n%s", tt.wantLog, log)
				}
			}
		})
	}
}

// TestRunRecord_ParallelWorkers: workers running at once share one record.
// The first two worker calls wait for each other, so they are provably out
// together, and both must then be in the record; every call finds its own
// task in flight at its own stage. The record goes when they are done.
func TestRunRecord_ParallelWorkers(t *testing.T) {
	d := newStageDispatcher("")
	d.qaVerdicts = []string{"fail"} // one task is revised
	tr := newRecordRunner(t, t.TempDir(), d, "")
	uuidOf := make(map[string]string) // "[task-N]" -> task uuid
	for i := 0; i < 6; i++ {
		tag := fmt.Sprintf("[task-%d]", i)
		task, err := tr.tasks.CreateTask(recProject, "main", "Task", "",
			&global.WorkExecution{Prompt: "Do the work " + tag},
			&global.QAExecution{Enabled: true, Prompt: "Review " + tag})
		if err != nil {
			t.Fatalf("create task: %v", err)
		}
		uuidOf[tag] = task.UUID
	}
	tagRe := regexp.MustCompile(`\[task-\d+\]`)

	var mu sync.Mutex
	workersArrived := 0
	together := make(chan struct{})
	bothRead := make(chan struct{}) // neither returns (clearing its entry) before both have read
	readers := 0
	overlapSeen := 0
	d.onCall = func(stage, prompt string) {
		uuid := uuidOf[tagRe.FindString(prompt)]
		if uuid == "" {
			t.Errorf("%s call without a task tag", stage)
			return
		}

		// The first two worker calls meet here.
		mu.Lock()
		waitForOther := false
		if stage == global.RunStageWorker && workersArrived < 2 {
			workersArrived++
			waitForOther = true
			if workersArrived == 2 {
				close(together)
			}
		}
		mu.Unlock()
		if waitForOther {
			select {
			case <-together:
			case <-time.After(10 * time.Second):
				t.Error("the first two worker calls never ran at the same time")
				return
			}
		}

		rec := readRecord(t, tr)
		if rec == nil {
			return
		}
		if got := rec.InFlight[uuid]; got != stage {
			t.Errorf("%s call of task %s: record has it in flight as %q (in flight: %v)", stage, uuid, got, rec.InFlight)
		}
		if waitForOther {
			if len(rec.InFlight) != 2 {
				t.Errorf("two worker calls out together, record has in flight %v", rec.InFlight)
			}
			mu.Lock()
			overlapSeen++
			readers++
			if readers == 2 {
				close(bothRead)
			}
			mu.Unlock()
			select {
			case <-bothRead:
			case <-time.After(10 * time.Second):
				t.Error("the other worker call never read the record")
			}
		}
		if len(rec.InFlight) > 2 {
			t.Errorf("record has %d calls in flight, more than max_concurrent 2: %v", len(rec.InFlight), rec.InFlight)
		}
	}

	parallel := true
	if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject, Parallel: &parallel}, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	tr.Wait()

	wantNoRunFiles(t, tr)
	if overlapSeen != 2 {
		t.Errorf("%d worker call(s) checked the record while overlapping, want 2", overlapSeen)
	}
	for tag, uuid := range uuidOf {
		if got := getTaskIn(t, tr, uuid); got.Work.Status != global.ExecutionStatusDone {
			t.Errorf("task %s ended %s, want done", tag, got.Work.Status)
		}
	}
}

// readRecord reads the one run record, for use off the test goroutine (it
// reports with Errorf and returns nil on failure).
func readRecord(t *testing.T, tr *testRunner) *RunRecord {
	id := onlyRecordID(t, tr)
	if id == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(tr.runsDir(recProject), id+global.RunRecordSuffix))
	if err != nil {
		t.Errorf("read record: %v", err)
		return nil
	}
	var rec RunRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Errorf("parse record: %v", err)
		return nil
	}
	return &rec
}

// onlyRecordID returns the id of the one run record, for use off the test
// goroutine (it reports with Errorf).
func onlyRecordID(t *testing.T, tr *testRunner) string {
	entries, _ := os.ReadDir(tr.runsDir(recProject))
	var ids []string
	for _, e := range entries {
		if name := e.Name(); strings.HasSuffix(name, global.RunRecordSuffix) {
			ids = append(ids, strings.TrimSuffix(name, global.RunRecordSuffix))
		}
	}
	if len(ids) != 1 {
		t.Errorf("found run records %v, want one", ids)
		return ""
	}
	return ids[0]
}

// TestRunRecord_Dispatch: a dispatch has a record of kind dispatch for its
// own task set, and does not stop a run from starting.
func TestRunRecord_Dispatch(t *testing.T) {
	d := newStageDispatcher(global.RunStageWorker)
	tr := newRecordRunner(t, t.TempDir(), d, "")

	res, err := tr.RunDispatch(context.Background(), &DispatchRequest{
		Project: recProject, Prompt: "Do the work.", Billing: "b-1", Target: json.RawMessage(`{"chat":"bob"}`),
	}, nil)
	if err != nil {
		t.Fatalf("RunDispatch: %v", err)
	}
	waitReached(t, d, global.RunStageWorker)

	rec := onlyRecord(t, tr)
	if rec.Kind != global.RunKindDispatch || rec.Path != res.Path || !reflect.DeepEqual(rec.TaskSets, []string{res.Path}) {
		t.Errorf("kind %q, path %q, task sets %v; want dispatch at %s", rec.Kind, rec.Path, rec.TaskSets, res.Path)
	}
	if rec.Billing != "b-1" || rec.HostBilling != "" || compactJSON(rec.Target) != `{"chat":"bob"}` {
		t.Errorf("billing %q, host billing %q, target %s", rec.Billing, rec.HostBilling, rec.Target)
	}
	if want := map[string]string{res.UUID: global.RunStageWorker}; !reflect.DeepEqual(rec.InFlight, want) {
		t.Errorf("InFlight = %v, want %v", rec.InFlight, want)
	}
	if !lockTaken(t, filepath.Join(tr.runsDir(recProject), rec.ID+global.RunLockSuffix)) {
		t.Error("the dispatch's lock is not held while it runs")
	}

	// A live dispatch does not count as a run in progress.
	addTask(t, tr, "", false)
	runRes, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject, Path: "main"}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if strings.Contains(runRes.Message, "already in progress") {
		t.Errorf("Run refused while only a dispatch was live: %s", runRes.Message)
	}

	close(d.release)
	tr.Wait()
	wantNoRunFiles(t, tr)
}

// TestRunRecord_OtherRunnerRefused: a second runner on the same directory
// (as another process would be) cannot start a run on a project that has a
// live run, but can dispatch; once the run ends it can run.
func TestRunRecord_OtherRunnerRefused(t *testing.T) {
	dir := t.TempDir()
	d := newStageDispatcher(global.RunStageWorker)
	alice := newRecordRunner(t, dir, d, "")
	addTask(t, alice, "", false)
	if _, err := alice.Run(context.Background(), &global.RunRequest{Project: recProject}, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitReached(t, d, global.RunStageWorker)

	bob := newRecordRunner(t, dir, &stageDispatcher{}, "")
	res, err := bob.Run(context.Background(), &global.RunRequest{Project: recProject}, nil)
	if err != nil {
		t.Fatalf("second runner's Run: %v", err)
	}
	if want := "a run is already in progress for project: " + recProject; res.Message != want {
		t.Errorf("second runner's Run: message %q, want %q", res.Message, want)
	}
	if _, busy := bob.runningProjects.Load(recProject); busy {
		t.Error("refused run left the project marked running")
	}
	if _, err := bob.RunDispatch(context.Background(), &DispatchRequest{Project: recProject, Prompt: "Do the work."}, nil); err != nil {
		t.Errorf("second runner's dispatch: %v", err)
	}
	bob.Wait()

	close(d.release)
	alice.Wait()
	wantNoRunFiles(t, alice)

	addTask(t, bob, "", false)
	res, err = bob.Run(context.Background(), &global.RunRequest{Project: recProject}, nil)
	if err != nil {
		t.Fatalf("Run after the first ended: %v", err)
	}
	if res.TasksFound != 1 {
		t.Errorf("Run after the first ended: %+v", res)
	}
	bob.Wait()
	wantNoRunFiles(t, bob)
}

// TestRunRecord_DeadRecordDoesNotBlock: a record whose lock nobody holds is
// an interrupted run and does not stop a new run.
func TestRunRecord_DeadRecordDoesNotBlock(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), &stageDispatcher{}, "")
	addTask(t, tr, "", false)

	dead := RunRecord{ID: "dead-run", Kind: global.RunKindRun, Project: recProject, State: global.RunStateRunning, TaskSets: []string{"main"}}
	data, _ := json.Marshal(dead)
	dir := tr.runsDir(recProject)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, dead.ID+global.RunRecordSuffix), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, dead.ID+global.RunLockSuffix), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	runs, err := tr.scanRunRecords(recProject)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(runs) != 1 || runs[0].Live || runs[0].Record.ID != dead.ID {
		t.Fatalf("scan = %+v, want the dead run only", runs)
	}

	res, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.TasksFound != 1 {
		t.Errorf("Run refused or found nothing: %+v", res)
	}
	tr.Wait()
}
