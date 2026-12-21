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
)

// How a stopped run ends (task_stop).
const (
	callbackEventStopped = "stopped"     // event of a stopped run's completion
	callbackErrorStopped = "run_stopped" // its run-level error code
	reasonStopped        = "stopped by task_stop"
)

// stopPollInterval is how often a run executing in this process looks for a
// stop request another process wrote (its marker file): the longest a stop
// from another process waits before the run sees it.
const stopPollInterval = 500 * time.Millisecond

// errCallAborted is returned by dispatchTask for a model call that a forced
// stop cut off. The call stays in flight in the run record, and is given back
// when the run ends (giveBackAborted); the caller writes nothing for it.
var errCallAborted = errors.New("model call aborted by task_stop")

// stopNotice is the completion notice of a stopped run.
func stopNotice() completionNotice {
	return completionNotice{event: callbackEventStopped, code: callbackErrorStopped, message: reasonStopped}
}

// stopMarker is a stop request, kept beside the run's record
// (<run-id>.stop) so that the process executing the run sees it, and so that
// Runner.Recover does not resume a run asked to stop.
type stopMarker struct {
	Force       bool      `json:"force"`
	RequestedAt time.Time `json:"requested_at"`
}

// stopMarkerPath returns the path of the stop request of the run whose record
// is at recordPath.
func stopMarkerPath(recordPath string) string {
	return strings.TrimSuffix(recordPath, global.RunRecordSuffix) + global.RunStopSuffix
}

// readStopMarker returns the stop request at path, if there is one. A marker
// that cannot be parsed still asks for a stop, without force.
func readStopMarker(path string) (stopMarker, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return stopMarker{}, false
	}
	var m stopMarker
	_ = json.Unmarshal(data, &m)
	return m, true
}

// writeStopMarker records a stop request at path, never taking force back.
// already reports that a request at least as strong was there.
func writeStopMarker(path string, force bool, mode os.FileMode) (already bool, err error) {
	old, ok := readStopMarker(path)
	if ok && (old.Force || !force) {
		return true, nil
	}
	data, err := json.Marshal(stopMarker{Force: force, RequestedAt: time.Now()})
	if err != nil {
		return false, err
	}
	tmp := path + ".tmp"
	if err := global.WriteFileExact(tmp, data, mode); err != nil {
		_ = os.Remove(tmp)
		return false, fmt.Errorf("failed to write stop request: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false, fmt.Errorf("failed to write stop request: %w", err)
	}
	return false, nil
}

// watchStop makes the run, about to execute in this process, stoppable:
// requestStop works from now on, cancel aborts its model calls for a forced
// stop, and a stop request another process writes is seen within
// stopPollInterval. A request already on disk (written while the run was
// interrupted, or starting) is honoured before anything runs.
func (ar *activeRun) watchStop(cancel context.CancelFunc) {
	if ar == nil {
		return
	}
	ar.mu.Lock()
	ar.stopCh = make(chan struct{})
	ar.watchDone = make(chan struct{})
	ar.cancel = cancel
	done := ar.watchDone
	marker := stopMarkerPath(ar.recordPath)
	ar.mu.Unlock()

	if m, ok := readStopMarker(marker); ok {
		ar.requestStop(m.Force)
	}
	go func() {
		tick := time.NewTicker(stopPollInterval)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				if m, ok := readStopMarker(marker); ok {
					ar.requestStop(m.Force)
				}
			}
		}
	}()
}

// requestStop asks the run executing in this process to stop, and returns
// what that did (global.StopState*), or "" if the run does not execute here
// (not stoppable from this activeRun).
func (ar *activeRun) requestStop(force bool) string {
	ar.mu.Lock()
	defer ar.mu.Unlock()
	switch {
	case ar.stopCh == nil || ar.finished:
		// Not executing here (held by a Recover, or not started yet), or
		// already gone: the stop request on disk is what counts.
		return ""
	case ar.workOver:
		return global.StopStateFinishing
	case ar.stopping && (ar.forced || !force):
		return global.StopStateAlreadyStopping
	}
	if !ar.stopping {
		ar.stopping = true
		close(ar.stopCh)
	}
	how := "calls out may return"
	if force {
		ar.forced = true
		ar.cancel()
		how = "calls out are aborted"
	}
	ar.rec.Stopping = true
	if err := ar.write(); err != nil {
		ar.runner.logger.Warnf("Run %s: %v", ar.rec.ID, err)
	}
	ar.runner.logger.Infof("Run %s of project %s: stop requested (%s)", ar.rec.ID, ar.rec.Project, how)
	ar.runner.logToProject(ar.rec.Project, fmt.Sprintf("%s %s: stop requested by task_stop (%s); no new tasks start",
		kindWord(ar.rec.Kind), shortRunID(ar.rec.ID), how))
	return global.StopStateStopping
}

// stopRequested reports whether the run was asked to stop. False for nil (a
// task executed outside a recorded run).
func (ar *activeRun) stopRequested() bool {
	if ar == nil {
		return false
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	return ar.stopping
}

// stopForced reports whether the run was asked to stop with force.
func (ar *activeRun) stopForced() bool {
	if ar == nil {
		return false
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	return ar.forced
}

// stopChan returns a channel closed when the run carried by ctx is asked to
// stop; nil (never ready) when it cannot be stopped.
func stopChan(ctx context.Context) <-chan struct{} {
	return activeRunFrom(ctx).stopChan()
}

// stopChan returns a channel closed when the run is asked to stop; nil (never
// ready) when the run cannot be stopped from here.
func (ar *activeRun) stopChan() <-chan struct{} {
	if ar == nil {
		return nil
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	return ar.stopCh
}

// endWork records that the run's work is over: a stop asked from now on
// changes nothing, and the run ends with its normal completion. It returns
// whether a stop was asked before, when the run ends as stopped.
func (ar *activeRun) endWork() bool {
	if ar == nil {
		return false
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	stopped := ar.stopping
	ar.closeWatchLocked()
	// Recorded so that another process's task_stop says "finishing". The
	// stop request (Stopping, and the marker, removed only with the record)
	// stays: a run that stopped is still stopped if its process dies before
	// it has finished ending (prepareRecovery).
	if !ar.finished {
		ar.rec.WorkOver = true
		if err := ar.write(); err != nil {
			ar.runner.logger.Warnf("Run %s: %v", ar.rec.ID, err)
		}
	}
	return stopped
}

// closeWatchLocked ends the stop watch. ar.mu is held.
func (ar *activeRun) closeWatchLocked() {
	if !ar.workOver {
		ar.workOver = true
		if ar.watchDone != nil {
			close(ar.watchDone)
		}
	}
}

// stopRequested reports whether the run carried by ctx was asked to stop.
func stopRequested(ctx context.Context) bool {
	return activeRunFrom(ctx).stopRequested()
}

// callAborted reports whether ctx was cancelled by a forced stop: whatever
// failed with it was cut off, not wrong.
func callAborted(ctx context.Context) bool {
	return ctx.Err() != nil && activeRunFrom(ctx).stopForced()
}

// leaveForNextRun leaves a task whose QA workflow a stop ended before its
// next QA call (or before its first) eligible for the next run: its work
// waiting, its saved result (and revision) kept, so that the next run goes
// on with QA where this one stopped (executeTask).
func (r *Runner) leaveForNextRun(project string, task *global.Task) {
	if _, err := r.tasks.UpdateTask(project, task.UUID, map[string]interface{}{
		"work": map[string]interface{}{"status": global.ExecutionStatusWaiting},
	}); err != nil {
		r.logger.Errorf("Task %d: failed to save work status: %v", task.ID, err)
		return
	}
	r.logToProject(project, fmt.Sprintf("Task %d: QA not started: the run was stopped (task_stop); its result is kept and the next task_run continues it", task.ID))
}

// giveBackAborted gives back, as the run ends, the model calls a forced stop
// cut off (still in flight in its record): as for a call cut off by a
// process stop (refundInterrupted), the attempt is not counted.
func (r *Runner) giveBackAborted(project string, ar *activeRun) {
	inFlight := ar.record().InFlight
	if len(inFlight) == 0 {
		return
	}
	// The calls are taken out of the record before anything is given back,
	// as normaliseInterrupted saves InterruptedAt first: a crash in between
	// loses a refund, but never gives one twice. Without that write, nothing
	// is given back.
	if err := ar.tryUpdate(func(rec *RunRecord) { rec.InFlight = nil }); err != nil {
		r.logger.Errorf("Run %s: aborted calls not given back: %v", ar.record().ID, err)
		return
	}
	if testHookAbortGuarded != nil {
		testHookAbortGuarded()
	}
	for taskUUID, stage := range inFlight {
		task, path, err := r.tasks.GetTask(project, taskUUID)
		if err != nil {
			continue
		}
		limits := global.Limits{}
		if ts, err := r.tasks.GetTaskSet(project, path); err == nil {
			limits = ts.Limits
		}
		r.refundInterrupted(project, task, stage, (&taskSetLimits{r: r}).resolve(limits), "stopped")
	}
}

// testHookAbortGuarded, when set by a test, is called by giveBackAborted
// between saving the record and giving the calls back.
var testHookAbortGuarded func()

// StopInfo is a run or dispatch as task_stop found it, and what it did.
type StopInfo struct {
	ID       string   `json:"run_id"`
	Kind     string   `json:"kind"`
	Path     string   `json:"path,omitempty"`
	TaskSets []string `json:"task_sets"`
	State    string   `json:"state"`     // global.StopState*
	InFlight int      `json:"in_flight"` // model calls still out
	Note     string   `json:"note"`
}

// StopResult is what Runner.Stop did: task_stop's result.
type StopResult struct {
	Project string     `json:"project"`
	Path    string     `json:"path,omitempty"`
	Force   bool       `json:"force"`
	Runs    []StopInfo `json:"runs"`
	Message string     `json:"message"`
}

// Stop stops the runs and dispatches of project working on task set path
// (every one in the project when path is empty), in this process or in any
// other sharing the base directory, and returns at once with what it did.
//
// A running run starts no new task, QA or revision. Without force, the model
// calls it has out return and are saved as usual; with force they are
// aborted, and not counted. It then ends as a finished run does, with one
// completion for each task set it reports on (event "stopped", error_code
// "run_stopped"), through the same delivery. A run executing in another
// process sees the request within stopPollInterval.
//
// An interrupted run or dispatch (its process stopped) is marked stopped: it
// is never resumed, the calls it had out are given back, and its callers are
// told once, by a Runner.Recover with a sink. A run whose work is over and
// only awaits the host's confirmation is left alone. Waiting tasks stay
// waiting; a later task_run continues them.
func (r *Runner) Stop(project, path string, force bool) (*StopResult, error) {
	if !r.tasks.ProjectExists(project) {
		return nil, fmt.Errorf("project not found: %s", project)
	}
	dir := r.runsDir(project)
	startLock, err := runlock.LockStart(filepath.Dir(dir), r.config.DirMode(), r.config.FileMode())
	if err != nil {
		if errors.Is(err, runlock.ErrProjectGone) {
			return nil, fmt.Errorf("project not found: %s", project)
		}
		return nil, fmt.Errorf("failed to stop: %w", err)
	}
	defer func() { _ = startLock.Unlock() }()
	runs, err := r.scanRunRecords(project)
	if err != nil {
		return nil, fmt.Errorf("failed to stop: %w", err)
	}

	res := &StopResult{Project: project, Path: path, Force: force, Runs: []StopInfo{}}
	stopping := 0
	for _, s := range runs {
		rec := s.Record
		if path != "" && !stopCovers(rec, path) {
			continue
		}
		recordPath := filepath.Join(dir, rec.ID+global.RunRecordSuffix)
		here := false // the run executes in this process: its state is certain
		info := StopInfo{ID: rec.ID, Kind: rec.Kind, Path: rec.Path, TaskSets: slices.Clone(rec.TaskSets), InFlight: len(rec.InFlight)}
		if info.TaskSets == nil {
			info.TaskSets = []string{}
		}
		switch {
		case rec.State == global.RunStateAwaitingDelivery:
			info.State = global.StopStateAwaitingDelivery
		case rec.State == global.RunStateGivenUp:
			info.State = global.StopStateGivenUp
		case rec.State == global.RunStateStopped:
			info.State, info.InFlight = global.StopStateAlreadyStopped, 0
		case s.Live:
			info.State, here = r.stopLive(rec, recordPath, force)
		default:
			info.State, info.InFlight = r.stopDead(project, recordPath, runs), 0
		}
		info.Note = stopNote(info, force, here)
		if info.State == global.StopStateStopping || info.State == global.StopStateAlreadyStopping {
			stopping++
		}
		res.Runs = append(res.Runs, info)
	}

	where := "in project " + project
	if path != "" {
		where = fmt.Sprintf("on task set %s in project %s", path, project)
	}
	switch {
	case len(res.Runs) == 0:
		res.Message = fmt.Sprintf("Nothing is running %s.", where)
	case stopping > 0:
		res.Message = fmt.Sprintf("Stopping %d run(s) %s. Each ends on its own and its caller is told once; waiting tasks stay waiting, and task_run continues them.", stopping, where)
	default:
		res.Message = fmt.Sprintf("Nothing is running %s; see each run's note.", where)
	}
	return res, nil
}

// stopCovers reports whether task_stop with path reaches the run or dispatch
// rec: it works, or may work, on that task set.
func stopCovers(rec RunRecord, path string) bool {
	if slices.Contains(rec.TaskSets, path) || rec.Path == path {
		return true
	}
	return rec.Kind == global.RunKindRun && len(rec.TaskSets) == 0 && strings.HasPrefix(path, rec.Path)
}

// stopLive asks the live run rec, at recordPath, to stop: directly when it
// executes in this process (here), and always through its marker, which its
// process (another one, or a Recover looking at it) sees. A run whose record
// says its work is over is finishing, and is not asked. The caller holds the
// start lock.
func (r *Runner) stopLive(rec RunRecord, recordPath string, force bool) (state string, here bool) {
	if rec.WorkOver {
		return global.StopStateFinishing, false
	}
	marker := stopMarkerPath(recordPath)
	already, err := writeStopMarker(marker, force, r.config.FileMode())
	if err != nil {
		r.logger.Warnf("Stop: %v", err)
	}
	state = global.StopStateStopping
	if already {
		state = global.StopStateAlreadyStopping
	}
	if v, ok := heldRuns.Load(recordPath); ok {
		if st := v.(*activeRun).requestStop(force); st != "" {
			state, here = st, true
		}
	}
	if state == global.StopStateFinishing {
		_ = os.Remove(marker) // its work is over: nothing to stop
		return state, here
	}
	// A run that ended meanwhile removed its record first: the request is
	// moot, and its marker would be left behind.
	if _, err := os.Stat(recordPath); os.IsNotExist(err) {
		_ = os.Remove(marker)
		return global.StopStateFinishing, here
	}
	return state, here
}

// stopDead marks the interrupted run at recordPath stopped, after giving back
// the calls it had out (normaliseInterrupted), and removes it if it owes
// nobody a notification. While a running run that may take it over is
// running, it is only marked: what it had out is given back once that run
// has ended (prepareStopped), or by the next task_run (settleInterrupted).
// The caller holds the start lock.
func (r *Runner) stopDead(project, recordPath string, runs []scannedRun) string {
	ar := r.claimRecord(recordPath)
	if ar == nil {
		// Not claimable after all: whoever holds it sees the request.
		if _, err := writeStopMarker(stopMarkerPath(recordPath), false, r.config.FileMode()); err != nil {
			r.logger.Warnf("Stop: %v", err)
		}
		return global.StopStateStopping
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	rec := &ar.rec
	blocked := runBlocking(runs, rec)
	if !blocked && rec.InterruptedAt == nil && !r.normaliseInterrupted(project, rec, ar.write) {
		// Nothing can be written to its record: a Recover settles it later.
		if _, err := writeStopMarker(stopMarkerPath(recordPath), false, r.config.FileMode()); err != nil {
			r.logger.Warnf("Stop: %v", err)
		}
		ar.unlockLocked()
		return global.StopStateStopping
	}
	r.markStoppedLocked(ar)
	if !blocked && notifiedAll(rec) && len(rec.Outbox) == 0 {
		ar.finishLocked() // it owes nobody anything
	} else {
		ar.unlockLocked()
	}
	return global.StopStateStopped
}

// prepareStopped is prepareRecovery for a run stopped by task_stop, or asked
// to stop: it gives back what the run had out, if that was not done, and
// marks it stopped. It returns recoverStopped if the run still owes its
// callers a notification (reportStopped), and otherwise finishes it. ar.mu
// and the start lock are held, and no run that may take it over is running.
func (r *Runner) prepareStopped(ar *activeRun, project string) int {
	rec := &ar.rec
	if rec.InterruptedAt == nil && !r.normaliseInterrupted(project, rec, ar.write) {
		ar.unlockLocked()
		return recoverDone
	}
	if rec.State != global.RunStateStopped {
		r.markStoppedLocked(ar)
	} else {
		_ = os.Remove(stopMarkerPath(ar.recordPath))
	}
	if notifiedAll(rec) && len(rec.Outbox) == 0 {
		ar.finishLocked()
		return recoverDone
	}
	return recoverStopped
}

// reportStopped tells the callers of an interrupted run stopped by task_stop
// that it was stopped (event "stopped"), once, and ends it. Without a sink it
// is kept for a Recover that has one; a run the host abandons is removed, as
// nobody is left to tell.
func (r *Runner) reportStopped(ar *activeRun, opts RecoverOptions) {
	att := r.attach(ar, opts)
	rec := ar.record()
	if att.Abandon != "" {
		r.logger.Infof("Recover: stopped run %s of project %s removed: %s", rec.ID, rec.Project, att.Abandon)
		ar.finish()
		return
	}
	if att.Notify == nil {
		r.logger.Infof("Recover: run %s of project %s: no sink for its completion notices yet; kept", rec.ID, rec.Project)
		ar.release()
		return
	}
	r.deliverCompletions(rec.Project, ar, owedSets(rec), att.Notify, stopNotice())
	r.settleSupersedes(ar)
	ar.end()
}

// markStoppedLocked marks the interrupted run ar stopped, and removes its
// stop request: the record now says it. ar.mu is held.
func (r *Runner) markStoppedLocked(ar *activeRun) {
	rec := &ar.rec
	rec.State = global.RunStateStopped
	rec.Reason = reasonStopped
	rec.NextResumeAt = nil
	if err := ar.write(); err != nil {
		r.logger.Warnf("Run %s: %v", rec.ID, err)
		return
	}
	_ = os.Remove(stopMarkerPath(ar.recordPath))
	left := 0
	if _, eligible, err := r.pendingTasks(*rec); err == nil {
		left = len(eligible)
	}
	r.logger.Infof("Run %s of project %s: stopped while interrupted", rec.ID, rec.Project)
	r.logToProject(rec.Project, fmt.Sprintf("%s %s stopped by task_stop while interrupted: it will not be resumed. %d task(s) are waiting; %s.",
		kindWord(rec.Kind), shortRunID(rec.ID), left, continueHint(rec)))
}

// stopNote explains a StopInfo to the orchestrator.
// here: the run executes in this process, so it is certain to end as
// stopped; a run in another process may have finished its work meanwhile.
func stopNote(info StopInfo, force, here bool) string {
	switch info.State {
	case global.StopStateStopping, global.StopStateAlreadyStopping:
		calls := fmt.Sprintf("the %d model call(s) out return and are kept", info.InFlight)
		if force {
			calls = fmt.Sprintf("the %d model call(s) out are aborted and not counted", info.InFlight)
		}
		if here {
			return "No new task, QA or revision starts; " + calls + ". The run then ends and its caller is told once (event stopped)."
		}
		return "The process running it sees the request within about half a second: from then on no new task, QA or revision starts, and " + calls +
			". It ends on its own and its caller is told once: event stopped, or its normal completion if its work finished before it saw the request."
	case global.StopStateFinishing:
		return "Its work was already over: it ends with its normal completion."
	case global.StopStateStopped, global.StopStateAlreadyStopped:
		return "Interrupted earlier (its process stopped): marked stopped, it will never be resumed. Its caller is told once when the host recovers it."
	case global.StopStateAwaitingDelivery:
		return "Finished: only the host's confirmation of its notifications is awaited. Left alone."
	case global.StopStateGivenUp:
		return "Interrupted and given up earlier: not running and not resumed. Left alone."
	}
	return ""
}
