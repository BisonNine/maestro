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
	// Set by Runner.Recover: the resume limit it applies and, while the run
	// waits out its resume delay, when it may resume.
	MaxResumes   int        `json:"max_resumes,omitempty"`
	NextResumeAt *time.Time `json:"next_resume_at,omitempty"`
	// ConfirmDelivery: completion notifications wait in Outbox (task set ->
	// payload handed to the host) until the host confirms them.
	ConfirmDelivery bool                       `json:"confirm_delivery,omitempty"`
	Outbox          map[string]json.RawMessage `json:"outbox,omitempty"`
}

// errRunInProgress is returned by startRun when another live run (in this or
// another process) already holds the project.
var errRunInProgress = errors.New("a run is already in progress")

// activeRun is the record of a live run and the lock that marks it live. All
// methods are safe on a nil receiver (a task executed outside a recorded run)
// and from concurrent workers; every change rewrites the record atomically.
// While it holds the lock it is registered in Runner.runs by run id.
type activeRun struct {
	runner     *Runner
	mu         sync.Mutex
	rec        RunRecord
	recordPath string
	lockPath   string
	lock       *flock.Flock
	ended      bool // the run's work is over: only delivery confirmations are awaited
	finished   bool // the lock is released; nothing more is written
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
// errRunInProgress if another live run exists for the project.
//
// A new run also settles the interrupted runs it finds: each is normalised
// (normaliseInterrupted) before the run looks for eligible tasks, and each it
// covers (coversRecord) is superseded: its record is removed and the task
// sets it owed a completion are returned, for the new run to report on.
// ID, State and the start times are filled in here.
func (r *Runner) startRun(rec RunRecord) (*activeRun, []string, error) {
	dir := r.runsDir(rec.Project)
	startLock, err := runlock.LockStart(filepath.Dir(dir), r.config.DirMode(), r.config.FileMode())
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = startLock.Unlock() }()

	var inherited []string
	if rec.Kind == global.RunKindRun {
		runs, err := r.scanRunRecords(rec.Project)
		if err != nil {
			return nil, nil, err
		}
		if liveRunIn(runs, "") {
			return nil, nil, errRunInProgress
		}
		inherited = r.settleInterrupted(rec, runs)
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
		return nil, nil, err
	}
	ar.lock = lock
	if err := ar.write(); err != nil {
		_ = os.Remove(ar.lockPath)
		_ = lock.Unlock()
		return nil, nil, err
	}
	r.runs.Store(ar.rec.ID, ar)
	return ar, inherited, nil
}

// write saves the record. The caller holds ar.mu, or owns ar exclusively.
func (ar *activeRun) write() error {
	return saveRecordFile(ar.recordPath, &ar.rec, ar.runner.config.FileMode())
}

// saveRecordFile saves a record atomically (a temporary file renamed into
// place). Unlike global.AtomicWrite it never creates a directory: if the runs
// directory has vanished, the write fails rather than leaving a stray project
// directory behind.
func saveRecordFile(recordPath string, rec *RunRecord, fileMode os.FileMode) error {
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal run record: %w", err)
	}
	tmp := recordPath + ".tmp"
	if err := os.Remove(tmp); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to write run record: %w", err)
	}
	if err := global.WriteFileExact(tmp, data, fileMode); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("failed to write run record: %w", err)
	}
	if err := os.Rename(tmp, recordPath); err != nil {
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

// finish removes the record and its lock file, then releases the lock. It may
// be called more than once.
func (ar *activeRun) finish() {
	if ar == nil {
		return
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	ar.finishLocked()
}

// finishLocked is finish with ar.mu held. The record goes first: a lock file
// left by a crash here is harmless, while a record without its lock file would
// look like an interrupted run.
func (ar *activeRun) finishLocked() {
	if ar.finished {
		return
	}
	logger := ar.runner.logger
	if err := os.Remove(ar.recordPath); err != nil && !os.IsNotExist(err) {
		logger.Warnf("Run %s: failed to remove run record: %v", ar.rec.ID, err)
	}
	if err := os.Remove(ar.lockPath); err != nil && !os.IsNotExist(err) {
		logger.Warnf("Run %s: failed to remove run lock file: %v", ar.rec.ID, err)
	}
	ar.unlockLocked()
}

// release saves the record and releases the lock, keeping the record: the run
// stays on disk as an interrupted run (Runner.Recover). It may be called more
// than once.
func (ar *activeRun) release() {
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if ar.finished {
		return
	}
	if err := ar.write(); err != nil {
		ar.runner.logger.Warnf("Run %s: %v", ar.rec.ID, err)
	}
	ar.unlockLocked()
}

func (ar *activeRun) unlockLocked() {
	ar.finished = true
	ar.runner.runs.Delete(ar.rec.ID)
	if err := ar.lock.Unlock(); err != nil {
		ar.runner.logger.Warnf("Run %s: failed to release run lock: %v", ar.rec.ID, err)
	}
}

// end is the one exit of every recorded run, called when its work and its
// completion notifications are done. A run with notifications still awaiting
// the host's confirmation keeps its record and lock (state awaiting delivery)
// until confirm has seen the last of them. A run given up keeps its record,
// unlocked, so it is still seen as interrupted; any other run is finished.
func (ar *activeRun) end() {
	if ar == nil {
		return
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if ar.finished {
		return
	}
	ar.ended = true
	if len(ar.rec.Outbox) > 0 {
		if ar.rec.State == global.RunStateRunning {
			ar.rec.State = global.RunStateAwaitingDelivery
		}
		if err := ar.write(); err != nil {
			ar.runner.logger.Warnf("Run %s: %v", ar.rec.ID, err)
		}
		return
	}
	ar.closeLocked()
}

// closeLocked ends a run whose work is over and has nothing left to deliver.
func (ar *activeRun) closeLocked() {
	if ar.rec.State != global.RunStateGivenUp {
		ar.finishLocked()
		return
	}
	if err := ar.write(); err != nil {
		ar.runner.logger.Warnf("Run %s: %v", ar.rec.ID, err)
	}
	ar.unlockLocked()
}

// deliveryState returns what deliverCompletions needs from the record.
func (ar *activeRun) deliveryState() (runID string, resumes int, confirm bool, outbox map[string]json.RawMessage) {
	if ar == nil {
		return "", 0, false, nil
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	outbox = make(map[string]json.RawMessage, len(ar.rec.Outbox))
	for k, v := range ar.rec.Outbox {
		outbox[k] = v
	}
	return ar.rec.ID, ar.rec.Resumes, ar.rec.ConfirmDelivery, outbox
}

// addOutbox records a notification about to be handed to the host, so it is
// handed over again after a restart until the host confirms it.
func (ar *activeRun) addOutbox(path string, payload json.RawMessage) {
	ar.update(func(rec *RunRecord) {
		if rec.Outbox == nil {
			rec.Outbox = make(map[string]json.RawMessage)
		}
		rec.Outbox[path] = payload
	})
}

// confirm records that the host has stored the notification for task set
// path. Once the run has ended and nothing is left to confirm, the run is
// closed.
func (ar *activeRun) confirm(path string) bool {
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if ar.finished {
		return false
	}
	if _, ok := ar.rec.Outbox[path]; !ok {
		return false
	}
	delete(ar.rec.Outbox, path)
	if len(ar.rec.Outbox) == 0 {
		ar.rec.Outbox = nil
	}
	if ar.ended && len(ar.rec.Outbox) == 0 {
		ar.closeLocked()
		return true
	}
	if err := ar.write(); err != nil {
		ar.runner.logger.Warnf("Run %s: %v", ar.rec.ID, err)
	}
	return true
}

// Delivered tells the runner that the host has stored the completion
// notification for task set path of run runID in project (the project,
// run_id and path of the notification's payload). Only runs started with
// ConfirmDelivery wait for it; once every notification of such a run is
// confirmed its record is removed. A notification not confirmed before a
// restart is handed over again by Runner.Recover. An unknown run or path is
// ignored: the confirmation came late, or twice.
func (r *Runner) Delivered(project, runID, path string) {
	v, ok := r.runs.Load(runID)
	if !ok {
		r.logger.Debugf("Delivered: run %s of project %s is not held by this process", runID, project)
		return
	}
	ar := v.(*activeRun)
	if ar.project() != project {
		r.logger.Warnf("Delivered: run %s belongs to project %s, not %s", runID, ar.project(), project)
		return
	}
	if !ar.confirm(path) {
		r.logger.Debugf("Delivered: run %s has no notification awaiting confirmation for task set %s", runID, path)
	}
}

func (ar *activeRun) project() string {
	ar.mu.Lock()
	defer ar.mu.Unlock()
	return ar.rec.Project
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
	return liveRunIn(runs, ""), nil
}

// liveRunIn reports whether runs holds a live run (not a dispatch) that is
// running, other than the one with id except. A live record in another state
// is a finished run awaiting delivery confirmations, or an interrupted run a
// Runner.Recover is looking at: neither is running tasks.
func liveRunIn(runs []scannedRun, except string) bool {
	for _, s := range runs {
		if s.Live && s.Record.Kind == global.RunKindRun && s.Record.State == global.RunStateRunning && s.Record.ID != except {
			return true
		}
	}
	return false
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
