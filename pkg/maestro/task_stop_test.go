/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package maestro

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"go.bison9.com/agent/toolspec"

	"go.bison9.com/maestro/config"
	"go.bison9.com/maestro/global"
	"go.bison9.com/maestro/llm"
	"go.bison9.com/maestro/runner"
)

// heldDispatcher holds every call until its context is cancelled.
type heldDispatcher struct{ out chan struct{} }

func (d heldDispatcher) Dispatch(ctx context.Context, _ *llm.DispatchRequest) (*llm.DispatchResult, error) {
	d.out <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}
func (heldDispatcher) GetLLM(id string) *config.LLM        { return &config.LLM{ID: id} }
func (heldDispatcher) GetExecInfo(string) *llm.LLMExecInfo { return &llm.LLMExecInfo{} }
func (heldDispatcher) TestLLM(string) (bool, error)        { return true, nil }

func toolByName(t *testing.T, defs []toolspec.ToolDefinition, name string) toolspec.ToolDefinition {
	t.Helper()
	for _, def := range defs {
		if def.Name == name {
			return def
		}
	}
	t.Fatalf("no tool %s", name)
	return toolspec.ToolDefinition{}
}

// TestTaskStop_Tool: task_stop refuses arguments it does not take and values
// of the wrong type, says so when nothing runs, and stops a dispatch, whose
// notification then says it was stopped.
func TestTaskStop_Tool(t *testing.T) {
	d := heldDispatcher{out: make(chan struct{}, 1)}
	p := &Provider{}
	defs := p.RegisterTools(toolspec.Deps{Cfg: newPreparedConfig(t), Host: HostDeps{Dispatcher: d}})
	if _, err := p.projects.Create("sp", "Stop", "", "", "", "none"); err != nil {
		t.Fatalf("create project: %v", err)
	}
	stop := toolByName(t, defs, global.ToolTaskStop)
	call := func(args map[string]any) (*toolspec.Result, error) {
		return stop.Handler(&toolspec.ToolCall{Ctx: context.Background(), Args: args})
	}

	refused := []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"project": "sp", "taskset": "main"}, "unknown argument: taskset (task_stop takes project, path, and force)"},
		{map[string]any{"project": "sp", "force": "yes"}, "force must be true or false"},
		{map[string]any{"project": "nope"}, "failed to stop: project not found: nope"},
	}
	for _, tt := range refused {
		res, err := call(tt.args)
		if err != nil || !res.IsError || res.ForLLM != tt.want {
			t.Errorf("task_stop %v = %+v, %v; want error %q", tt.args, res, err, tt.want)
		}
	}
	if _, err := call(map[string]any{}); err == nil || err.Error() != "project is required" {
		t.Errorf("task_stop without project: %v", err)
	}

	res, err := call(map[string]any{"project": "sp"})
	if err != nil || res.IsError || !strings.Contains(res.ForLLM, `"message":"Nothing is running in project sp."`) {
		t.Fatalf("task_stop with nothing running = %+v, %v", res, err)
	}

	var notified []*toolspec.Result
	dispatch := toolByName(t, defs, global.ToolTaskDispatch)
	res, err = dispatch.Handler(&toolspec.ToolCall{Ctx: context.Background(), Args: map[string]any{"project": "sp", "prompt": "Do it.", "path": "job"},
		Notify: func(r *toolspec.Result) { notified = append(notified, r) }})
	if err != nil || res.IsError {
		t.Fatalf("task_dispatch = %+v, %v", res, err)
	}
	<-d.out

	res, err = call(map[string]any{"project": "sp", "path": "job", "force": true})
	if err != nil || res.IsError {
		t.Fatalf("task_stop = %+v, %v", res, err)
	}
	var got runner.StopResult
	if err := json.Unmarshal([]byte(res.ForLLM), &got); err != nil {
		t.Fatalf("task_stop result %q: %v", res.ForLLM, err)
	}
	if len(got.Runs) != 1 || got.Runs[0].State != global.StopStateStopping || got.Runs[0].Kind != global.RunKindDispatch ||
		got.Runs[0].Path != "job" || got.Runs[0].InFlight != 1 || !got.Force {
		t.Errorf("task_stop result = %+v", got)
	}
	p.runner.Wait()
	want := "[TASK NOTIFICATION] Maestro taskset 'job' in project 'sp' was stopped by task_stop — event: stopped (0 done, 0 failed of 1 task(s)). " +
		"Unfinished tasks are still waiting; call task_run with project=\"sp\" and path=\"job\" to continue.\n"
	if len(notified) != 1 || !strings.HasPrefix(notified[0].ForLLM, want) || notified[0].IsError {
		t.Errorf("notifications = %+v, want one starting %q", notified, want)
	}
}
