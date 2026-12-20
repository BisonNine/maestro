/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/google/uuid"

	"go.bison9.com/maestro/global"
	"go.bison9.com/maestro/internal/runlock"
	"go.bison9.com/maestro/llm"
)

// RunRecord is the on-disk record of a run in progress, kept at
// projects/<project>/runs/<id>.json. The run's goroutine holds an exclusive
// lock on <id>.lock for as long as it lives; the kernel releases it when the
// process dies, so a record whose lock can be taken belongs to a run that was
// interrupted. Both files are removed when the run ends.
type RunRecord struct {
	ID            string            `json:"id"`
	Kind          string            `json:"kind"` // global.RunKindRun or global.RunKindDispatch
	Project       string            `json:"project"`
	Path          string            `json:"path,omitempty"`
	Type          string            `json:"type,omitempty"`
	Parallel      *bool             `json:"parallel,omitempty"`
	Billing       string            `json:"billing,omitempty"`      // explicit billing code of the request
	HostBilling   string            `json:"host_billing,omitempty"` // host's billing code, captured at start
	TaskSets      []string          `json:"task_sets"`              // task sets owed a completion callback
	Target        json.RawMessage   `json:"target,omitempty"`       // opaque host data
	State         string            `json:"state"`
	Reason        string            `json:"reason,omitempty"`
	Resumes       int               `json:"resumes"`
	StartedAt     time.Time         `json:"started_at"`
	LastStartedAt time.Time         `json:"last_started_at"`
	InterruptedAt *time.Time        `json:"interrupted_at,omitempty"`
	InFlight      map[string]string `json:"in_flight,omitempty"` // task uuid -> global.RunStage*
}

// errRunInProgress is returned by startRun when another live run (in this or
// another process) already holds the project.
var errRunInProgress = errors.New("a run is already in progress")

// activeRun is the record of a live run and the lock that marks it live. All
// methods are safe on a nil receiver (a task executed outside a recorded run)
// and from concurrent workers; every change rewrites the record atomically.
type activeRun struct {
	runner     *Runner
	mu         sync.Mutex
	rec        RunRecord
	recordPath string
	lockPath   string
	lock       *flock.Flock
	finished   bool
}

// runsDir returns the directory holding a project's run records.
func (r *Runner) runsDir(project string) string {
	return filepath.Join(r.config.ProjectsDir(), project, global.RunsDir)
}

// startRun creates the record for a new run or dispatch and takes its lock,
// under the project's start lock. The start lock makes "no live run" and
// "create my record" one step for every process sharing the directory, and
// keeps a project from being renamed or deleted in between (see
// projects.Service.Rename). For a run (not a dispatch) it returns
// errRunInProgress if another live run exists for the project. ID, State and
// the start times are filled in here.
func (r *Runner) startRun(rec RunRecord) (*activeRun, error) {
	dir := r.runsDir(rec.Project)
	startLock, err := runlock.LockStart(filepath.Dir(dir), r.config.DirMode(), r.config.FileMode())
	if err != nil {
		return nil, err
	}
	defer func() { _ = startLock.Unlock() }()

	if rec.Kind == global.RunKindRun {
		live, err := r.liveRun(rec.Project)
		if err != nil {
			return nil, err
		}
		if live {
			return nil, errRunInProgress
		}
	}

	now := time.Now()
	rec.ID = uuid.New().String()
	rec.State = global.RunStateRunning
	rec.StartedAt = now
	rec.LastStartedAt = now
	if rec.TaskSets == nil {
		rec.TaskSets = []string{}
	}

	ar := &activeRun{
		runner:     r,
		rec:        rec,
		recordPath: filepath.Join(dir, rec.ID+global.RunRecordSuffix),
		lockPath:   filepath.Join(dir, rec.ID+global.RunLockSuffix),
	}
	// Lock first, record second: a record never exists without its lock
	// having been taken, so a record without a held lock is always a dead run.
	lock, err := runlock.Take(ar.lockPath, r.config.FileMode())
	if err != nil {
		return nil, err
	}
	ar.lock = lock
	if err := ar.write(); err != nil {
		_ = os.Remove(ar.lockPath)
		_ = lock.Unlock()
		return nil, err
	}
	return ar, nil
}

// write saves the record atomically (a temporary file renamed into place).
// Unlike global.AtomicWrite it never creates a directory: if the runs
// directory has vanished mid-run, the write fails rather than leaving a stray
// project directory behind. The caller holds ar.mu, or owns ar exclusively
// (startRun).
func (ar *activeRun) write() error {
	data, err := json.MarshalIndent(ar.rec, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal run record: %w", err)
	}
	tmp := ar.recordPath + ".tmp"
	if err := os.Remove(tmp); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to write run record: %w", err)
	}
	if err := global.WriteFileExact(tmp, data, ar.runner.config.FileMode()); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("failed to write run record: %w", err)
	}
	if err := os.Rename(tmp, ar.recordPath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("failed to write run record: %w", err)
	}
	return nil
}

// update applies fn to the record and saves it. A failed save is logged, not
// returned: the run itself goes on.
func (ar *activeRun) update(fn func(rec *RunRecord)) {
	if ar == nil {
		return
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if ar.finished {
		return
	}
	fn(&ar.rec)
	if err := ar.write(); err != nil {
		ar.runner.logger.Warnf("Run %s: %v", ar.rec.ID, err)
	}
}

// setTaskSets records the task sets owed a completion callback.
func (ar *activeRun) setTaskSets(paths []string) {
	ar.update(func(rec *RunRecord) { rec.TaskSets = paths })
}

// setInFlight records that taskUUID is in a model call at stage.
func (ar *activeRun) setInFlight(taskUUID, stage string) {
	ar.update(func(rec *RunRecord) {
		if rec.InFlight == nil {
			rec.InFlight = make(map[string]string)
		}
		rec.InFlight[taskUUID] = stage
	})
}

// clearInFlight records that taskUUID's model call has returned.
func (ar *activeRun) clearInFlight(taskUUID string) {
	ar.update(func(rec *RunRecord) { delete(rec.InFlight, taskUUID) })
}

// finish removes the record and its lock file, then releases the lock. It is
// the one exit of every recorded run and may be called more than once. The
// record goes first: a lock file left by a crash here is harmless, while a
// record without its lock file would look like an interrupted run.
func (ar *activeRun) finish() {
	if ar == nil {
		return
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if ar.finished {
		return
	}
	ar.finished = true
	logger := ar.runner.logger
	if err := os.Remove(ar.recordPath); err != nil && !os.IsNotExist(err) {
		logger.Warnf("Run %s: failed to remove run record: %v", ar.rec.ID, err)
	}
	if err := os.Remove(ar.lockPath); err != nil && !os.IsNotExist(err) {
		logger.Warnf("Run %s: failed to remove run lock file: %v", ar.rec.ID, err)
	}
	if err := ar.lock.Unlock(); err != nil {
		logger.Warnf("Run %s: failed to release run lock: %v", ar.rec.ID, err)
	}
}

// scannedRun is a run record found on disk and whether its run is alive.
type scannedRun struct {
	Record RunRecord
	Live   bool // its lock is held by a running process (this one or another)
}

// scanRunRecords reads a project's run records and tells live runs from dead
// ones: a dead run's lock can be taken, because the process that held it has
// gone. Locks taken to check are released before returning. A lock that
// cannot be checked is an error naming the file; unreadable records are
// logged and skipped.
func (r *Runner) scanRunRecords(project string) ([]scannedRun, error) {
	dir := r.runsDir(project)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read runs directory: %w", err)
	}

	var runs []scannedRun
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, global.RunRecordSuffix) {
			continue
		}
		recordPath := filepath.Join(dir, name)
		live, err := runlock.Held(runlock.LockPath(recordPath))
		if err != nil {
			return nil, err
		}

		// Read after the lock check: a run that ended in between has removed
		// its record, and is then neither live nor interrupted.
		data, err := os.ReadFile(recordPath)
		if err != nil {
			if !os.IsNotExist(err) {
				r.logger.Warnf("Run record %s: %v", name, err)
			}
			continue
		}
		var rec RunRecord
		if err := json.Unmarshal(data, &rec); err != nil {
			r.logger.Warnf("Run record %s: %v", name, err)
			continue
		}
		runs = append(runs, scannedRun{Record: rec, Live: live})
	}
	return runs, nil
}

// liveRun reports whether a run (not a dispatch) of the project is
// live in any process, this one included.
func (r *Runner) liveRun(project string) (bool, error) {
	runs, err := r.scanRunRecords(project)
	if err != nil {
		return false, err
	}
	for _, s := range runs {
		if s.Live && s.Record.Kind == global.RunKindRun {
			return true, nil
		}
	}
	return false, nil
}

// activeRunKey carries the live run's record through the context, down to the
// dispatch sites.
type activeRunKey struct{}

func withActiveRun(ctx context.Context, ar *activeRun) context.Context {
	return context.WithValue(ctx, activeRunKey{}, ar)
}

func activeRunFrom(ctx context.Context) *activeRun {
	ar, _ := ctx.Value(activeRunKey{}).(*activeRun)
	return ar
}

// dispatchTask makes a task's model call at stage (global.RunStage*), with
// the task marked in flight in the run record for the duration of the call.
func (r *Runner) dispatchTask(ctx context.Context, taskUUID, stage string, req *llm.DispatchRequest) (*llm.DispatchResult, error) {
	ar := activeRunFrom(ctx)
	ar.setInFlight(taskUUID, stage)
	defer ar.clearInFlight(taskUUID)
	return r.llm.Dispatch(ctx, req)
}
