/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package runner

import (
	"context"
	"testing"

	"go.bison9.com/maestro/global"
)

// TestRun_LimitsPerTaskSet: a run covering two task sets applies each set's
// own limits to its tasks, not the first set's to all.
func TestRun_LimitsPerTaskSet(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		name := "sequential"
		if parallel {
			name = "parallel"
		}
		t.Run(name, func(t *testing.T) {
			// Workers always fail, so each task uses exactly its max_worker.
			d := newStageDispatcher("")
			tr := newRecordRunner(t, t.TempDir(), d, `"max_rounds": 10,`)
			sets := []struct {
				path     string
				limits   global.Limits
				wantWork int
			}{
				{path: "a", limits: global.Limits{MaxWorker: 1, MaxQA: 1}, wantWork: 1},
				{path: "b", limits: global.Limits{MaxWorker: 3, MaxQA: 1}, wantWork: 3},
			}
			uuids := map[string]string{}
			for _, s := range sets {
				if _, err := tr.tasks.CreateTaskSet(recProject, s.path, s.path, "", nil, parallel, s.limits, true, ""); err != nil {
					t.Fatalf("create task set %s: %v", s.path, err)
				}
				task, err := tr.tasks.CreateTask(recProject, s.path, "Task", "", &global.WorkExecution{Prompt: "Do the work."}, nil)
				if err != nil {
					t.Fatalf("create task: %v", err)
				}
				uuids[s.path] = task.UUID
			}
			d.failWorker = true

			if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject, Parallel: &parallel}, nil); err != nil {
				t.Fatalf("Run: %v", err)
			}
			tr.Wait()

			wantLogLines(t, tr, "Run started: 2 eligible tasks, LLM call budget: 4 (limits per task set: a worker=1 qa=1, b worker=3 qa=1)")
			for _, s := range sets {
				task := getTaskIn(t, tr, uuids[s.path])
				if task.Work.Invocations != s.wantWork || task.Work.Status != global.ExecutionStatusFailed {
					t.Errorf("set %s (max_worker %d): work %s after %d invocation(s), want failed after %d",
						s.path, s.limits.MaxWorker, task.Work.Status, task.Work.Invocations, s.wantWork)
				}
			}
		})
	}
}

// TestRun_QALimitPerTaskSet: max_qa is also taken from each task's own set.
func TestRun_QALimitPerTaskSet(t *testing.T) {
	d := newStageDispatcher("")
	d.qaVerdicts = []string{"fail", "fail", "fail", "fail", "fail", "fail"}
	tr := newRecordRunner(t, t.TempDir(), d, "")
	limits := map[string]global.Limits{
		"a": {MaxWorker: 5, MaxQA: 1},
		"b": {MaxWorker: 5, MaxQA: 3},
	}
	uuids := map[string]string{}
	for _, path := range []string{"a", "b"} {
		if _, err := tr.tasks.CreateTaskSet(recProject, path, path, "", nil, false, limits[path], true, ""); err != nil {
			t.Fatalf("create task set %s: %v", path, err)
		}
		task, err := tr.tasks.CreateTask(recProject, path, "Task", "", &global.WorkExecution{Prompt: "Do the work."},
			&global.QAExecution{Enabled: true, Prompt: "Check the work."})
		if err != nil {
			t.Fatalf("create task: %v", err)
		}
		uuids[path] = task.UUID
	}
	if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	tr.Wait()
	for path, want := range map[string]int{"a": 1, "b": 3} {
		task := getTaskIn(t, tr, uuids[path])
		if task.QA.Invocations != want {
			t.Errorf("set %s (max_qa %d): %d QA invocation(s), want %d", path, limits[path].MaxQA, task.QA.Invocations, want)
		}
	}
}
