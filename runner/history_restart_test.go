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

	"go.bison9.com/maestro/global"
	"go.bison9.com/maestro/llm"
)

// qaErrorDispatcher answers worker prompts with "ok" and fails every QA call,
// so the first process stops with the worker result on disk and QA unfinished.
type qaErrorDispatcher struct{ scriptedDispatcher }

func (d *qaErrorDispatcher) Dispatch(ctx context.Context, req *llm.DispatchRequest) (*llm.DispatchResult, error) {
	if strings.Contains(req.Prompt, "=== WORK RESULT TO REVIEW ===") {
		return nil, errors.New("connection lost")
	}
	return d.scriptedDispatcher.Dispatch(ctx, req)
}

// TestHistory_KeptWhenQAResumesInNewProcess: a task whose worker finished in
// one process and whose QA and revision run in a later one must keep the
// worker's prompt and response in the result file's history.
func TestHistory_KeptWhenQAResumesInNewProcess(t *testing.T) {
	first := &qaErrorDispatcher{}
	tr := newScriptedRunner(t, &first.scriptedDispatcher)
	tr.llm = first
	baseDir := filepath.Dir(tr.config.ProjectsDir())

	work := &global.WorkExecution{Prompt: "Do the work."}
	qa := &global.QAExecution{Enabled: true, Prompt: "Review the work."}
	task, err := tr.tasks.CreateTask("kp", "main", "Task", "", work, qa)
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, err := tr.Run(context.Background(), &global.RunRequest{Project: "kp"}, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	tr.Wait()

	// The first process stopped in QA: put the task back where an
	// interruption leaves it, worker result kept and QA not done.
	if _, err := tr.tasks.UpdateTask("kp", task.UUID, map[string]interface{}{
		"work": map[string]interface{}{"status": global.ExecutionStatusWaiting},
		"qa":   map[string]interface{}{"status": global.ExecutionStatusWaiting, "invocations": 0},
	}); err != nil {
		t.Fatalf("reset task: %v", err)
	}

	// A new process: a fresh runner on the same directory. QA fails once,
	// so both the QA writer and the revision writer rewrite the result file.
	second := &scriptedDispatcher{qaVerdicts: []string{"fail", "pass"}}
	tr2 := setupTestRunnerInDir(t, baseDir)
	tr2.llm = second
	tr2.SetHostDispatched(true)
	if _, err := tr2.Run(context.Background(), &global.RunRequest{Project: "kp"}, nil); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	tr2.Wait()

	if got := len(second.sent()); got != 3 {
		t.Fatalf("second process dispatched %d prompts, want 3 (QA, revision, QA)", got)
	}

	data, err := os.ReadFile(filepath.Join(tr2.tasks.GetResultsDir("kp"), task.UUID+".json"))
	if err != nil {
		t.Fatalf("read result: %v", err)
	}
	var res global.TaskResult
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if len(res.History) < 2 {
		t.Fatalf("history has %d message(s), want the first process's worker prompt and response first", len(res.History))
	}
	prompt, response := res.History[0], res.History[1]
	if prompt.Role != "worker" || prompt.Type != "prompt" || prompt.Invocation != 1 || !strings.Contains(prompt.Content, "Do the work.") {
		t.Errorf("history[0] = %+v, want the first worker prompt", prompt)
	}
	if response.Role != "worker" || response.Type != "response" || response.Invocation != 1 || response.Stdout != "ok" {
		t.Errorf("history[1] = %+v, want the first worker response", response)
	}
	var qaPrompts, revisions int
	for _, m := range res.History {
		if m.Role == "qa" && m.Type == "prompt" {
			qaPrompts++
		}
		if m.Role == "worker" && m.Type == "prompt" && strings.Contains(m.Content, "=== QA FEEDBACK ===") {
			revisions++
		}
	}
	if qaPrompts != 2 || revisions != 1 {
		t.Errorf("history has %d QA prompt(s) and %d revision prompt(s), want 2 and 1", qaPrompts, revisions)
	}
}
