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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/google/uuid"

	"go.bison9.com/maestro/global"
	"go.bison9.com/maestro/internal/runlock"
	"go.bison9.com/maestro/llm"
	"go.bison9.com/maestro/projects"
	"go.bison9.com/maestro/tasks"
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
	// Notified lists the task sets whose completion this run has handed to
	// its caller, so that a resumed run does not tell it twice.
	Notified []string `json:"notified,omitempty"`
	// Supersedes lists the interrupted runs this run took task sets over
	// from: those sets are in TaskSets, and are taken out of the other run's
	// record, which is removed once it owes nothing (by this run, or by
	// Runner.Recover if this run stopped first).
	Supersedes []string `json:"supersedes,omitempty"`
	// CreatedTaskSet: the dispatch has created its task set (a dispatch
	// whose record lacks it stopped before, and never started).
	CreatedTaskSet bool `json:"created_task_set,omitempty"`
	// Stopping: task_stop asked the running run to stop (Runner.Stop); it
	// starts nothing more and ends once the calls it has out are back.
	Stopping bool `json:"stopping,omitempty"`
	// WorkOver: the run's work is over and it is reporting (endWork); a stop
	// asked now changes nothing.
	WorkOver bool `json:"work_over,omitempty"`
}

// heldRuns holds every activeRun whose lock is held in this process, by
// record path, whichever Runner holds it: a host may replace its Runner (for
// a configuration change) while the old one still has runs awaiting delivery,
// and Delivered must reach them through the new one.
var heldRuns sync.Map // record path -> *activeRun

// runStart is what startRun found besides the new run's record.
type runStart struct {
	// covered are the interrupted runs the new run takes task sets over from
	// (TaskSets narrowed to those), once it has recorded them
	// (commitTaskSets, then takeOver). Until then they stay as they were, so
	// a run that is refused or stops while starting loses nothing they owed.
	covered []RunRecord
	// busySets are the task sets of dispatches, running or interrupted, that
	// the new run does not take over: they are not its to execute.
	busySets []string
	// taskSets are the task sets under the new run's path, listed under the
	// start lock, so that a dispatch is either in busySets or not yet listed.
	taskSets *tasks.TaskSetListResult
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

	// Stopping (task_stop), for a run executing in this process: see
	// watchStop. stopCh is closed when a stop is asked; cancel aborts the
	// run's model calls for a forced stop; workOver: a stop asked now changes
	// nothing (endWork).
	stopCh    chan struct{}
	watchDone chan struct{}
	cancel    context.CancelFunc
	stopping  bool
	forced    bool
	workOver  bool
}

// runsDir returns the directory holding a project's run records.
func (r *Runner) runsDir(project string) string {
	return filepath.Join(r.config.ProjectsDir(), project, global.RunsDir)
}

// ProjectName returns the name of project's directory, which is the name
// Maestro gives the project in its run records, completion notifications and
// RunInfo. It differs from project only on a filesystem that ignores letter
// case, when the caller spelled the name differently. It fails if project is
// not a valid project name or does not exist.
func (r *Runner) ProjectName(project string) (string, error) {
	if !r.tasks.ProjectExists(project) {
		return "", fmt.Errorf("project not found: %s", project)
	}
	dir := r.config.ProjectsDir()
	want, err := os.Stat(filepath.Join(dir, project))
	if err != nil {
		return "", fmt.Errorf("project not found: %s", project)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("failed to read projects directory: %w", err)
	}
	for _, e := range entries {
		if e.Name() == project {
			return project, nil
		}
	}
	for _, e := range entries {
		if !e.IsDir() || projects.ValidateName(e.Name()) != nil {
			continue
		}
		if info, err := os.Stat(filepath.Join(dir, e.Name())); err == nil && os.SameFile(want, info) {
			return e.Name(), nil
		}
	}
	return "", fmt.Errorf("project not found: %s", project)
}

// startRun creates the record for a new run or dispatch and takes its lock,
// under the project's start lock. The start lock makes "no live run" and
// "create my record" one step for every process sharing the directory, and
// keeps a project from being renamed or deleted in between (see
// projects.Service.Rename). For a run (not a dispatch) it returns
// errRunInProgress if another live run exists for the project.
//
// A new run also settles the interrupted runs it finds: each is normalised
// (normaliseInterrupted) before the run looks for eligible tasks, and those
// it takes task sets from (takenSets) are returned in runStart.covered, for
// the run to take over once it is committed. The task sets under the run's
// path are listed here too. State and the start times are filled in here,
// and ID unless the caller chose it (RunRequest.RunID): a chosen id must be
// a UUID in canonical form that no record of the project has.
func (r *Runner) startRun(rec RunRecord) (*activeRun, runStart, error) {
	var start runStart
	dir := r.runsDir(rec.Project)
	startLock, err := runlock.LockStart(filepath.Dir(dir), r.config.DirMode(), r.config.FileMode())
	if err != nil {
		return nil, start, err
	}
	defer func() { _ = startLock.Unlock() }()

	if rec.Kind == global.RunKindRun {
		runs, err := r.scanRunRecords(rec.Project)
		if err != nil {
			return nil, start, err
		}
		if liveRunIn(runs, "") {
			return nil, start, errRunInProgress
		}
		start.covered = r.settleInterrupted(rec, runs)
		for _, s := range runs {
			if s.Record.Kind == global.RunKindDispatch && s.Record.Path != "" &&
				!slices.ContainsFunc(start.covered, func(c RunRecord) bool { return c.ID == s.Record.ID }) {
				start.busySets = append(start.busySets, s.Record.Path)
			}
		}
		if start.taskSets, err = r.tasks.ListTaskSets(rec.Project, rec.Path); err != nil {
			return nil, start, fmt.Errorf("failed to list task sets: %w", err)
		}
	}

	if rec.ID == "" {
		rec.ID = uuid.New().String()
	} else if err := r.checkNewRunID(dir, rec.ID); err != nil {
		return nil, start, err
	}
	now := time.Now()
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
		return nil, start, err
	}
	ar.lock = lock
	if err := ar.write(); err != nil {
		_ = os.Remove(ar.lockPath)
		_ = lock.Unlock()
		return nil, start, err
	}
	heldRuns.Store(ar.recordPath, ar)
	return ar, start, nil
}

// checkNewRunID refuses id for a new run unless it is a UUID in canonical
// form (as uuid.New gives) and no record in dir has it.
func (r *Runner) checkNewRunID(dir, id string) error {
	if parsed, err := uuid.Parse(id); err != nil || parsed.String() != id {
		return fmt.Errorf("invalid run id %q: must be a UUID in canonical form", id)
	}
	_, err := os.Lstat(filepath.Join(dir, id+global.RunRecordSuffix))
	if err == nil {
		return fmt.Errorf("run id %s is already in use", id)
	}
	if !os.IsNotExist(err) {
		return fmt.Errorf("failed to check run id %s: %w", id, err)
	}
	return nil
}

// commitTaskSets records the task sets the run owes a completion and the
// interrupted runs it replaces, in one write. It fails rather than let the
// run go on without them on disk: only then may the replaced records go.
func (ar *activeRun) commitTaskSets(paths, supersedes []string) error {
	return ar.tryUpdate(func(rec *RunRecord) {
		rec.TaskSets = paths
		rec.Supersedes = supersedes
	})
}

// tryUpdate applies fn to the record and saves it. If the save fails the
// record is left as it was, and the error is returned.
func (ar *activeRun) tryUpdate(fn func(rec *RunRecord)) error {
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if ar.finished {
		return fmt.Errorf("run %s has ended", ar.rec.ID)
	}
	old := ar.rec
	fn(&ar.rec)
	if err := ar.write(); err != nil {
		ar.rec = old
		return err
	}
	return nil
}

// takeOver takes the task sets the run has taken over (its record's
// TaskSets, committed by commitTaskSets) out of the records of the
// interrupted runs ids, and removes each record that owes nothing more. A
// record whose lock is taken meanwhile is left: Runner.Recover settles it
// later, seeing it named in this run's Supersedes, and so does takeOverAtEnd.
func (r *Runner) takeOver(ar *activeRun, ids []string) {
	if len(ids) == 0 {
		return
	}
	rec := ar.record()
	project := rec.Project
	dir := r.runsDir(project)
	startLock, err := runlock.LockStart(filepath.Dir(dir), r.config.DirMode(), r.config.FileMode())
	if err != nil {
		r.logger.Warnf("Supersede: project %s: %v", project, err)
		return
	}
	defer func() { _ = startLock.Unlock() }()
	for _, id := range ids {
		recordPath := filepath.Join(dir, id+global.RunRecordSuffix)
		if _, err := os.Stat(recordPath); os.IsNotExist(err) {
			continue // removed already
		}
		lockPath := runlock.LockPath(recordPath)
		// A check of the lock (runlock.Held) holds it for an instant: try a
		// few times before leaving the record to Runner.Recover.
		var lock *flock.Flock
		for try := 0; try < 20 && lock == nil; try++ {
			if try > 0 {
				time.Sleep(10 * time.Millisecond)
			}
			lock, err = runlock.TryTake(lockPath, r.config.FileMode())
			if err != nil {
				break
			}
		}
		if err != nil || lock == nil {
			r.logger.Warnf("Supersede: run %s of project %s left for Recover: lock not free (%v)", id, project, err)
			continue
		}
		r.giveSetsOnDisk(project, recordPath, lockPath, id, rec.TaskSets)
		_ = lock.Unlock()
	}
}

// giveSetsOnDisk applies giveSets to the record at recordPath, whose lock the
// caller holds: the record is removed if it owes nothing more, or saved
// without the task sets taken over.
func (r *Runner) giveSetsOnDisk(project, recordPath, lockPath, id string, sets []string) {
	data, err := os.ReadFile(recordPath)
	if err != nil {
		return
	}
	var old RunRecord
	if err := json.Unmarshal(data, &old); err != nil {
		r.logger.Warnf("Supersede: run record %s: %v", filepath.Base(recordPath), err)
		return
	}
	changed, gone := giveSets(&old, sets)
	switch {
	case gone:
		r.removeSuperseded(project, recordPath, lockPath, id)
	case changed:
		if err := saveRecordFile(recordPath, &old, r.config.FileMode()); err != nil {
			r.logger.Warnf("Supersede: run %s: %v", id, err)
			return
		}
		r.logger.Infof("Interrupted run %s of project %s: task sets taken over by a new run; it keeps %v", id, project, old.TaskSets)
		r.logToProject(project, fmt.Sprintf("Interrupted run %s: some of its task sets were taken over by a new run; it keeps %s",
			shortRunID(id), strings.Join(old.TaskSets, ", ")))
	}
}

// settleSupersedes settles, as a record ends, the interrupted runs it took
// task sets over from (Supersedes) that were not settled yet: once its record
// is gone nothing would say so. Every path that ends a record calls it, or
// takeOverAtEnd.
func (r *Runner) settleSupersedes(ar *activeRun) {
	if ar == nil {
		return
	}
	r.takeOver(ar, ar.record().Supersedes)
}

// heldTakeOverWait bounds how long takeOverAtEnd waits for an interrupted
// run's record that a Runner.Recover holds.
const heldTakeOverWait = 30 * time.Second

// takeOverAtEnd settles, as the run ends, the interrupted runs whose task
// sets it took over or worked in: those it took over that takeOver could not
// settle when it started, and those it could not take over then because a
// Runner.Recover was looking at them (their record locked), whose tasks in
// this run's task sets it has done since and reported on. Once this run's
// record is gone nothing would say so, and they must not report those sets
// again. Each is named in Supersedes first, so a stop in between leaves it
// to Runner.Recover.
//
// A record a Recover still holds (live, but not running and owing no
// notification: the host is being asked about it) is waited for, up to
// heldTakeOverWait, without the start lock. The wait ends: while this run's
// record is there and running, every path of that Recover sees a run running
// and releases the record (runBlocking), and Recover takes the start lock
// only for short steps.
func (r *Runner) takeOverAtEnd(ar *activeRun) {
	rec := ar.record()
	ids := slices.Clone(rec.Supersedes)
	var held []string
	if runs, err := r.scanRunRecords(rec.Project); err == nil {
		for _, s := range runs {
			other := s.Record
			if (s.Live && other.State == global.RunStateRunning) || other.ID == rec.ID || other.Kind != global.RunKindRun ||
				len(other.Outbox) > 0 || slices.Contains(ids, other.ID) || (rec.Type != "" && rec.Type != other.Type) {
				continue
			}
			if slices.ContainsFunc(other.TaskSets, func(p string) bool { return slices.Contains(rec.TaskSets, p) }) {
				ids = append(ids, other.ID)
				if s.Live {
					held = append(held, other.ID)
				}
			}
		}
	}
	if len(ids) > len(rec.Supersedes) {
		if err := ar.tryUpdate(func(rec *RunRecord) { rec.Supersedes = ids }); err != nil {
			r.logger.Warnf("Run %s: %v", rec.ID, err)
			return
		}
	}
	for _, id := range held {
		r.takeOverHeld(rec, id)
	}
	r.takeOver(ar, ids)
}

// takeOverHeld waits for the lock of interrupted run id, held by a Recover,
// then takes the task sets of rec out of its record (giveSetsOnDisk).
func (r *Runner) takeOverHeld(rec RunRecord, id string) {
	dir := r.runsDir(rec.Project)
	recordPath := filepath.Join(dir, id+global.RunRecordSuffix)
	lockPath := runlock.LockPath(recordPath)
	var lock *flock.Flock
	for deadline := time.Now().Add(heldTakeOverWait); ; {
		var err error
		if lock, err = runlock.TryTake(lockPath, r.config.FileMode()); err != nil {
			r.logger.Warnf("Supersede: run %s of project %s: %v", id, rec.Project, err)
			return
		}
		if lock != nil {
			break
		}
		if time.Now().After(deadline) {
			r.logger.Warnf("Supersede: run %s of project %s left: its record stayed locked", id, rec.Project)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	defer func() { _ = lock.Unlock() }()
	startLock, err := runlock.LockStart(filepath.Dir(dir), r.config.DirMode(), r.config.FileMode())
	if err != nil {
		r.logger.Warnf("Supersede: project %s: %v", rec.Project, err)
		return
	}
	defer func() { _ = startLock.Unlock() }()
	if _, err := os.Stat(recordPath); err == nil {
		r.giveSetsOnDisk(rec.Project, recordPath, lockPath, id, rec.TaskSets)
	}
}

// removeSuperseded removes the record and lock file of an interrupted run
// another run has taken over. The caller holds its lock.
func (r *Runner) removeSuperseded(project, recordPath, lockPath, id string) {
	if err := os.Remove(recordPath); err != nil && !os.IsNotExist(err) {
		r.logger.Warnf("Run %s: failed to remove superseded run record: %v", id, err)
		return
	}
	_ = os.Remove(lockPath)
	r.logger.Infof("Interrupted run %s of project %s superseded by a new run", id, project)
	r.logToProject(project, fmt.Sprintf("Interrupted run %s superseded by a new run", shortRunID(id)))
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
	// After the record: a stop request written meanwhile (Runner.Stop) sees
	// the record gone and removes its own.
	_ = os.Remove(stopMarkerPath(ar.recordPath))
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
	ar.closeWatchLocked()
	heldRuns.CompareAndDelete(ar.recordPath, ar)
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
	ar.closeWatchLocked()
	if len(ar.rec.Outbox) > 0 {
		if ar.rec.State != global.RunStateGivenUp {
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
func (ar *activeRun) deliveryState() (runID string, resumes int, confirm bool, outbox map[string]json.RawMessage, notified []string) {
	if ar == nil {
		return "", 0, false, nil, nil
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	outbox = make(map[string]json.RawMessage, len(ar.rec.Outbox))
	for k, v := range ar.rec.Outbox {
		outbox[k] = v
	}
	return ar.rec.ID, ar.rec.Resumes, ar.rec.ConfirmDelivery, outbox, slices.Clone(ar.rec.Notified)
}

// markNotified records that the run has handed its completion for task set
// path to its caller.
func (ar *activeRun) markNotified(path string) {
	ar.update(func(rec *RunRecord) {
		if !slices.Contains(rec.Notified, path) {
			rec.Notified = append(rec.Notified, path)
		}
	})
}

// addOutbox records a notification about to be handed to the host, so it is
// handed over again after a restart until the host confirms it. The task set
// counts as reported on from then: it is never built a second time.
func (ar *activeRun) addOutbox(path string, payload json.RawMessage) {
	ar.update(func(rec *RunRecord) {
		if rec.Outbox == nil {
			rec.Outbox = make(map[string]json.RawMessage)
		}
		rec.Outbox[path] = payload
		if !slices.Contains(rec.Notified, path) {
			rec.Notified = append(rec.Notified, path)
		}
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
	if (ar.ended || ar.rec.State == global.RunStateAwaitingDelivery) && len(ar.rec.Outbox) == 0 {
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
// restart is handed over again by Runner.Recover, and needs a confirmation
// of its own: call Delivered for every notification handed over, a repeat
// included. Until then the run keeps its record and lock, and the project
// cannot be renamed or deleted.
//
// Any Runner on the same base directory may be told: the run is found by its
// record, whichever Runner of this process holds it, or on disk if its
// process stopped. A run held by another live process cannot be confirmed
// from here; it is handed over again after that process restarts. An unknown
// run or path is ignored: the confirmation came late, or twice.
func (r *Runner) Delivered(project, runID, path string) {
	if err := projects.ValidateName(project); err != nil {
		r.logger.Warnf("Delivered: %q is not a project name", project)
		return
	}
	if runID == "" || strings.ContainsAny(runID, `/\`) || strings.Contains(runID, "..") {
		r.logger.Warnf("Delivered: %q is not a run id", runID)
		return
	}
	recordPath := filepath.Join(r.runsDir(project), runID+global.RunRecordSuffix)
	if r.confirmHeld(recordPath, runID, path) {
		return
	}
	r.confirmOnDisk(project, recordPath, path)
}

// confirmHeld confirms through the record's activeRun when this process holds
// it. It returns false when none does (any more): the record is then on disk.
func (r *Runner) confirmHeld(recordPath, runID, path string) bool {
	v, ok := heldRuns.Load(recordPath)
	if !ok {
		return false
	}
	ar := v.(*activeRun)
	if ar.confirm(path) {
		return true
	}
	ar.mu.Lock()
	released := ar.finished
	ar.mu.Unlock()
	if released {
		return false
	}
	r.logger.Debugf("Delivered: run %s has no notification awaiting confirmation for task set %s", runID, path)
	return true
}

// confirmOnDisk confirms the notification for task set path of a run whose
// process stopped, through its record: the run is claimed like Recover does,
// and closed if nothing is left to confirm and its work was over.
func (r *Runner) confirmOnDisk(project, recordPath, path string) {
	if _, err := os.Stat(recordPath); err != nil {
		r.logger.Debugf("Delivered: no run record %s", filepath.Base(recordPath))
		return
	}
	startLock, err := runlock.LockStart(filepath.Dir(r.runsDir(project)), r.config.DirMode(), r.config.FileMode())
	if err != nil {
		r.logger.Warnf("Delivered: project %s: %v", project, err)
		return
	}
	defer func() { _ = startLock.Unlock() }()
	// A Recover of this process may have claimed it since the caller looked.
	if r.confirmHeld(recordPath, filepath.Base(recordPath), path) {
		return
	}
	ar := r.claimRecord(recordPath)
	if ar == nil {
		r.logger.Debugf("Delivered: run record %s is held by a live process", filepath.Base(recordPath))
		return
	}
	ar.mu.Lock()
	ar.ended = ar.rec.State == global.RunStateAwaitingDelivery || ar.rec.State == global.RunStateGivenUp
	ar.mu.Unlock()
	if !ar.confirm(path) {
		r.logger.Debugf("Delivered: run %s has no notification awaiting confirmation for task set %s", ar.rec.ID, path)
	}
	ar.release()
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
// A call a forced stop cut off returns errCallAborted and stays in flight:
// the run gives it back as it ends (giveBackAborted). A call that failed as
// the stop cancelled it (a killed process exits non-zero) counts as cut off.
func (r *Runner) dispatchTask(ctx context.Context, taskUUID, stage string, req *llm.DispatchRequest) (*llm.DispatchResult, error) {
	ar := activeRunFrom(ctx)
	ar.setInFlight(taskUUID, stage)
	res, err := r.llm.Dispatch(ctx, req)
	if callAborted(ctx) && (err != nil || res == nil || res.ExitCode != 0 || res.ProviderReportedError()) {
		return nil, errCallAborted
	}
	ar.clearInFlight(taskUUID)
	return res, err
}
