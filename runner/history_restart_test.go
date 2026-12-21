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

// readHistory returns the history in a task's result file.
func readHistory(t *testing.T, tr *testRunner, project, uuid string) []global.Message {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(tr.tasks.GetResultsDir(project), uuid+".json"))
	if err != nil {
		t.Fatalf("read result: %v", err)
	}
	var res global.TaskResult
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	return res.History
}

func countPrompts(history []global.Message, role string) int {
	n := 0
	for _, m := range history {
		if m.Role == role && m.Type == "prompt" {
			n++
		}
	}
	return n
}

// TestHistory_FileWinsOverStaleMemory: process A does the work, process B
// later runs QA, then A takes the task up again. A's memory of the task is
// stale; the result file, which holds B's entries, must win, so B's entries
// are still there after A writes.
func TestHistory_FileWinsOverStaleMemory(t *testing.T) {
	first := &qaErrorDispatcher{}
	alice := newScriptedRunner(t, &first.scriptedDispatcher)
	alice.llm = first
	baseDir := filepath.Dir(alice.config.ProjectsDir())

	task, err := alice.tasks.CreateTask("kp", "main", "Task", "",
		&global.WorkExecution{Prompt: "Do the work."}, &global.QAExecution{Enabled: true, Prompt: "Review the work."})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	backToQA := func() {
		t.Helper()
		if _, err := alice.tasks.UpdateTask("kp", task.UUID, map[string]interface{}{
			"work": map[string]interface{}{"status": global.ExecutionStatusWaiting},
			"qa":   map[string]interface{}{"status": global.ExecutionStatusWaiting, "invocations": 0},
		}); err != nil {
			t.Fatalf("reset task: %v", err)
		}
	}
	run := func(tr *testRunner) {
		t.Helper()
		if _, err := tr.Run(context.Background(), &global.RunRequest{Project: "kp"}, nil); err != nil {
			t.Fatalf("Run: %v", err)
		}
		tr.Wait()
	}

	run(alice) // worker done, QA call fails
	backToQA()

	bob := setupTestRunnerInDir(t, baseDir)
	bob.llm = &scriptedDispatcher{}
	bob.SetHostDispatched(true)
	run(bob) // QA passes
	afterBob := readHistory(t, bob, "kp", task.UUID)
	if countPrompts(afterBob, "qa") != 1 {
		t.Fatalf("after Bob's QA the history has %d QA prompt(s), want 1", countPrompts(afterBob, "qa"))
	}
	backToQA()

	alice.llm = &scriptedDispatcher{}
	run(alice) // QA again, in the process with stale memory
	final := readHistory(t, alice, "kp", task.UUID)
	if len(final) < len(afterBob) {
		t.Fatalf("history shrank from %d to %d message(s)", len(afterBob), len(final))
	}
	for i := range afterBob {
		if final[i].Role != afterBob[i].Role || final[i].Type != afterBob[i].Type || !final[i].Timestamp.Equal(afterBob[i].Timestamp) {
			t.Errorf("history[%d] = %s %s at %v, want Bob's file entry %s %s at %v", i,
				final[i].Role, final[i].Type, final[i].Timestamp, afterBob[i].Role, afterBob[i].Type, afterBob[i].Timestamp)
		}
	}
	if got := countPrompts(final, "qa"); got != 2 {
		t.Errorf("final history has %d QA prompt(s), want 2 (Bob's and Alice's second)", got)
	}
	if got := countPrompts(final, "worker"); got != 1 {
		t.Errorf("final history has %d worker prompt(s), want 1", got)
	}
}

// TestHistory_ResetStartsAfresh: a task set reset that deletes the results,
// followed by a new run in the same process, starts a new history: the
// earlier execution's entries are not carried into the new result file.
func TestHistory_ResetStartsAfresh(t *testing.T) {
	tr := newScriptedRunner(t, &scriptedDispatcher{})
	task, err := tr.tasks.CreateTask("kp", "main", "Task", "",
		&global.WorkExecution{Prompt: "Do the work."}, &global.QAExecution{Enabled: true, Prompt: "Review the work."})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	for i := 0; i < 2; i++ {
		if i > 0 {
			if _, _, err := tr.tasks.ResetTaskSet("kp", "main", "all", true); err != nil {
				t.Fatalf("reset: %v", err)
			}
		}
		if _, err := tr.Run(context.Background(), &global.RunRequest{Project: "kp"}, nil); err != nil {
			t.Fatalf("Run: %v", err)
		}
		tr.Wait()
	}

	history := readHistory(t, tr, "kp", task.UUID)
	if w, q := countPrompts(history, "worker"), countPrompts(history, "qa"); w != 1 || q != 1 {
		t.Errorf("history after reset and re-run has %d worker and %d QA prompt(s), want 1 and 1", w, q)
	}
}
