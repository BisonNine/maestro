/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package maestro

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"go.bison9.com/agent/toolspec"

	"go.bison9.com/maestro/global"
	"go.bison9.com/maestro/runner"
)

// Delivery is one completion notification of a run, for the host to deliver
// (HostDeps.Deliver). Once it is stored, the host confirms it with
// Runner.Delivered(Project, RunID, Path).
type Delivery struct {
	Project string           // the run's project
	RunID   string           // the run's id
	Path    string           // the task set the notification reports on
	Target  json.RawMessage  // the run's target (HostDeps.CompletionTarget)
	Result  *toolspec.Result // the notification
}

// CompletionInfo names the run HostDeps.CompletionTarget is asked about.
type CompletionInfo struct {
	// Project is the project's name as its directory is named, which is how
	// Maestro names it in the run's record, RunInfo and Delivery; it differs
	// from the tool call's project argument only on a filesystem that ignores
	// letter case.
	Project string
	// RunID is the id the run's record will have: RunInfo.ID after a
	// restart, and Delivery.RunID.
	RunID string
	// Kind is global.RunKindRun (task_run) or global.RunKindDispatch
	// (task_dispatch), as RunInfo.Kind.
	Kind string
}

// CompletionSink returns a runner.CompletionSink that renders each completion
// payload as a notification, as task_run and task_dispatch do, and hands it to
// deliver with what identifies it. target is the run's target: what
// HostDeps.CompletionTarget returned, or RunInfo.Target after a restart.
func CompletionSink(target json.RawMessage, deliver func(Delivery)) runner.CompletionSink {
	return func(payload []byte) {
		var cp runner.CallbackPayload
		if err := json.Unmarshal(payload, &cp); err != nil {
			deliver(Delivery{Target: target, Result: unparsableCompletion()})
			return
		}
		deliver(Delivery{Project: cp.Project, RunID: cp.RunID, Path: cp.Path, Target: target, Result: notificationResult(&cp)})
	}
}

// completionFor returns what task_run and task_dispatch hand the runner for a
// call starting run: the run's target, the completion sink, and whether the
// host confirms deliveries (HostDeps.Deliver).
func (p *Provider) completionFor(call *toolspec.ToolCall, run CompletionInfo) (target json.RawMessage, sink runner.CompletionSink, confirm bool) {
	if p.completionTarget != nil {
		target = p.completionTarget(call, run)
	}
	if p.deliver != nil && target != nil {
		return target, CompletionSink(target, p.deliver), true
	}
	return target, completionSink(call), false
}

// completionSink adapts a per-call Notify hook into a runner.CompletionSink.
// When a taskset run finishes, the runner emits a JSON CallbackPayload; this
// parses it and delivers an agent-facing notification through the host's async
// Notify path — the same mechanism a host uses for a local sub-agent spawn.
// Returns nil when the host provides no async delivery (e.g. standalone
// Maestro), so the runner skips the callback entirely.
func completionSink(call *toolspec.ToolCall) runner.CompletionSink {
	if call == nil || call.Notify == nil {
		return nil
	}
	notify := call.Notify
	return func(payload []byte) {
		var cp runner.CallbackPayload
		if err := json.Unmarshal(payload, &cp); err != nil {
			notify(unparsableCompletion())
			return
		}
		notify(notificationResult(&cp))
	}
}

func unparsableCompletion() *toolspec.Result {
	return &toolspec.Result{
		ForLLM: "[TASK NOTIFICATION] A Maestro task run finished, but its completion payload could not be parsed.",
	}
}

// notificationResult renders a CallbackPayload as a host notification: a
// delimited block for the user and a machine-parseable summary (with per-task
// retrieval instructions) for the model.
func notificationResult(cp *runner.CallbackPayload) *toolspec.Result {
	stopped := cp.Event == "stopped" // by task_stop: asked for, not a failure
	failed := cp.Event != "completed" && !stopped
	interrupted := cp.Event == "interrupted"

	// Explicit done/failed/total counts so a partial-failure run is unmistakable
	// at a glance, without scanning every task line. "done" covers terminal
	// success (including "done (QA failed)"); any other non-done terminal status
	// (e.g. "escalate") is neither done nor failed, so the total keeps the picture
	// complete.
	total := len(cp.Tasks)
	done, failedCount := 0, 0
	for _, t := range cp.Tasks {
		switch {
		case strings.HasPrefix(t.Status, "done"):
			done++
		case t.Status == "failed":
			failedCount++
		}
	}
	counts := fmt.Sprintf("%d done, %d failed of %d task(s)", done, failedCount, total)
	resumed := ""
	if cp.Resumes > 0 && !interrupted {
		resumed = fmt.Sprintf(" Resumed %d time(s) after an interruption.", cp.Resumes)
	}

	var u strings.Builder
	u.WriteString("━━━ TASK NOTIFICATION ━━━\n")
	switch {
	case stopped:
		fmt.Fprintf(&u, "Maestro taskset '%s' (project '%s') was stopped by task_stop: %s. Unfinished tasks are waiting.\n", cp.Path, cp.Project, counts)
	case interrupted:
		fmt.Fprintf(&u, "Maestro taskset '%s' (project '%s') was interrupted by a restart and not resumed: %s. %s.\n", cp.Path, cp.Project, cp.ErrorMessage, counts)
	case failed:
		fmt.Fprintf(&u, "Maestro taskset '%s' (project '%s') finished with failures: %s.%s\n", cp.Path, cp.Project, counts, resumed)
		if cp.ErrorMessage != "" {
			fmt.Fprintf(&u, "Error: %s\n", cp.ErrorMessage)
		}
	default:
		fmt.Fprintf(&u, "Maestro taskset '%s' (project '%s') completed: %s.%s\n", cp.Path, cp.Project, counts, resumed)
	}
	u.WriteString("━━━")

	var l strings.Builder
	if stopped {
		fmt.Fprintf(&l, "[TASK NOTIFICATION] Maestro taskset '%s' in project '%s' was stopped by task_stop — event: %s (%s). Unfinished tasks are still waiting; call task_run with project=\"%s\" and path=\"%s\" to continue.\n",
			cp.Path, cp.Project, cp.Event, counts, cp.Project, cp.Path)
	} else if interrupted {
		fmt.Fprintf(&l, "[TASK NOTIFICATION] Maestro taskset '%s' in project '%s' was interrupted by a restart and not resumed — event: %s (%s). Reason: %s. Unfinished tasks are still waiting; call task_run with project=\"%s\" and path=\"%s\" to continue.\n",
			cp.Path, cp.Project, cp.Event, counts, cp.ErrorMessage, cp.Project, cp.Path)
	} else {
		fmt.Fprintf(&l, "[TASK NOTIFICATION] Maestro taskset '%s' in project '%s' finished — event: %s (%s).%s\n",
			cp.Path, cp.Project, cp.Event, counts, resumed)
		if failed && cp.ErrorMessage != "" {
			fmt.Fprintf(&l, "Failure: %s (%s)\n", cp.ErrorMessage, cp.ErrorCode)
		}
	}
	// A task's error can quote a worker command's output, so the model reads
	// it as an untrusted block after the task's line.
	for _, t := range cp.Tasks {
		fmt.Fprintf(&l, "- task %d '%s': %s. %s\n", t.ID, t.Title, t.Status, t.RetrievalInstruction)
		if t.Error != "" {
			l.WriteString(global.WrapUntrusted(global.SourceTaskError, t.Error))
			l.WriteString("\n")
		}
	}

	return &toolspec.Result{
		ForLLM:  l.String(),
		ForUser: u.String(),
		IsError: failed,
	}
}

// newCompletionInfo names a new run of kind in project, for completionFor and
// the run's request: the project as its directory is named, and a fresh run
// id. It fails if the project does not exist.
func (p *Provider) newCompletionInfo(project, kind string) (CompletionInfo, error) {
	name, err := p.runner.ProjectName(project)
	if err != nil {
		return CompletionInfo{}, err
	}
	return CompletionInfo{Project: name, RunID: uuid.New().String(), Kind: kind}, nil
}
