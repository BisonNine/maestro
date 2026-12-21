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

// TestRun_TypeFilterEveryRound: a run started with a type executes only tasks
// of that type, in every round: a waiting task of another type in the same
// task set is not picked up when the run's own task retries in round 2.
func TestRun_TypeFilterEveryRound(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		name := "sequential"
		if parallel {
			name = "parallel"
		}
		t.Run(name, func(t *testing.T) {
			// Workers always fail, so the typed task is retried in later rounds.
			d := newStageDispatcher("")
			d.failWorker = true
			tr := newRecordRunner(t, t.TempDir(), d, `"max_rounds": 10,`)
			alpha := addTask(t, tr, "alpha", false)
			beta := addTask(t, tr, "beta", false)

			req := &global.RunRequest{Project: recProject, Type: "alpha", Parallel: &parallel}
			if _, err := tr.Run(context.Background(), req, nil); err != nil {
				t.Fatalf("Run: %v", err)
			}
			tr.Wait()

			if got := getTaskIn(t, tr, alpha.UUID); got.Work.Invocations < 2 {
				t.Fatalf("alpha task ran %d time(s), want at least 2 (a second round)", got.Work.Invocations)
			}
			got := getTaskIn(t, tr, beta.UUID)
			if got.Work.Invocations != 0 || got.Work.Status != global.ExecutionStatusWaiting {
				t.Errorf("beta task: %s after %d invocation(s), want waiting and never run by an alpha run",
					got.Work.Status, got.Work.Invocations)
			}
		})
	}
}
