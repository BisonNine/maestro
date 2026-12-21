/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.bison9.com/maestro/global"
)

// chosenRunID is a run id chosen by the caller (RunRequest.RunID).
const chosenRunID = "0b7e3c1a-5d2f-4e6b-9a8c-1f2e3d4c5b6a"

// TestStartRun_ChosenRunID: a run or dispatch given a run id gets a record of
// that name; an id that is not a canonical UUID, or one a record already has,
// is refused and creates nothing.
func TestStartRun_ChosenRunID(t *testing.T) {
	t.Run("run", func(t *testing.T) {
		d := newStageDispatcher(global.RunStageWorker)
		tr := newRecordRunner(t, t.TempDir(), d, "")
		addTask(t, tr, "", false)
		if _, err := tr.Run(context.Background(), &global.RunRequest{Project: recProject, RunID: chosenRunID}, nil); err != nil {
			t.Fatalf("Run: %v", err)
		}
		<-d.reached
		if id := onlyRecordID(t, tr); id != chosenRunID {
			t.Errorf("record id = %s, want %s", id, chosenRunID)
		}
		close(d.release)
		tr.Wait()
	})
	t.Run("dispatch", func(t *testing.T) {
		d := newStageDispatcher(global.RunStageWorker)
		tr := newRecordRunner(t, t.TempDir(), d, "")
		if _, err := tr.RunDispatch(context.Background(), &DispatchRequest{Project: recProject, Prompt: "Do it.", RunID: chosenRunID}, nil); err != nil {
			t.Fatalf("RunDispatch: %v", err)
		}
		<-d.reached
		if id := onlyRecordID(t, tr); id != chosenRunID {
			t.Errorf("record id = %s, want %s", id, chosenRunID)
		}
		close(d.release)
		tr.Wait()
	})

	refused := map[string]string{
		"not a uuid":    "../escape",
		"upper case":    strings.ToUpper(chosenRunID),
		"braced":        "{" + chosenRunID + "}",
		"already taken": chosenRunID,
	}
	for name, id := range refused {
		t.Run(name, func(t *testing.T) {
			tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
			if name == "already taken" {
				writeDeadRecord(t, tr, RunRecord{ID: chosenRunID, Kind: global.RunKindDispatch, Path: "other", TaskSets: []string{"other"}})
			}
			before, _ := runFiles(t, tr)
			_, err := tr.RunDispatch(context.Background(), &DispatchRequest{Project: recProject, Prompt: "Do it.", RunID: id}, nil)
			if err == nil {
				t.Fatalf("RunDispatch with run id %q succeeded", id)
			}
			if after, _ := runFiles(t, tr); len(after) != len(before) {
				t.Errorf("records %d after a refused start, want %d", len(after), len(before))
			}
		})
	}
}

// TestProjectName: the name of the project's directory, as given when it is
// spelled that way; invalid and unknown names are refused. On a filesystem
// that ignores letter case, another spelling gives the directory's name.
func TestProjectName(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	if got, err := tr.ProjectName(recProject); err != nil || got != recProject {
		t.Errorf("ProjectName(%q) = %q, %v", recProject, got, err)
	}
	for _, bad := range []string{"", ".", "..", "../rp", "rp/runs", `rp\runs`, "missing"} {
		if got, err := tr.ProjectName(bad); err == nil {
			t.Errorf("ProjectName(%q) = %q, want an error", bad, got)
		}
	}

	upper := strings.ToUpper(recProject)
	_, statErr := os.Stat(filepath.Join(tr.config.ProjectsDir(), upper))
	got, err := tr.ProjectName(upper)
	if statErr != nil {
		// Case-sensitive: another spelling is another project.
		if err == nil {
			t.Errorf("ProjectName(%q) = %q on a case-sensitive filesystem, want an error", upper, got)
		}
		return
	}
	if err != nil || got != recProject {
		t.Errorf("ProjectName(%q) = %q, %v; want %q", upper, got, err, recProject)
	}
}

// TestRun_ProjectNamedAsItsDirectory: a run started with another spelling
// of the project (possible only where the filesystem ignores letter case)
// names it as its directory in its record and its notifications.
func TestRun_ProjectNamedAsItsDirectory(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	upper := strings.ToUpper(recProject)
	if _, err := os.Stat(filepath.Join(tr.config.ProjectsDir(), upper)); err != nil {
		t.Skip("the filesystem is case-sensitive")
	}
	addTask(t, tr, "", false)
	sink := &sinkRecorder{}
	if _, err := tr.Run(context.Background(), &global.RunRequest{Project: upper, ConfirmDelivery: true}, sink.sink); err != nil {
		t.Fatalf("Run: %v", err)
	}
	tr.Wait()
	rec := onlyRecord(t, tr)
	got := sink.got()
	if rec.Project != recProject || len(got) != 1 || got[0].Project != recProject {
		t.Errorf("record project %q, notifications %+v; want %q", rec.Project, got, recProject)
	}
}

// TestDelivered_RefusesBadProject: a project that is not a single valid name
// is refused, and nothing outside the projects directory is read, locked or
// changed, even when the path it names holds a run record.
func TestDelivered_RefusesBadProject(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	escape := "../../other/maestro/projects/x"
	outside := filepath.Join(tr.config.ProjectsDir(), escape, global.RunsDir)
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	rec := RunRecord{
		ID: chosenRunID, Kind: global.RunKindRun, Project: "x", State: global.RunStateAwaitingDelivery,
		TaskSets: []string{}, ConfirmDelivery: true, Outbox: map[string]json.RawMessage{"main": json.RawMessage(`{}`)},
	}
	data, _ := json.Marshal(rec)
	recordPath := filepath.Join(outside, chosenRunID+global.RunRecordSuffix)
	if err := os.WriteFile(recordPath, data, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, project := range []string{escape, "", ".", "..", "rp/..", `rp\x`} {
		tr.Delivered(project, chosenRunID, "main")
	}

	if got, err := os.ReadFile(recordPath); err != nil || !bytes.Equal(got, data) {
		t.Errorf("record outside the projects directory changed: %v", err)
	}
	entries, _ := os.ReadDir(outside)
	if len(entries) != 1 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("files outside the projects directory: %v, want the record only", names)
	}
}

// TestWithTaskSetIdle_RefusesBadProject: a project that is not a single valid
// name is refused before anything is created or run.
func TestWithTaskSetIdle_RefusesBadProject(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	parent := filepath.Dir(tr.config.ProjectsDir())
	for _, project := range []string{"..", ".", "", "../x", `rp\x`} {
		called := false
		err := tr.WithTaskSetIdle(project, "main", "reset task set", func() error { called = true; return nil })
		if err == nil || called {
			t.Errorf("WithTaskSetIdle(%q): err %v, fn called %t; want refused", project, err, called)
		}
		if err := tr.WithTaskIdle(project, "main", func() error { called = true; return nil }); err == nil || called {
			t.Errorf("WithTaskIdle(%q): err %v, fn called %t; want refused", project, err, called)
		}
	}
	if _, err := os.Stat(filepath.Join(parent, global.RunsDir)); !os.IsNotExist(err) {
		t.Errorf("a runs directory was created beside the projects directory: %v", err)
	}
}

// TestRecover_SkipsInvalidProjectDirectory: a directory whose name is not a
// project name is not looked at, even if it holds a dead run record.
func TestRecover_SkipsInvalidProjectDirectory(t *testing.T) {
	tr := newRecordRunner(t, t.TempDir(), newStageDispatcher(""), "")
	runs := filepath.Join(tr.config.ProjectsDir(), ".hidden", global.RunsDir)
	if err := os.MkdirAll(runs, 0o755); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(RunRecord{
		ID: chosenRunID, Kind: global.RunKindRun, Project: ".hidden", State: global.RunStateAwaitingDelivery,
		TaskSets: []string{}, ConfirmDelivery: true, Outbox: map[string]json.RawMessage{"main": json.RawMessage(`{"event":"completed"}`)},
	})
	recordPath := filepath.Join(runs, chosenRunID+global.RunRecordSuffix)
	if err := os.WriteFile(recordPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	var asked []RunInfo
	tr.Recover(RecoverOptions{Resume: true, Attach: (&sinkRecorder{}).attach(&asked)})
	if got, err := os.ReadFile(recordPath); err != nil || !bytes.Equal(got, data) || len(asked) != 0 {
		t.Errorf("record in .hidden: changed %t (%v), host asked about %+v", !bytes.Equal(got, data), err, asked)
	}
	if _, err := os.Stat(filepath.Join(runs, global.RunStartLockName)); !os.IsNotExist(err) {
		t.Errorf("start lock taken in .hidden: %v", err)
	}
}
