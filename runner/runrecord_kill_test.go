//go:build unix

/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package runner

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"go.bison9.com/maestro/global"
)

// Environment of the helper process that TestRunRecord_ProcessKilled starts.
const (
	helperDirEnv    = "MAESTRO_RUNRECORD_HELPER_DIR"
	helperStageEnv  = "MAESTRO_RUNRECORD_HELPER_STAGE"
	helperSignalEnv = "MAESTRO_RUNRECORD_HELPER_SIGNAL"
)

// TestRunRecordHelperProcess is not a test: run by TestRunRecord_ProcessKilled
// in a child process, it starts a run on the parent's directory whose model
// call at the given stage never returns, writes the signal file once that
// call is out, and waits to be killed. It exits by itself when its standard
// input, a pipe from the parent, reaches end of file: the parent has gone
// (killed by a test timeout, say) and nobody will kill it.
func TestRunRecordHelperProcess(t *testing.T) {
	dir := os.Getenv(helperDirEnv)
	if dir == "" {
		t.Skip("helper process for TestRunRecord_ProcessKilled")
	}
	signal := os.Getenv(helperSignalEnv)
	d := newStageDispatcher(os.Getenv(helperStageEnv))
	d.qaVerdicts = []string{"fail"}
	d.onBlock = func() {
		if err := os.WriteFile(signal, []byte("blocked"), 0o600); err != nil {
			t.Errorf("write signal: %v", err)
		}
	}
	tr := newRecordRunner(t, dir, d, "")
	if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, nil); err != nil {
		t.Fatalf("helper Run: %v", err)
	}
	_, _ = io.Copy(io.Discard, os.Stdin) // until killed, or the parent dies
	os.Exit(0)
}

// TestRunRecord_ProcessKilled: while another process runs a project, a run
// here is refused. When that process is killed in a model call, its record
// stays with the stage in flight, its lock can be taken, and a new run is no
// longer refused.
func TestRunRecord_ProcessKilled(t *testing.T) {
	for _, stage := range []string{global.RunStageWorker, global.RunStageQA, global.RunStageRevision} {
		t.Run(stage, func(t *testing.T) {
			dir := t.TempDir()
			tr := newRecordRunner(t, dir, &stageDispatcher{}, "")
			task := addTask(t, tr, "", true)

			signal := filepath.Join(t.TempDir(), "blocked")
			cmd := exec.Command(os.Args[0], "-test.run=^TestRunRecordHelperProcess$", "-test.count=1")
			cmd.Env = append(os.Environ(), helperDirEnv+"="+dir, helperStageEnv+"="+stage, helperSignalEnv+"="+signal)
			// Held open while this process lives; the helper exits at its EOF.
			if _, err := cmd.StdinPipe(); err != nil {
				t.Fatalf("helper stdin: %v", err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatalf("start helper: %v", err)
			}
			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()
			killed := false
			kill := func() {
				if !killed {
					killed = true
					_ = cmd.Process.Kill() // SIGKILL
					t.Logf("helper ended: %v", <-exited)
				}
			}
			defer kill()

			deadline := time.Now().Add(20 * time.Second)
			for {
				if _, err := os.Stat(signal); err == nil {
					break
				}
				select {
				case err := <-exited:
					killed = true
					t.Fatalf("helper exited before blocking in %s: %v", stage, err)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatalf("helper never blocked in %s", stage)
				}
				time.Sleep(20 * time.Millisecond)
			}

			// The other process's run is live: a run here is refused.
			res, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject}, nil)
			if err != nil {
				t.Fatalf("Run while the helper runs: %v", err)
			}
			if want := "a run is already in progress for project: " + recProject; res.Message != want {
				t.Fatalf("Run while the helper runs: message %q, want %q", res.Message, want)
			}

			kill()

			rec := onlyRecord(t, tr)
			if want := map[string]string{task.UUID: stage}; !reflect.DeepEqual(rec.InFlight, want) {
				t.Errorf("InFlight = %v, want %v", rec.InFlight, want)
			}
			if lockTaken(t, filepath.Join(tr.runsDir(recProject), rec.ID+global.RunLockSuffix)) {
				t.Error("the killed run's lock is still held")
			}
			runs, err := tr.scanRunRecords(recProject)
			if err != nil {
				t.Fatalf("scan: %v", err)
			}
			if len(runs) != 1 || runs[0].Live {
				t.Errorf("scan = %+v, want one dead run", runs)
			}

			// A fresh runner (a new process) is not refused.
			fresh := newRecordRunner(t, dir, &stageDispatcher{}, "")
			res, err = fresh.Run(context.Background(), &global.RunRequest{Project: recProject}, nil)
			if err != nil {
				t.Fatalf("Run after the kill: %v", err)
			}
			if res.Message == "a run is already in progress for project: "+recProject {
				t.Errorf("Run after the kill was refused")
			}
			fresh.Wait()
			for _, r := range mustScan(t, fresh) {
				if r.Record.ID != rec.ID {
					t.Errorf("the new run left its record %s behind", r.Record.ID)
				}
			}
		})
	}
}

func mustScan(t *testing.T, tr *testRunner) []scannedRun {
	t.Helper()
	runs, err := tr.scanRunRecords(recProject)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	return runs
}
