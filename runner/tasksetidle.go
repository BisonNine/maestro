/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.bison9.com/maestro/global"
	"go.bison9.com/maestro/internal/runlock"
	"go.bison9.com/maestro/projects"
)

// WithTaskSetIdle runs fn, which resets or deletes task set path or one of
// its tasks (action names it, as in "reset task set"), unless a run or
// dispatch in progress in any process works on that set: changing its tasks
// under it would let a model call that is out write over the change. It
// holds the project's run start lock throughout, so no run starts in
// between.
//
// Once fn has succeeded, the set is no longer owed by the interrupted runs
// that owed it: it is taken out of their records, as a take-over does, so
// none of them works in it, gives a call back for it, or reports on it again.
// A record left owing nothing is removed. A notification for the set already
// awaiting the host's confirmation stays in its record's outbox and is still
// handed over.
func (r *Runner) WithTaskSetIdle(project, path, action string, fn func() error) error {
	return r.withIdle(project, path, action, true, fn)
}

// WithTaskIdle runs fn, which deletes a task of task set path, unless a run or
// dispatch in progress in any process works on that set, as WithTaskSetIdle
// does. The interrupted runs that owe the set keep it.
func (r *Runner) WithTaskIdle(project, path string, fn func() error) error {
	return r.withIdle(project, path, "delete task", false, fn)
}

func (r *Runner) withIdle(project, path, action string, drop bool, fn func() error) error {
	if err := projects.ValidateName(project); err != nil {
		return fmt.Errorf("project not found: %s", project)
	}
	startLock, err := runlock.LockStart(filepath.Dir(r.runsDir(project)), r.config.DirMode(), r.config.FileMode())
	if err != nil {
		if errors.Is(err, runlock.ErrProjectGone) {
			return fmt.Errorf("project not found: %s", project)
		}
		return fmt.Errorf("failed to check for runs in progress: %w", err)
	}
	defer func() { _ = startLock.Unlock() }()

	runs, err := r.scanRunRecords(project)
	if err != nil {
		return fmt.Errorf("failed to check for runs in progress: %w", err)
	}
	for _, s := range runs {
		if s.Live && worksOn(s.Record, path) {
			return fmt.Errorf("cannot %s: a run or dispatch is in progress on task set: %s; wait for it to finish", action, path)
		}
	}
	if err := fn(); err != nil {
		return err
	}
	for _, s := range runs {
		if drop && !s.Live && slices.Contains(s.Record.TaskSets, path) {
			r.dropTaskSet(project, s.Record.ID, path)
		}
	}
	return nil
}

// worksOn reports whether the live run or dispatch rec may work on task set
// path. A run still starting has not recorded its task sets yet: any under
// its path may be its own. A run whose work is over (its notifications await
// the host's confirmation) works on nothing.
func worksOn(rec RunRecord, path string) bool {
	if rec.State == global.RunStateAwaitingDelivery {
		return false
	}
	if slices.Contains(rec.TaskSets, path) || (rec.Kind == global.RunKindDispatch && rec.Path == path) {
		return true
	}
	return rec.Kind == global.RunKindRun && len(rec.TaskSets) == 0 && strings.HasPrefix(path, rec.Path)
}

// dropTaskSet takes task set path out of the record of the interrupted run
// id. The caller holds the start lock; a record whose lock is taken meanwhile
// is left as it is.
func (r *Runner) dropTaskSet(project, id, path string) {
	recordPath := filepath.Join(r.runsDir(project), id+global.RunRecordSuffix)
	lockPath := runlock.LockPath(recordPath)
	lock, err := runlock.TryTake(lockPath, r.config.FileMode())
	if err != nil || lock == nil {
		r.logger.Warnf("Run %s of project %s: task set %s not taken out of its record: record busy (%v)", id, project, path, err)
		return
	}
	defer func() { _ = lock.Unlock() }()
	data, err := os.ReadFile(recordPath)
	if err != nil {
		return
	}
	var rec RunRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		r.logger.Warnf("Run record %s: %v", filepath.Base(recordPath), err)
		return
	}
	rec.TaskSets = slices.DeleteFunc(rec.TaskSets, func(p string) bool { return p == path })
	if len(rec.TaskSets) == 0 && len(rec.Outbox) == 0 {
		if err := os.Remove(recordPath); err != nil && !os.IsNotExist(err) {
			r.logger.Warnf("Run %s: %v", id, err)
			return
		}
		_ = os.Remove(lockPath)
	} else if err := saveRecordFile(recordPath, &rec, r.config.FileMode()); err != nil {
		r.logger.Warnf("Run %s: %v", id, err)
		return
	}
	r.logToProject(project, fmt.Sprintf("Interrupted %s %s: task set %s was reset or deleted; it no longer reports on it",
		strings.ToLower(kindWord(rec.Kind)), shortRunID(id), path))
}
