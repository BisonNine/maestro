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

	"go.bison9.com/maestro/global"
)

// TestResetTaskSet_RemovesResultTempFiles: a reset that deletes results also
// removes temporary files a crash left beside a task's result.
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
	files := []string{task.UUID + ".json", task.UUID + ".json.tmp", task.UUID + ".json.123.tmp", "other.json.123.tmp"}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := svc.ResetTaskSet("alice", "review", "all", true); err != nil {
		t.Fatal(err)
	}
	for f, want := range map[string]bool{files[0]: false, files[1]: false, files[2]: false, files[3]: true} {
		if _, err := os.Stat(filepath.Join(dir, f)); (err == nil) != want {
			t.Errorf("%s present = %t, want %t", f, err == nil, want)
		}
	}
}
