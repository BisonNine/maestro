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
	"time"

	"go.bison9.com/maestro/global"
	"go.bison9.com/maestro/internal/runlock"
	"go.bison9.com/maestro/projects"
	"go.bison9.com/maestro/tasks"
)

// RunInfo describes an interrupted run to the host (RecoverOptions.Attach),
// so that it can find the caller again.
type RunInfo struct {
	ID            string
	Kind          string // global.RunKindRun or global.RunKindDispatch
	Project       string
	Path          string
	Target        json.RawMessage // the run's RunRequest.Target or DispatchRequest.Target
	Resumes       int             // times it has been resumed so far
	StartedAt     time.Time
	LastStartedAt time.Time // when it was started or last resumed
}

// Attachment is what the host gives Recover for an interrupted run.
type Attachment struct {
	// Ctx carries the values the host's dispatcher reads (as the tool call's
	// context did when the run was started); nil means context.Background().
	Ctx context.Context
	// Notify receives the run's completion callbacks, synchronously. A run
	// resumed with nil Notify finishes but tells nobody. A run that already
	// owes notifications (awaiting confirmation, a give-up notice, or the
	// completion of a run at its resume limit whose work was all done) is
	// neither resumed nor given up without one: it is kept, unlocked, for a
	// later Recover that gives one.
	Notify CompletionSink
	// Abandon, when not empty, stops the run from being resumed: it stays
	// interrupted with this as its reason, and nobody is told.
	Abandon string
}

// RecoverOptions configures Runner.Recover.
type RecoverOptions struct {
	// Resume continues interrupted runs. When false, Recover only marks them
	// interrupted, as task_status shows; a task_run covering one continues
	// its tasks.
	Resume bool
	// MaxResumes is how many times a run is resumed; at its next
	// interruption it is given up and its callers are told (event
	// "interrupted"). 0 means global.DefaultMaxRunResumes.
	MaxResumes int
	// ResumeDelay is the least time between a run's last start and its
	// resume; until then the run waits (state resume_pending).
	ResumeDelay time.Duration
	// Attach is asked, for each run Recover would resume or give up, for the
	// context and the callback sink to use; nil gives the zero Attachment.
	Attach func(RunInfo) Attachment
}

// Reasons a run is not resumed, shown in task_status and the project log.
const (
	reasonResumeOff = "automatic resume is off; call task_run to continue"
	reasonCancelled = "the project is cancelled"
)

// resumeOffReason is the reason an interrupted run or dispatch is not resumed
// when resume is off: a dispatch is continued only by a task_run naming its
// path.
func resumeOffReason(rec *RunRecord) string {
	if rec.Kind == global.RunKindDispatch {
		return "automatic resume is off; " + continueHint(rec)
	}
	return reasonResumeOff
}

// continueHint tells how to continue the interrupted run rec by hand: a
// dispatch is continued only by a task_run naming its path.
func continueHint(rec *RunRecord) string {
	if rec.Kind == global.RunKindDispatch {
		return fmt.Sprintf("call task_run with path %q to continue", rec.Path)
	}
	return "call task_run to continue"
}

// runBlocking reports whether runs holds a live run that rec must wait for
// before it is normalised, resumed or given up: for a run, any running run of
// its project; for a dispatch, only a running run naming its path, the one
// run that may take it over (takenSets). Other runs leave a dispatch's task
// set alone (runStart.busySets), so a dispatch is concurrent with them.
func runBlocking(runs []scannedRun, rec *RunRecord) bool {
	if rec.Kind != global.RunKindDispatch {
		return liveRunIn(runs, rec.ID)
	}
	return slices.ContainsFunc(runs, func(s scannedRun) bool {
		return s.Live && s.Record.Kind == global.RunKindRun && s.Record.State == global.RunStateRunning && s.Record.Path == rec.Path
	})
}

// Recover looks for runs and dispatches whose process stopped while they were
// in progress (a run record whose lock nobody holds) in every project, and
// settles each:
//
//   - The first time a run is found, the model calls it had out are given
//     back: a call cut off by the stop does not count against the task's
//     max_worker or max_qa, and a QA or revision step left half done is set
//     to run again (normaliseInterrupted).
//   - Without opts.Resume, for a cancelled project, or when Attach abandons
//     it, the run stays interrupted, with the reason, and nobody is told.
//   - At its resume limit it is given up: its callers are told (event
//     "interrupted") and it stays interrupted. If its tasks were all done
//     (it stopped while reporting) it sends its normal completion instead.
//   - Inside opts.ResumeDelay it waits.
//   - Otherwise it is resumed where it stopped: tasks still waiting run
//     again, and the callers are told when it ends, as for any run.
//
// A run that had finished but whose completion notifications the host never
// confirmed (ConfirmDelivery) has them handed over again.
//
// Notifications are handed over at least once: a stop after one was handed
// over but before that was recorded hands it over again (same run id and
// path). Attach and Notify are called on the goroutine calling Recover (for
// give-up notices and notifications handed over again), and Attach on every
// call while a run waits out ResumeDelay, with the run's record locked.
//
// Recover is idempotent and returns once every run it resumes has started.
// It is safe to call on every tick of a host's supervisor and from several
// processes sharing a base directory at once: a run is claimed by taking its
// lock, so only one of them acts on it, and a run is not resumed while
// another run of its project is running.
func (r *Runner) Recover(opts RecoverOptions) {
	if opts.MaxResumes <= 0 {
		opts.MaxResumes = global.DefaultMaxRunResumes
	}
	entries, err := os.ReadDir(r.config.ProjectsDir())
	if err != nil {
		if !os.IsNotExist(err) {
			r.logger.Warnf("Recover: %v", err)
		}
		return
	}
	for _, e := range entries {
		// A directory whose name is not a project name is no project's.
		if !e.IsDir() || projects.ValidateName(e.Name()) != nil {
			continue
		}
		project := e.Name()
		records, err := os.ReadDir(r.runsDir(project))
		if err != nil {
			continue
		}
		for _, f := range records {
			if f.IsDir() || !strings.HasSuffix(f.Name(), global.RunRecordSuffix) {
				continue
			}
			r.recoverRecord(project, filepath.Join(r.runsDir(project), f.Name()), opts)
		}
	}
}

// recoverRecord settles the run record at recordPath, if its run is dead.
func (r *Runner) recoverRecord(project, recordPath string, opts RecoverOptions) {
	// A run that is live is left alone; this check needs no start lock.
	if held, err := runlock.Held(runlock.LockPath(recordPath)); err != nil || held {
		if err != nil {
			r.logger.Warnf("Recover: %v", err)
		}
		return
	}

	startLock, err := runlock.LockStart(filepath.Dir(r.runsDir(project)), r.config.DirMode(), r.config.FileMode())
	if err != nil {
		if !errors.Is(err, runlock.ErrProjectGone) {
			r.logger.Warnf("Recover: project %s: %v", project, err)
		}
		return
	}
	ar := r.claimRecord(recordPath)
	if ar == nil {
		_ = startLock.Unlock()
		return
	}
	next := r.prepareRecovery(ar, project, opts)
	_ = startLock.Unlock()

	switch next {
	case recoverResend:
		r.resendCompletions(ar, opts)
	case recoverGiveUp:
		if att := r.attach(ar, opts); att.Abandon == "" {
			r.giveUp(ar, att, opts)
		} else {
			ar.release()
		}
	case recoverContinue:
		r.continueRecovery(ar, opts)
	case recoverStopped:
		r.reportStopped(ar, opts)
	}
}

// What recoverRecord does with a claimed run once prepareRecovery is done.
const (
	recoverDone     = iota // released or finished: nothing more
	recoverResend          // hand over again the notifications awaiting confirmation
	recoverGiveUp          // given up before its callers were told: tell them
	recoverContinue        // give up, delay, or resume (continueRecovery)
	recoverStopped         // stopped by task_stop: tell its callers (reportStopped)
)

// attach asks the host about a claimed run (RecoverOptions.Attach).
func (r *Runner) attach(ar *activeRun, opts RecoverOptions) Attachment {
	if opts.Attach == nil {
		return Attachment{}
	}
	return opts.Attach(ar.info())
}

// claimRecord takes the lock of the dead run at recordPath and reads its
// record. It returns nil if the run is live, or its record is gone. The caller
// holds the project's start lock, so no run is being started meanwhile.
func (r *Runner) claimRecord(recordPath string) *activeRun {
	if _, err := os.Stat(recordPath); err != nil {
		return nil
	}
	lockPath := runlock.LockPath(recordPath)
	lock, err := runlock.TryTake(lockPath, r.config.FileMode())
	if err != nil {
		r.logger.Warnf("Recover: %v", err)
		return nil
	}
	if lock == nil {
		return nil // taken by a live run, or by another Recover
	}
	data, err := os.ReadFile(recordPath)
	if err != nil {
		// The run ended in between (its record goes first): the lock file,
		// which this may have recreated, belongs to nothing.
		_ = os.Remove(lockPath)
		_ = lock.Unlock()
		return nil
	}
	var rec RunRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		r.logger.Warnf("Recover: run record %s: %v", filepath.Base(recordPath), err)
		_ = lock.Unlock()
		return nil
	}
	rec.ID = strings.TrimSuffix(filepath.Base(recordPath), global.RunRecordSuffix)
	ar := &activeRun{runner: r, rec: rec, recordPath: recordPath, lockPath: lockPath, lock: lock}
	heldRuns.Store(recordPath, ar)
	return ar
}

// prepareRecovery does the part of settling a claimed run that needs the
// project's start lock: normalising it, and the decisions that need no host.
// It returns what is left to do (recover*); for recoverDone it has released
// or finished ar.
func (r *Runner) prepareRecovery(ar *activeRun, project string, opts RecoverOptions) int {
	ar.mu.Lock()
	defer ar.mu.Unlock()
	rec := &ar.rec

	// The directory wins: a record moved with its project (renamed while the
	// run was dead) still names the old one.
	if rec.Project != project {
		r.logger.Warnf("Recover: run %s names project %s but is in %s; using %s", rec.ID, rec.Project, project, project)
		rec.Project = project
	}

	runs, err := r.scanRunRecords(project)
	if err != nil {
		r.logger.Warnf("Recover: project %s: %v", project, err)
		ar.unlockLocked()
		return recoverDone
	}
	// Taken over, wholly or in part, by a run that had not yet removed this
	// record or the task sets it took from it.
	for _, other := range runs {
		if other.Record.ID == rec.ID || !slices.Contains(other.Record.Supersedes, rec.ID) {
			continue
		}
		changed, gone := giveSets(rec, other.Record.TaskSets)
		if gone {
			ar.unlockLocked()
			r.removeSuperseded(project, ar.recordPath, ar.lockPath, rec.ID)
			return recoverDone
		}
		if changed {
			if err := ar.write(); err != nil {
				r.logger.Warnf("Recover: run %s: %v", rec.ID, err)
			}
		}
	}
	if rec.State == global.RunStateAwaitingDelivery && len(rec.Outbox) == 0 {
		ar.finishLocked() // every notification was confirmed
		return recoverDone
	}
	// Stopped by task_stop (Runner.Stop), or asked to while it ran or was
	// being recovered: it is never resumed. Moot for a run that had finished
	// or was given up.
	marker := stopMarkerPath(ar.recordPath)
	_, stopAsked := readStopMarker(marker)
	if rec.State == global.RunStateAwaitingDelivery || rec.State == global.RunStateGivenUp {
		if stopAsked {
			_ = os.Remove(marker)
		}
		stopAsked = false
	}
	// A run that saw the stop (Stopping), however far it got in ending
	// before its process stopped, is stopped too.
	stopAsked = stopAsked || rec.State == global.RunStateStopped || rec.Stopping

	if len(rec.Outbox) > 0 && (rec.State == global.RunStateAwaitingDelivery || rec.State == global.RunStateGivenUp || len(rec.TaskSets) == 0) {
		if !opts.Resume {
			ar.unlockLocked()
			return recoverDone
		}
		return recoverResend
	}
	if rec.State == global.RunStateGivenUp && (!opts.Resume || notifiedAll(rec)) {
		ar.unlockLocked() // its callers were told; it stays until a task_run covers it
		return recoverDone
	}
	if len(rec.TaskSets) == 0 {
		// Stopped before it had picked its tasks: nothing ran and nobody was
		// told it had started.
		r.logger.Infof("Recover: run %s of project %s stopped before starting any task; removed", rec.ID, project)
		ar.finishLocked()
		return recoverDone
	}
	if rec.Kind == global.RunKindDispatch && !rec.CreatedTaskSet {
		// Stopped before it created its task set: RunDispatch had not
		// returned, so nobody knows of it. A task set at its path is not its
		// own, and stays.
		r.logger.Infof("Recover: dispatch %s of project %s stopped before it created its task set; removed", rec.ID, project)
		ar.finishLocked()
		return recoverDone
	}
	if rec.Kind == global.RunKindDispatch {
		// Stopped before its task was created: RunDispatch had not returned,
		// so nobody knows of it. Its empty task set, its own, goes too.
		if ts, err := r.tasks.GetTaskSet(project, rec.Path); err == nil && len(ts.Tasks) == 0 {
			if err := r.tasks.DeleteTaskSet(project, rec.Path); err != nil {
				r.logger.Warnf("Recover: dispatch %s of project %s: %v", rec.ID, project, err)
				ar.unlockLocked()
				return recoverDone
			}
			r.logger.Infof("Recover: dispatch %s of project %s stopped before its task was created; removed", rec.ID, project)
			ar.finishLocked()
			return recoverDone
		}
	}

	if runBlocking(runs, rec) {
		ar.unlockLocked() // settled once the running run has ended
		return recoverDone
	}
	if stopAsked {
		return r.prepareStopped(ar, project)
	}
	if rec.State == global.RunStateGivenUp {
		// Stopped before telling all its callers. Not while a run is running:
		// that run may be taking it over.
		return recoverGiveUp
	}
	if !r.anyTaskSetExists(project, rec.TaskSets) {
		r.logger.Infof("Recover: run %s of project %s removed: its task sets no longer exist", rec.ID, project)
		r.logToProject(project, fmt.Sprintf("Interrupted run %s removed: its task sets no longer exist", shortRunID(rec.ID)))
		ar.finishLocked()
		return recoverDone
	}

	if rec.InterruptedAt == nil && !r.normaliseInterrupted(project, rec, ar.write) {
		ar.unlockLocked()
		return recoverDone
	}
	if !opts.Resume {
		r.setNotResumedLocked(ar, resumeOffReason(rec), 0)
		ar.unlockLocked()
		return recoverDone
	}
	if proj, err := r.projects.Get(project); err == nil && proj.Status == global.ProjectStatusCancelled {
		r.setNotResumedLocked(ar, reasonCancelled, opts.MaxResumes)
		ar.unlockLocked()
		return recoverDone
	}
	return recoverContinue
}

// owedSets returns the task sets the run reports on: those in its record, and
// those whose notification awaits the host's confirmation although the set
// was taken out of the record since (reset or deleted, WithTaskSetIdle).
func owedSets(rec RunRecord) []string {
	sets := slices.Clone(rec.TaskSets)
	extra := make([]string, 0, len(rec.Outbox))
	for path := range rec.Outbox {
		if !slices.Contains(sets, path) {
			extra = append(extra, path)
		}
	}
	slices.Sort(extra)
	return append(sets, extra...)
}

// notifiedAll reports whether the run has reported on every task set it owes.
func notifiedAll(rec *RunRecord) bool {
	for _, path := range rec.TaskSets {
		if !slices.Contains(rec.Notified, path) {
			return false
		}
	}
	return true
}

// continueRecovery gives up, delays, or resumes a claimed interrupted run.
func (r *Runner) continueRecovery(ar *activeRun, opts RecoverOptions) {
	info := ar.info()
	att := r.attach(ar, opts)

	if att.Abandon != "" {
		ar.mu.Lock()
		r.setNotResumedLocked(ar, att.Abandon, opts.MaxResumes)
		ar.unlockLocked()
		ar.mu.Unlock()
		return
	}
	if att.Notify == nil && len(ar.record().Outbox) > 0 {
		// It owes notifications awaiting confirmation: kept for a Recover
		// that can hand them over, as resendCompletions does.
		r.logger.Infof("Recover: run %s of project %s: no sink for its completion notices yet; kept", info.ID, info.Project)
		ar.release()
		return
	}
	if info.Resumes >= opts.MaxResumes {
		r.giveUp(ar, att, opts)
		return
	}
	if opts.ResumeDelay > 0 {
		if next := info.LastStartedAt.Add(opts.ResumeDelay); time.Now().Before(next) {
			ar.mu.Lock()
			ar.rec.State = global.RunStateResumePending
			ar.rec.Reason = ""
			ar.rec.MaxResumes = opts.MaxResumes
			ar.rec.NextResumeAt = &next
			ar.mu.Unlock()
			ar.release()
			return
		}
	}
	r.resume(ar, att, opts)
}

// giveUp ends an interrupted run that reached its resume limit: it stays on
// disk, interrupted, and each task set it owes a callback gets one with event
// "interrupted". A run with nothing left to do in the task sets it owes (it
// stopped while reporting) sends its normal completion instead, and ends.
//
// The decision is taken under the project's start lock: a run started while
// the host was asked (Attach) may be doing this run's tasks, and then this
// run is left for a later Recover.
//
// A run given up before it had told all its callers (no sink yet, or the
// process stopped) is given up again by the next Recover, which tells the
// rest.
func (r *Runner) giveUp(ar *activeRun, att Attachment, opts RecoverOptions) {
	rec := ar.record()
	startLock, err := runlock.LockStart(filepath.Dir(r.runsDir(rec.Project)), r.config.DirMode(), r.config.FileMode())
	if err != nil {
		r.logger.Warnf("Recover: project %s: %v", rec.Project, err)
		ar.release()
		return
	}
	runs, err := r.scanRunRecords(rec.Project)
	if err != nil || runBlocking(runs, &rec) {
		if err != nil {
			r.logger.Warnf("Recover: project %s: %v", rec.Project, err)
		}
		_ = startLock.Unlock()
		ar.release()
		return
	}
	reason := rec.Reason
	if rec.State != global.RunStateGivenUp {
		owed := rec
		owed.TaskSets = slices.DeleteFunc(slices.Clone(rec.TaskSets), func(p string) bool { return slices.Contains(rec.Notified, p) })
		_, eligible, err := r.pendingTasks(owed)
		if err == nil && len(eligible) == 0 {
			_ = startLock.Unlock()
			if att.Notify == nil {
				ar.release() // its completion is kept for a Recover that can send it
				return
			}
			r.logger.Infof("Recover: run %s of project %s had finished its tasks; reporting", rec.ID, rec.Project)
			r.deliverCompletions(rec.Project, ar, owedSets(rec), att.Notify, completionNotice{})
			r.settleSupersedes(ar)
			ar.end()
			return
		}
		reason = fmt.Sprintf("gave up after %d interrupted resumes", rec.Resumes)
		ar.update(func(rec *RunRecord) {
			rec.State = global.RunStateGivenUp
			rec.Reason = reason
			rec.MaxResumes = opts.MaxResumes
			rec.NextResumeAt = nil
		})
		rec = ar.record()
		left := 0
		if _, eligible, err := r.pendingTasks(rec); err == nil {
			left = len(eligible)
		}
		r.logger.Warnf("Recover: run %s of project %s given up: %s", rec.ID, rec.Project, reason)
		r.logToProject(rec.Project, fmt.Sprintf("%s %s not resumed: %s. %d task(s) are still waiting; %s.",
			kindWord(rec.Kind), shortRunID(rec.ID), reason, left, continueHint(&rec)))
	}
	_ = startLock.Unlock()
	r.deliverCompletions(rec.Project, ar, owedSets(rec), att.Notify, completionNotice{
		event:   callbackEventInterrupted,
		code:    callbackErrorInterrupted,
		message: reason,
	})
	ar.end()
}

// resume starts a claimed interrupted run again, unless another run of the
// project is running by now. Under the start lock, so that "no run is
// running" and "this one is" are one step, as in startRun.
func (r *Runner) resume(ar *activeRun, att Attachment, opts RecoverOptions) {
	rec := ar.record()
	isRun := rec.Kind == global.RunKindRun
	marked := false // the project is marked running in this runner
	abort := func() {
		if marked {
			r.runningProjects.Delete(rec.Project)
		}
		ar.release()
	}
	startLock, err := runlock.LockStart(filepath.Dir(r.runsDir(rec.Project)), r.config.DirMode(), r.config.FileMode())
	if err != nil {
		r.logger.Warnf("Recover: project %s: %v", rec.Project, err)
		abort()
		return
	}
	runs, err := r.scanRunRecords(rec.Project)
	if err != nil || runBlocking(runs, &rec) {
		if err != nil {
			r.logger.Warnf("Recover: project %s: %v", rec.Project, err)
		}
		_ = startLock.Unlock()
		abort()
		return
	}
	taskSetList, eligible, err := r.pendingTasks(rec)
	if err != nil {
		r.logger.Warnf("Recover: run %s of project %s: %v", rec.ID, rec.Project, err)
		_ = startLock.Unlock()
		abort()
		return
	}
	// Mark the project running in this runner once the checks have passed,
	// still under the start lock. A Run of this runner that marked it first
	// is starting (it waits for the start lock): the resume waits for the
	// next Recover.
	if isRun {
		if _, running := r.runningProjects.LoadOrStore(rec.Project, true); running {
			_ = startLock.Unlock()
			ar.release()
			return
		}
		marked = true
	}
	// The resume is counted on disk before anything runs: a run whose resumes
	// cannot be counted could be resumed for ever.
	if err := ar.tryUpdate(func(rec *RunRecord) {
		rec.Resumes++
		rec.LastStartedAt = time.Now()
		rec.State = global.RunStateRunning
		rec.Reason = ""
		rec.InterruptedAt = nil
		rec.NextResumeAt = nil
		rec.MaxResumes = opts.MaxResumes
	}); err != nil {
		r.logger.Errorf("Recover: run %s of project %s not resumed: cannot record the resume: %v", rec.ID, rec.Project, err)
		_ = startLock.Unlock()
		abort()
		return
	}
	_ = startLock.Unlock()
	rec = ar.record()

	r.logger.Infof("Recover: run %s of project %s resumed (%d of %d), %d task(s) left", rec.ID, rec.Project, rec.Resumes, opts.MaxResumes, len(eligible))
	r.logToProject(rec.Project, fmt.Sprintf("%s %s resumed after an interruption (resume %d of %d): %d task(s) left",
		kindWord(rec.Kind), shortRunID(rec.ID), rec.Resumes, opts.MaxResumes, len(eligible)))

	ctx := att.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = detachContext(ctx)

	if rec.Kind == global.RunKindDispatch {
		ts, err := r.tasks.GetTaskSet(rec.Project, rec.Path)
		if err != nil || len(ts.Tasks) != 1 {
			r.logger.Errorf("Recover: dispatch %s of project %s: task set %s does not hold its one task", rec.ID, rec.Project, rec.Path)
			r.deliverCompletions(rec.Project, ar, rec.TaskSets, att.Notify, completionNotice{})
			r.settleSupersedes(ar)
			ar.end()
			return
		}
		task := ts.Tasks[0]
		r.activeRuns.Add(1)
		go r.runDispatchExecution(withActiveRun(ctx, ar), &DispatchRequest{Project: rec.Project, Path: rec.Path}, &task, rec.Path, r.tasks.GetTask, att.Notify)
		return
	}

	billing := runBilling{explicit: rec.Billing, host: rec.HostBilling}
	params := &runExecutionParams{
		ctx: withActiveRun(withRunBilling(ctx, billing), ar),
		req: &global.RunRequest{
			Project: rec.Project, Path: rec.Path, Type: rec.Type, Parallel: rec.Parallel,
			Billing: rec.Billing, Target: rec.Target, ConfirmDelivery: rec.ConfirmDelivery,
		},
		taskSetList:   taskSetList,
		eligibleTasks: eligible,
		result:        &global.RunResult{Project: rec.Project, Path: rec.Path, TasksFound: len(eligible)},
		notify:        att.Notify,
		callbackSets:  owedSets(rec),
	}
	r.activeRuns.Add(1)
	go func() {
		defer r.activeRuns.Done()
		defer r.runningProjects.Delete(rec.Project)
		defer ar.end()
		defer r.takeOverAtEnd(ar)
		r.executeRun(params)
	}()
}

// resendCompletions hands over again the notifications of a finished run that
// the host did not confirm before the process stopped. The run then waits for
// the confirmations again.
func (r *Runner) resendCompletions(ar *activeRun, opts RecoverOptions) {
	att := r.attach(ar, opts)
	rec := ar.record()
	if att.Abandon != "" {
		r.logger.Warnf("Recover: run %s of project %s: completion notices not handed over again: %s", rec.ID, rec.Project, att.Abandon)
		ar.mu.Lock()
		ar.rec.Outbox = nil
		ar.ended = true
		ar.closeLocked()
		ar.mu.Unlock()
		return
	}
	if att.Notify == nil {
		// Still owed: kept for a Recover that can hand them over.
		r.logger.Infof("Recover: run %s of project %s: no sink for its completion notices yet; kept", rec.ID, rec.Project)
		ar.release()
		return
	}
	paths := make([]string, 0, len(rec.Outbox))
	for path := range rec.Outbox {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	r.deliverCompletions(rec.Project, ar, paths, att.Notify, completionNotice{})
	r.settleSupersedes(ar)
	ar.end()
}

// normaliseInterrupted settles the tasks of an interrupted run the first time
// it is found, before anything runs them again, so that what the stop cut off
// is neither counted nor lost:
//
//   - a QA call cut off (QA status still processing): QA invocations - 1, QA
//     status waiting, and work waiting if a revision had saved it as done;
//     QA runs again;
//   - a revision cut off (QA verdict fail, work not done, and the work
//     invocation counted for the revision not saved in the result file): work
//     invocations - 1; the revision runs again;
//   - a worker call cut off (in flight in the record when the process
//     stopped, and its result not saved): work invocations - 1.
//
// A call whose result was saved is never given back. A worker call that had
// returned but whose result was not yet saved is not in flight any more, and
// is counted. The record is saved with InterruptedAt set before any task is
// changed, so a stop in the middle can lose a refund but never repeat one.
// The caller holds the project's start lock and has checked that no run that
// may work on its tasks is running (runBlocking).
//
// It returns false, with rec as it was, if the record cannot be saved: the run
// must then be left alone, as nothing is given back without it.
func (r *Runner) normaliseInterrupted(project string, rec *RunRecord, save func() error) bool {
	before := *rec
	now := time.Now()
	rec.InterruptedAt = &now
	if rec.State == global.RunStateRunning {
		rec.State = global.RunStateInterrupted
	}
	if err := save(); err != nil {
		r.logger.Errorf("Recover: run %s of project %s left as it is: %v", rec.ID, project, err)
		*rec = before
		return false
	}
	where := ""
	if rec.Path != "" {
		where = fmt.Sprintf(", path '%s'", rec.Path)
	}
	r.logger.Warnf("Recover: run %s of project %s was interrupted", rec.ID, project)
	r.logToProject(project, fmt.Sprintf("%s interrupted: the process stopped while it was running (run %s%s).", kindWord(rec.Kind), shortRunID(rec.ID), where))

	for _, path := range rec.TaskSets {
		ts, err := r.tasks.GetTaskSet(project, path)
		if err != nil {
			continue
		}
		limits := (&taskSetLimits{r: r}).resolve(ts.Limits)
		for i := range ts.Tasks {
			r.refundInterrupted(project, &ts.Tasks[i], rec.InFlight[ts.Tasks[i].UUID], limits, "interrupted")
		}
	}

	rec.InFlight = nil
	if err := save(); err != nil {
		r.logger.Warnf("Recover: run %s: %v", rec.ID, err)
	}
	return true
}

// refundInterrupted gives back the interrupted model call of one task, if it
// has one (see normaliseInterrupted). inFlight is the stage the run record had
// it in flight at, if any; limits are its task set's. why says what cut the
// call off, for the project log: "interrupted" (the process stopped) or
// "stopped" (a forced task_stop).
func (r *Runner) refundInterrupted(project string, task *global.Task, inFlight string, limits global.Limits, why string) {
	if task.QA.Enabled && task.QA.Status == global.ExecutionStatusProcessing {
		if saved := r.savedQA(project, task.UUID); saved != nil && saved.Invocations == task.QA.Invocations {
			r.completeSavedQA(project, task, saved, limits)
			return
		}
	}
	var stage string
	var updates map[string]interface{}
	switch {
	case task.QA.Enabled && task.QA.Status == global.ExecutionStatusProcessing:
		stage = "QA"
		updates = map[string]interface{}{"qa": map[string]interface{}{
			"status":      global.ExecutionStatusWaiting,
			"invocations": max(task.QA.Invocations-1, 0),
		}}
		if task.Work.Status == global.ExecutionStatusDone {
			// QA of a revision (saved as done): the task is not finished
			// until QA has its verdict.
			updates["work"] = map[string]interface{}{"status": global.ExecutionStatusWaiting}
		}
	case task.QA.Enabled && task.QA.Status == global.ExecutionStatusDone && task.QA.Verdict == global.QAVerdictFail &&
		task.Work.Status == global.ExecutionStatusWaiting && r.savedWorkerInvocations(project, task.UUID) < task.Work.Invocations:
		stage = "a revision"
		updates = map[string]interface{}{"work": map[string]interface{}{
			"invocations": task.Work.Invocations - 1,
		}}
	case inFlight == global.RunStageWorker && task.Work.Invocations > 0 &&
		(task.Work.Status == global.ExecutionStatusWaiting || task.Work.Status == global.ExecutionStatusRetry) &&
		r.savedWorkerInvocations(project, task.UUID) < task.Work.Invocations:
		stage = "its worker call"
		updates = map[string]interface{}{"work": map[string]interface{}{
			"invocations": task.Work.Invocations - 1,
		}}
	default:
		return
	}
	if _, err := r.tasks.UpdateTask(project, task.UUID, updates); err != nil {
		r.logger.Warnf("Recover: task %d: %v", task.ID, err)
		return
	}
	r.logToProject(project, fmt.Sprintf("Task %d: %s during %s; the attempt is not counted", task.ID, why, stage))
}

// savedQA returns the QA result saved in the task's result file, or nil.
func (r *Runner) savedQA(project, taskUUID string) *global.QAResult {
	data, err := os.ReadFile(filepath.Join(r.tasks.GetResultsDir(project), taskUUID+".json"))
	if err != nil {
		return nil
	}
	var res global.TaskResult
	if err := json.Unmarshal(data, &res); err != nil || res.QA == nil || res.QA.Status != global.ExecutionStatusDone {
		return nil
	}
	return res.QA
}

// completeSavedQA records on the task the QA call whose result was saved in
// the result file before the process stopped (executeQA saves the file
// first): the call counts, and its verdict stands, as executeQA would have
// recorded it.
func (r *Runner) completeSavedQA(project string, task *global.Task, saved *global.QAResult, limits global.Limits) {
	// As executeQA, then reviseAfterQAFail at the QA limit, record it.
	workStatus, qaStatus := global.ExecutionStatusDone, global.ExecutionStatusDone
	if saved.Verdict == global.QAVerdictFail {
		if task.QA.Invocations < limits.MaxQA {
			workStatus = global.ExecutionStatusWaiting // a revision is due
		} else {
			workStatus, qaStatus = global.ExecutionStatusFailed, global.ExecutionStatusFailed
		}
	}
	if _, err := r.tasks.UpdateTask(project, task.UUID, map[string]interface{}{
		"work": map[string]interface{}{"status": workStatus},
		"qa": map[string]interface{}{
			"status":  qaStatus,
			"verdict": saved.Verdict,
		},
	}); err != nil {
		r.logger.Warnf("Recover: task %d: %v", task.ID, err)
		return
	}
	r.logToProject(project, fmt.Sprintf("Task %d: QA verdict '%s' was saved before the interruption; it stands", task.ID, saved.Verdict))
}

// savedWorkerInvocations returns the work invocation whose result is saved in
// the task's result file, or 0 if no successful work result is saved.
func (r *Runner) savedWorkerInvocations(project, taskUUID string) int {
	data, err := os.ReadFile(filepath.Join(r.tasks.GetResultsDir(project), taskUUID+".json"))
	if err != nil {
		return 0
	}
	var res global.TaskResult
	if err := json.Unmarshal(data, &res); err != nil || res.Worker.Status != global.ExecutionStatusDone {
		return 0
	}
	return res.Worker.Invocations
}

// settleInterrupted is startRun's part in recovery, for a new run (newRec)
// starting in a project; the caller holds the start lock and has checked that
// no run is running. Every interrupted run is normalised, so the new run finds
// its tasks ready to run again. Those the new run takes task sets from
// (takenSets) are returned, with TaskSets narrowed to those sets; the new run
// takes them over (the sets, then the records) only once it is committed, so
// a run refused or stopped before that leaves them as they were. A run whose
// notifications await the host's confirmation is normalised but not taken
// over: those notifications are its own.
func (r *Runner) settleInterrupted(newRec RunRecord, runs []scannedRun) []RunRecord {
	var covered []RunRecord
	for _, s := range runs {
		if s.Live {
			continue
		}
		rec := s.Record
		recordPath := filepath.Join(r.runsDir(newRec.Project), rec.ID+global.RunRecordSuffix)
		if rec.InterruptedAt == nil && rec.State != global.RunStateGivenUp && rec.State != global.RunStateAwaitingDelivery {
			if !r.normaliseInterrupted(newRec.Project, &rec, func() error {
				return saveRecordFile(recordPath, &rec, r.config.FileMode())
			}) {
				continue
			}
		}
		if len(rec.Outbox) > 0 {
			continue
		}
		if taken := takenSets(newRec, rec); len(taken) > 0 {
			rec.TaskSets = taken
			covered = append(covered, rec)
		}
	}
	return covered
}

// inheritedSets returns the task sets the interrupted runs in covered still
// owed a completion, for the run replacing them to report on. A set such a
// run had already reported on is not owed (the new run reports on it only if
// it does work in it).
func inheritedSets(covered []RunRecord) []string {
	var sets []string
	for _, rec := range covered {
		for _, path := range rec.TaskSets {
			if !slices.Contains(rec.Notified, path) && !slices.Contains(sets, path) {
				sets = append(sets, path)
			}
		}
	}
	return sets
}

// takenSets returns the task sets of the interrupted run or dispatch rec that
// a new run (newRec) takes over: for a run, those under the new run's path,
// unless the new run is limited to a type rec was not; a dispatch belongs to
// whoever dispatched it, and is taken over only by a run naming its path.
func takenSets(newRec, rec RunRecord) []string {
	if newRec.Type != "" && newRec.Type != rec.Type {
		return nil
	}
	if rec.Kind == global.RunKindDispatch {
		if newRec.Path == "" || newRec.Path != rec.Path {
			return nil
		}
		return slices.Clone(rec.TaskSets)
	}
	var taken []string
	for _, path := range rec.TaskSets {
		if strings.HasPrefix(path, newRec.Path) {
			taken = append(taken, path)
		}
	}
	return taken
}

// giveSets removes from the interrupted run rec the task sets another run
// has taken over (sets, that run's TaskSets). It reports whether anything
// changed, and whether nothing is left that rec still owes (every task set
// left was reported on), so that its record can go.
func giveSets(rec *RunRecord, sets []string) (changed, gone bool) {
	left := make([]string, 0, len(rec.TaskSets))
	for _, path := range rec.TaskSets {
		if !slices.Contains(sets, path) {
			left = append(left, path)
		}
	}
	changed = len(left) != len(rec.TaskSets)
	gone = true
	for _, path := range left {
		if !slices.Contains(rec.Notified, path) {
			gone = false
		}
	}
	if changed {
		rec.TaskSets = left
	}
	return changed, gone
}

// pendingTasks returns the task sets of an interrupted run (those it reports
// on) and their tasks it would run.
func (r *Runner) pendingTasks(rec RunRecord) (*tasks.TaskSetListResult, []*global.Task, error) {
	all, err := r.tasks.ListTaskSets(rec.Project, rec.Path)
	if err != nil {
		return nil, nil, err
	}
	list := &tasks.TaskSetListResult{}
	for _, ts := range all.TaskSets {
		if slices.Contains(rec.TaskSets, ts.Path) {
			list.TaskSets = append(list.TaskSets, ts)
		}
	}
	list.Total = len(list.TaskSets)
	eligible, _ := collectEligible(list, rec.Type)
	return list, eligible, nil
}

func (r *Runner) anyTaskSetExists(project string, paths []string) bool {
	for _, path := range paths {
		if _, err := r.tasks.GetTaskSet(project, path); err == nil {
			return true
		}
	}
	return false
}

// setNotResumedLocked leaves an interrupted run waiting with reason; the
// project log says so when the reason is new. ar.mu is held.
func (r *Runner) setNotResumedLocked(ar *activeRun, reason string, maxResumes int) {
	rec := &ar.rec
	if rec.State != global.RunStateInterrupted || rec.Reason != reason {
		r.logger.Infof("Recover: run %s of project %s not resumed: %s", rec.ID, rec.Project, reason)
		r.logToProject(rec.Project, fmt.Sprintf("%s %s not resumed: %s.", kindWord(rec.Kind), shortRunID(rec.ID), reason))
	}
	rec.State = global.RunStateInterrupted
	rec.Reason = reason
	rec.MaxResumes = maxResumes
	rec.NextResumeAt = nil
	if err := ar.write(); err != nil {
		r.logger.Warnf("Run %s: %v", rec.ID, err)
	}
}

// info returns what the host is told about the run.
func (ar *activeRun) info() RunInfo {
	rec := ar.record()
	return RunInfo{
		ID: rec.ID, Kind: rec.Kind, Project: rec.Project, Path: rec.Path, Target: rec.Target,
		Resumes: rec.Resumes, StartedAt: rec.StartedAt, LastStartedAt: rec.LastStartedAt,
	}
}

// record returns a copy of the record (its maps shared: read only).
func (ar *activeRun) record() RunRecord {
	ar.mu.Lock()
	defer ar.mu.Unlock()
	return ar.rec
}

func kindWord(kind string) string {
	if kind == global.RunKindDispatch {
		return "Dispatch"
	}
	return "Run"
}

func shortRunID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// RunStatusInfo is a run or dispatch of a project as task_status shows it.
type RunStatusInfo struct {
	ID            string            `json:"id"`
	Kind          string            `json:"kind"`
	Path          string            `json:"path,omitempty"`
	State         string            `json:"state"` // running, stopping, resume_pending, interrupted or stopped
	Resumes       int               `json:"resumes"`
	MaxResumes    int               `json:"max_resumes,omitempty"`
	InterruptedAt *time.Time        `json:"interrupted_at,omitempty"`
	NextResumeAt  *time.Time        `json:"next_resume_at,omitempty"`
	Reason        string            `json:"reason,omitempty"`
	InFlight      map[string]string `json:"in_flight,omitempty"`
}

// runStatuses returns the runs of a project under path (all if empty) for
// task_status. A finished run whose notifications only await the host's
// confirmation is not shown.
func runStatuses(runs []scannedRun, path string) []RunStatusInfo {
	var out []RunStatusInfo
	for _, s := range runs {
		rec := s.Record
		if path != "" && !strings.HasPrefix(rec.Path, path) && !slices.ContainsFunc(rec.TaskSets, func(p string) bool { return strings.HasPrefix(p, path) }) {
			continue
		}
		var state string
		switch {
		case rec.State == global.RunStateAwaitingDelivery:
			continue
		case rec.State == global.RunStateRunning && s.Live && rec.Stopping:
			state = global.RunStateStopping
		case rec.State == global.RunStateRunning && s.Live:
			state = global.RunStateRunning
		case rec.State == global.RunStateStopped:
			state = global.RunStateStopped
		case rec.State == global.RunStateResumePending:
			state = global.RunStateResumePending
		default:
			state = global.RunStateInterrupted
		}
		out = append(out, RunStatusInfo{
			ID: rec.ID, Kind: rec.Kind, Path: rec.Path, State: state,
			Resumes: rec.Resumes, MaxResumes: rec.MaxResumes,
			InterruptedAt: rec.InterruptedAt, NextResumeAt: rec.NextResumeAt,
			Reason: rec.Reason, InFlight: rec.InFlight,
		})
	}
	return out
}
