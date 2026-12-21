/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.bison9.com/maestro/global"
)

// TestRunRecord_ProjectRenameDeleteRefusedWhileLive: a project cannot be
// renamed or deleted while a run or a dispatch in it is live, from this
// runner or another; once it has ended, it can, and no trace is left under
// the old name.
func TestRunRecord_ProjectRenameDeleteRefusedWhileLive(t *testing.T) {
	for _, kind := range []string{global.RunKindRun, global.RunKindDispatch} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			d := newStageDispatcher(global.RunStageWorker)
			alice := newRecordRunner(t, dir, d, "")
			if kind == global.RunKindRun {
				addTask(t, alice, "", false)
				if _, err := alice.Run(context.Background(), &global.RunRequest{Project: recProject}, nil); err != nil {
					t.Fatalf("Run: %v", err)
				}
			} else if _, err := alice.RunDispatch(context.Background(), &DispatchRequest{Project: recProject, Prompt: "Do the work."}, nil); err != nil {
				t.Fatalf("RunDispatch: %v", err)
			}
			waitReached(t, d, global.RunStageWorker)

			bob := newRecordRunner(t, dir, &stageDispatcher{}, "")
			for _, svc := range []*testRunner{alice, bob} {
				err := svc.projects.Rename(recProject, "renamed")
				if want := "cannot rename project: a run or dispatch is in progress for project: " + recProject; err == nil || err.Error() != want {
					t.Errorf("Rename error = %v, want %q", err, want)
				}
				err = svc.projects.Delete(recProject)
				if want := "cannot delete project: a run or dispatch is in progress for project: " + recProject; err == nil || err.Error() != want {
					t.Errorf("Delete error = %v, want %q", err, want)
				}
			}
			if !alice.projects.ProjectExists(recProject) || alice.projects.ProjectExists("renamed") {
				t.Fatal("refused rename or delete changed the project")
			}

			close(d.release)
			alice.Wait()
			wantNoRunFiles(t, alice)

			if err := bob.projects.Rename(recProject, "renamed"); err != nil {
				t.Fatalf("Rename after the run: %v", err)
			}
			if _, err := os.Stat(filepath.Join(alice.config.ProjectsDir(), recProject)); !os.IsNotExist(err) {
				t.Errorf("old project directory still there after the rename: %v", err)
			}
			if err := bob.projects.Delete("renamed"); err != nil {
				t.Fatalf("Delete after the run: %v", err)
			}
		})
	}
}

// TestRunRecord_StartAfterProjectGone: a run cannot start, nor leave a
// project directory behind, for a project that no longer exists.
func TestRunRecord_StartAfterProjectGone(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), &stageDispatcher{}, "")
	if err := tr.projects.Delete(recProject); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	_, _, err := tr.startRun(RunRecord{Kind: global.RunKindRun, Project: recProject})
	if err == nil || !strings.Contains(err.Error(), "project not found: "+recProject) {
		t.Errorf("startRun error = %v, want project not found", err)
	}
	if _, err := os.Stat(filepath.Join(tr.config.ProjectsDir(), recProject)); !os.IsNotExist(err) {
		t.Errorf("startRun recreated the project directory: %v", err)
	}
}

// TestRunRecord_VanishedRunsDirNotRecreated: if the runs directory disappears
// while a run is live, later record updates fail with a warning and do not
// create it again.
func TestRunRecord_VanishedRunsDirNotRecreated(t *testing.T) {
	d := newStageDispatcher(global.RunStageWorker)
	tr := newRecordRunner(t, t.TempDir(), d, "")
	addTask(t, tr, "", false)
	if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitReached(t, d, global.RunStageWorker)

	if err := os.RemoveAll(tr.runsDir(recProject)); err != nil {
		t.Fatal(err)
	}
	close(d.release)
	tr.Wait()

	if _, err := os.Stat(tr.runsDir(recProject)); !os.IsNotExist(err) {
		t.Errorf("runs directory was recreated: %v", err)
	}
}

// TestRunRecord_TaskStatusSeesOtherProcess: task_status reports a run in
// progress when another runner (process) runs the project, as task_run
// there would refuse; a live dispatch alone is not a run in progress.
func TestRunRecord_TaskStatusSeesOtherProcess(t *testing.T) {
	dir := t.TempDir()
	d := newStageDispatcher(global.RunStageWorker)
	alice := newRecordRunner(t, dir, d, "")
	bob := newRecordRunner(t, dir, &stageDispatcher{}, "")
	addTask(t, alice, "", false)

	inProgress := func(tr *testRunner) bool {
		t.Helper()
		st, err := tr.GetTaskStatus(recProject, "", "")
		if err != nil {
			t.Fatalf("GetTaskStatus: %v", err)
		}
		return st.RunInProgress
	}

	if _, err := alice.RunDispatch(context.Background(), &DispatchRequest{Project: recProject, Prompt: "Do the work."}, nil); err != nil {
		t.Fatalf("RunDispatch: %v", err)
	}
	waitReached(t, d, global.RunStageWorker)
	if inProgress(bob) {
		t.Error("run_in_progress with only a dispatch live")
	}
	if _, err := alice.Run(context.Background(), &global.RunRequest{Project: recProject, Path: "main"}, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// The run's worker call blocks too; wait until its record is live.
	waitReached(t, d, global.RunStageWorker)
	if !inProgress(bob) {
		t.Error("other runner: run_in_progress = false while a run is live")
	}
	if !inProgress(alice) {
		t.Error("own runner: run_in_progress = false while a run is live")
	}

	close(d.release)
	alice.Wait()
	if inProgress(bob) {
		t.Error("run_in_progress after the run ended")
	}
}

// TestRunRecord_ConcurrentStartsOneWins: runners on one directory (as
// separate processes would be) starting a run on the same project at the
// same moment: exactly one is accepted.
func TestRunRecord_ConcurrentStartsOneWins(t *testing.T) {
	const n = 6
	dir := t.TempDir()
	runners := make([]*testRunner, n)
	dispatchers := make([]*stageDispatcher, n)
	for i := range runners {
		dispatchers[i] = newStageDispatcher(global.RunStageWorker)
		runners[i] = newRecordRunner(t, dir, dispatchers[i], "")
	}
	addTask(t, runners[0], "", false)

	go_ := make(chan struct{})
	results := make([]*global.RunResult, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range runners {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-go_
			results[i], errs[i] = runners[i].Run(context.Background(), &global.RunRequest{Project: recProject}, nil)
		}(i)
	}
	close(go_)
	wg.Wait()

	accepted := 0
	for i := range runners {
		if errs[i] != nil {
			t.Errorf("runner %d: %v", i, errs[i])
			continue
		}
		switch results[i].Message {
		case "1 tasks queued for execution":
			accepted++
		case "a run is already in progress for project: " + recProject:
		default:
			t.Errorf("runner %d: unexpected answer %q", i, results[i].Message)
		}
	}
	if accepted != 1 {
		t.Errorf("%d runs accepted, want exactly 1", accepted)
	}
	for i := range runners {
		close(dispatchers[i].release)
		runners[i].Wait()
	}
	wantNoRunFiles(t, runners[0])
}

// TestRunRecord_UncheckableLockIsAnError: a lock file that cannot be checked
// (here unreadable) is reported as such, naming the file, and is not taken
// for a run in progress.
func TestRunRecord_UncheckableLockIsAnError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read any file")
	}
	tr := newRecordRunner(t, t.TempDir(), &stageDispatcher{}, "")
	addTask(t, tr, "", false)

	dir := tr.runsDir(recProject)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "other"+global.RunRecordSuffix), []byte(`{"id":"other","kind":"run"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dir, "other"+global.RunLockSuffix)
	if err := os.WriteFile(lockPath, nil, 0o000); err != nil {
		t.Fatal(err)
	}

	res, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, nil)
	if err == nil {
		t.Fatalf("Run answered %q, want an error about the lock file", res.Message)
	}
	want := "failed to start run: cannot check run lock " + lockPath + ": "
	if !strings.HasPrefix(err.Error(), want) || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("Run error = %q, want %q followed by the cause", err, want)
	}
	if _, err := tr.GetTaskStatus(recProject, "", ""); err == nil || !strings.Contains(err.Error(), lockPath) {
		t.Errorf("GetTaskStatus error = %v, want one naming %s", err, lockPath)
	}
	if _, busy := tr.runningProjects.Load(recProject); busy {
		t.Error("failed start left the project marked running")
	}
}
