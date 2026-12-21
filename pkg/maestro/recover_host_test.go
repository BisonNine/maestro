/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package maestro

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.bison9.com/agent/toolspec"

	"go.bison9.com/maestro/global"
	"go.bison9.com/maestro/runner"
)

// TestNotificationResult_Interrupted: a run given up after restarts tells the
// user and the model so, with the reason and how to continue.
func TestNotificationResult_Interrupted(t *testing.T) {
	res := notificationResult(&runner.CallbackPayload{
		Event: "interrupted", Project: "p", Path: "x", RunID: "r1", Resumes: 3,
		ErrorCode: "run_interrupted", ErrorMessage: "gave up after 3 interrupted resumes",
		Tasks: []runner.CallbackTask{
			{ID: 1, Title: "A", Status: "done", RetrievalInstruction: "get 1"},
			{ID: 2, Title: "B", Status: "waiting", RetrievalInstruction: "get 2"},
		},
	})
	wantUser := "━━━ TASK NOTIFICATION ━━━\nMaestro taskset 'x' (project 'p') was interrupted by a restart and not resumed: gave up after 3 interrupted resumes. 1 done, 0 failed of 2 task(s).\n━━━"
	if res.ForUser != wantUser {
		t.Errorf("ForUser =\n%s\nwant\n%s", res.ForUser, wantUser)
	}
	wantLLM := "[TASK NOTIFICATION] Maestro taskset 'x' in project 'p' was interrupted by a restart and not resumed — event: interrupted (1 done, 0 failed of 2 task(s)). Reason: gave up after 3 interrupted resumes. Unfinished tasks are still waiting; call task_run with project=\"p\" and path=\"x\" to continue.\n" +
		"- task 1 'A': done. get 1\n- task 2 'B': waiting. get 2\n"
	if res.ForLLM != wantLLM {
		t.Errorf("ForLLM =\n%s\nwant\n%s", res.ForLLM, wantLLM)
	}
	if !res.IsError {
		t.Error("an interrupted run is not an error notification")
	}
}

// TestNotificationResult_Resumed: a run that finished after being resumed
// says how often; one never interrupted does not.
func TestNotificationResult_Resumed(t *testing.T) {
	tasks := []runner.CallbackTask{{ID: 1, Title: "A", Status: "done", RetrievalInstruction: "get 1"}}
	res := notificationResult(&runner.CallbackPayload{Event: "completed", Project: "p", Path: "x", Resumes: 1, Tasks: tasks})
	if !strings.Contains(res.ForUser, "completed: 1 done, 0 failed of 1 task(s). Resumed 1 time(s) after an interruption.\n") {
		t.Errorf("ForUser = %q", res.ForUser)
	}
	if !strings.HasPrefix(res.ForLLM, "[TASK NOTIFICATION] Maestro taskset 'x' in project 'p' finished — event: completed (1 done, 0 failed of 1 task(s)). Resumed 1 time(s) after an interruption.\n") {
		t.Errorf("ForLLM = %q", res.ForLLM)
	}
	plain := notificationResult(&runner.CallbackPayload{Event: "completed", Project: "p", Path: "x", Tasks: tasks})
	if strings.Contains(plain.ForUser+plain.ForLLM, "Resumed") {
		t.Errorf("a run never interrupted mentions a resume: %q", plain.ForLLM)
	}
}

// TestCompletionSink_Exported: the exported sink hands each notification over
// with what identifies it.
func TestCompletionSink_Exported(t *testing.T) {
	var got []Delivery
	sink := CompletionSink(json.RawMessage(`{"chat":"bob"}`), func(d Delivery) { got = append(got, d) })
	payload, _ := json.Marshal(runner.CallbackPayload{Event: "completed", Project: "p", Path: "x", RunID: "r1"})
	sink(payload)
	if len(got) != 1 || got[0].Project != "p" || got[0].Path != "x" || got[0].RunID != "r1" ||
		string(got[0].Target) != `{"chat":"bob"}` || got[0].Result == nil || !strings.Contains(got[0].Result.ForLLM, "taskset 'x'") {
		t.Errorf("deliveries = %+v", got)
	}
}

// TestTaskRun_HostCompletionHooks: with CompletionTarget and Deliver, task_run
// stores the target, delivers through Deliver, and keeps the run until the
// host confirms; with CompletionTarget only, it delivers through call.Notify
// as before and keeps nothing.
func TestTaskRun_HostCompletionHooks(t *testing.T) {
	for _, withDeliver := range []bool{true, false} {
		name := "notify"
		if withDeliver {
			name = "deliver"
		}
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var delivered []Delivery
			var notified []*toolspec.Result
			targetCalls := 0
			host := HostDeps{
				Dispatcher: stubDispatcher{},
				CompletionTarget: func(*toolspec.ToolCall, CompletionInfo) json.RawMessage {
					targetCalls++
					return json.RawMessage(`{"chat":"alice"}`)
				},
			}
			if withDeliver {
				host.Deliver = func(d Delivery) { mu.Lock(); delivered = append(delivered, d); mu.Unlock() }
			}
			p := &Provider{}
			p.RegisterTools(toolspec.Deps{Cfg: newPreparedConfig(t), Host: host})
			if _, err := p.projects.Create("kp", "KP", "", "", "", "none"); err != nil {
				t.Fatal(err)
			}
			if _, err := p.tasks.CreateTaskSet("kp", "main", "Main", "", nil, false, global.Limits{}, true, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := p.tasks.CreateTask("kp", "main", "Task", "", &global.WorkExecution{Prompt: "Do it."}, nil); err != nil {
				t.Fatal(err)
			}

			c := call(map[string]any{"project": "kp"})
			c.Notify = func(r *toolspec.Result) { mu.Lock(); notified = append(notified, r); mu.Unlock() }
			if res, err := p.handleTaskRun(c); err != nil || res.IsError {
				t.Fatalf("task_run: %v %+v", err, res)
			}
			p.runner.Wait()

			records := runRecordFiles(t, p)
			if targetCalls != 1 {
				t.Errorf("CompletionTarget called %d times, want 1", targetCalls)
			}
			if !withDeliver {
				if len(notified) != 1 || len(delivered) != 0 || len(records) != 0 {
					t.Errorf("notified %d, delivered %d, records %v; want 1, 0, none", len(notified), len(delivered), records)
				}
				return
			}
			if len(delivered) != 1 || len(notified) != 0 {
				t.Fatalf("delivered %d, notified %d; want 1, 0", len(delivered), len(notified))
			}
			d := delivered[0]
			if d.Project != "kp" || d.Path != "main" || d.RunID == "" || string(d.Target) != `{"chat":"alice"}` {
				t.Errorf("delivery = %+v", d)
			}
			if len(records) != 1 {
				t.Fatalf("records before confirmation: %v, want the run's", records)
			}
			var rec runner.RunRecord
			data, _ := os.ReadFile(records[0])
			_ = json.Unmarshal(data, &rec)
			if string(rec.Target) == "" || !rec.ConfirmDelivery {
				t.Errorf("record: target %s, confirm %t", rec.Target, rec.ConfirmDelivery)
			}
			p.runner.Delivered(d.Project, d.RunID, d.Path)
			if left := runRecordFiles(t, p); len(left) != 0 {
				t.Errorf("records after confirmation: %v", left)
			}
		})
	}
}

// TestCompletionTarget_NamesTheRun: CompletionTarget is told the run's
// project, id and kind before the run starts; the record has that id, and
// the delivery carries it, for task_run and task_dispatch. An unknown project
// is refused before the host is asked.
func TestCompletionTarget_NamesTheRun(t *testing.T) {
	tests := []struct {
		tool string
		kind string
		args map[string]any
		path string
	}{
		{global.ToolTaskRun, global.RunKindRun, map[string]any{"project": "kp"}, "main"},
		{global.ToolTaskDispatch, global.RunKindDispatch, map[string]any{"project": "kp", "path": "d1", "prompt": "Do it."}, "d1"},
	}
	for _, tt := range tests {
		t.Run(tt.tool, func(t *testing.T) {
			var mu sync.Mutex
			var infos []CompletionInfo
			var delivered []Delivery
			p := &Provider{}
			p.RegisterTools(toolspec.Deps{Cfg: newPreparedConfig(t), Host: HostDeps{
				Dispatcher: stubDispatcher{},
				CompletionTarget: func(_ *toolspec.ToolCall, run CompletionInfo) json.RawMessage {
					infos = append(infos, run)
					return json.RawMessage(`{"chat":"alice"}`)
				},
				Deliver: func(d Delivery) { mu.Lock(); delivered = append(delivered, d); mu.Unlock() },
			}})
			if _, err := p.projects.Create("kp", "KP", "", "", "", "none"); err != nil {
				t.Fatal(err)
			}
			if _, err := p.tasks.CreateTaskSet("kp", "main", "Main", "", nil, false, global.Limits{}, true, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := p.tasks.CreateTask("kp", "main", "Task", "", &global.WorkExecution{Prompt: "Do it."}, nil); err != nil {
				t.Fatal(err)
			}

			handle := p.handleTaskRun
			if tt.tool == global.ToolTaskDispatch {
				handle = p.handleTaskDispatch
			}
			missing := map[string]any{}
			for k, v := range tt.args {
				missing[k] = v
			}
			missing["project"] = "nobody"
			if res, err := handle(call(missing)); err != nil || !res.IsError || !strings.Contains(res.ForLLM, "project not found: nobody") {
				t.Errorf("unknown project: %v %+v", err, res)
			}
			if len(infos) != 0 {
				t.Fatalf("CompletionTarget asked about an unknown project: %+v", infos)
			}

			if res, err := handle(call(tt.args)); err != nil || res.IsError {
				t.Fatalf("%s: %v %+v", tt.tool, err, res)
			}
			p.runner.Wait()

			if len(infos) != 1 {
				t.Fatalf("CompletionTarget called %d times, want 1", len(infos))
			}
			info := infos[0]
			if info.Project != "kp" || info.Kind != tt.kind || info.RunID == "" {
				t.Errorf("CompletionInfo = %+v, want project kp, kind %s and a run id", info, tt.kind)
			}
			records := runRecordFiles(t, p)
			if len(records) != 1 || filepath.Base(records[0]) != info.RunID+global.RunRecordSuffix {
				t.Errorf("records = %v, want the one of run %s", records, info.RunID)
			}
			if len(delivered) != 1 || delivered[0].RunID != info.RunID || delivered[0].Project != info.Project || delivered[0].Path != tt.path {
				t.Fatalf("deliveries = %+v, want one for run %s of %s", delivered, info.RunID, info.Project)
			}
			p.runner.Delivered(delivered[0].Project, delivered[0].RunID, delivered[0].Path)
			if left := runRecordFiles(t, p); len(left) != 0 {
				t.Errorf("records after confirmation: %v", left)
			}
		})
	}
}

func runRecordFiles(t *testing.T, p *Provider) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(p.config.ProjectsDir(), "kp", global.RunsDir, "*"+global.RunRecordSuffix))
	if err != nil {
		t.Fatal(err)
	}
	return matches
}
