//go:build unix

/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package tasks

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.bison9.com/maestro/global"
)

// TestResetTaskSet_RemovesResultTempFiles: a reset that deletes results also
// removes temporary files a crash left beside a task's result, but not one a
// live writer may still be writing.
func TestResetTaskSet_RemovesResultTempFiles(t *testing.T) {
	svc, _ := newDeleteTestService(t)
	if _, err := svc.CreateTaskSet("alice", "review", "Review", "", nil, false, global.Limits{}, true, ""); err != nil {
		t.Fatal(err)
	}
	task, err := svc.CreateTask("alice", "review", "Task", "", &global.WorkExecution{Prompt: "Do it."}, nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := svc.GetResultsDir("alice")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := []string{task.UUID + ".json", task.UUID + ".json.tmp", task.UUID + ".json.123.tmp", "other.json.123.tmp", task.UUID + ".json.456.tmp"}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-time.Hour)
	for _, f := range files[:4] {
		_ = os.Chtimes(filepath.Join(dir, f), old, old)
	}
	if _, _, err := svc.ResetTaskSet("alice", "review", "all", true); err != nil {
		t.Fatal(err)
	}
	// The fresh one may be a live writer's.
	for f, want := range map[string]bool{files[0]: false, files[1]: false, files[2]: false, files[3]: true, files[4]: true} {
		if _, err := os.Stat(filepath.Join(dir, f)); (err == nil) != want {
			t.Errorf("%s present = %t, want %t", f, err == nil, want)
		}
	}
}
