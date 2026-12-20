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

// startRun creates the record for a new run and takes its lock. For a run
// (not a dispatch) it first checks, under a project-wide start lock, that no
// other live run exists for the project, and returns errRunInProgress if one
// does. ID, State and the start times are filled in here.
func (r *Runner) startRun(rec RunRecord) (*activeRun, error) {
	dir := r.runsDir(rec.Project)
	if err := global.MkdirAllExact(dir, r.config.DirMode()); err != nil {
		return nil, fmt.Errorf("failed to create runs directory: %w", err)
	}

	if rec.Kind == global.RunKindRun {
		// The start lock makes "no live run" and "create my record" one step
		// for every process sharing the directory. Like the task set locks it
		// is never removed (see tasks.Service.withLock).
		startLock, err := r.takeFileLock(filepath.Join(dir, global.RunStartLockName))
		if err != nil {
			return nil, err
		}
		defer func() { _ = startLock.Unlock() }()

		runs, err := r.scanRunRecords(rec.Project)
		if err != nil {
			return nil, err
		}
		for _, s := range runs {
			if s.Live && s.Record.Kind == global.RunKindRun {
				return nil, errRunInProgress
			}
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
	lock, err := r.takeFileLock(ar.lockPath)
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

// takeFileLock creates path with the configured file mode (flock would use
// the umask) and takes an exclusive lock on it, waiting if needed.
func (r *Runner) takeFileLock(path string) (*flock.Flock, error) {
	f, err := global.OpenFileExact(path, os.O_RDONLY|os.O_CREATE, r.config.FileMode())
	if err != nil {
		return nil, fmt.Errorf("failed to create lock file: %w", err)
	}
	_ = f.Close()
	lock := flock.New(path, flock.SetPermissions(r.config.FileMode()))
	if err := lock.Lock(); err != nil {
		return nil, fmt.Errorf("failed to acquire lock %s: %w", filepath.Base(path), err)
	}
	return lock, nil
}

// write saves the record atomically. The caller holds ar.mu, or owns ar
// exclusively (startRun).
func (ar *activeRun) write() error {
	data, err := json.MarshalIndent(ar.rec, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal run record: %w", err)
	}
	cfg := ar.runner.config
	if err := global.AtomicWrite(ar.recordPath, data, cfg.DirMode(), cfg.FileMode()); err != nil {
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
// gone. Locks taken to check are released before returning. Unreadable
// records are logged and skipped.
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
		lockPath := strings.TrimSuffix(recordPath, global.RunRecordSuffix) + global.RunLockSuffix

		live, err := lockHeld(lockPath)
		if err != nil {
			r.logger.Warnf("Run record %s: cannot check its lock, treating it as live: %v", name, err)
			live = true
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

// lockHeld reports whether another open file holds the lock on path. A
// missing lock file is not held. The file is never created here.
func lockHeld(path string) (bool, error) {
	lock := flock.New(path, flock.SetFlag(os.O_RDONLY))
	locked, err := lock.TryLock()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if locked {
		_ = lock.Unlock()
		return false, nil
	}
	return true, nil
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
