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
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.bison9.com/maestro/config"
	"go.bison9.com/maestro/global"
	"go.bison9.com/maestro/library"
	"go.bison9.com/maestro/llm"
	"go.bison9.com/maestro/logging"
	"go.bison9.com/maestro/playbooks"
	"go.bison9.com/maestro/projects"
	"go.bison9.com/maestro/reference"
	"go.bison9.com/maestro/reporting"
	"go.bison9.com/maestro/tasks"
	"go.bison9.com/maestro/templates"
)

// Runner executes tasks via configured LLMs
type Runner struct {
	config      *config.Config
	logger      *logging.Logger
	library     *library.Service
	playbooks   *playbooks.Service
	reference   *reference.Service
	llm         llm.Dispatcher
	tasks       *tasks.Service
	projects    *projects.Service
	validator   *templates.Validator
	rateLimiter *RateLimiter
	// hostDispatched is true when the LLM dispatcher is injected by an embedding
	// host application that owns model selection. In that mode Maestro does not
	// resolve, validate, or require any model of its own — it just hands the
	// prompt to the host and lets it pick the model.
	hostDispatched atomic.Bool
	// knowledge is the host's knowledge source (nil: none); see SetKnowledge.
	knowledge atomic.Pointer[knowledgeHolder]
	// hostBilling returns the host's billing code (nil: none); see SetHostBilling.
	hostBilling     atomic.Pointer[billingHolder]
	runningProjects sync.Map       // map[string]bool - tracks which projects have runs in progress
	taskHistory     sync.Map       // map[string][]global.Message - accumulates history by task UUID
	activeRuns      sync.WaitGroup // tracks active run goroutines for graceful shutdown
}

// recoveryState tracks the state of recovery mode during a run.
// Recovery mode is entered when an LLM returns a non-zero exit code or rate limit is detected.
type recoveryState struct {
	inRecovery    bool        // whether we're currently in recovery mode
	enteredAt     time.Time   // when recovery mode was entered, or the last probe failed
	scheduleIndex int         // current index in test_schedule_seconds
	llmID         string      // which LLM triggered recovery
	llmConfig     *config.LLM // LLM config for rate limit patterns
	billing       string      // billing code of the task that triggered recovery
	mu            sync.Mutex  // protects state updates
}

// newRecoveryState creates a new recovery state tracker
func newRecoveryState() *recoveryState {
	return &recoveryState{}
}

// enterRecovery enters recovery mode for the given LLM
func (rs *recoveryState) enterRecovery(llmID string, llmConfig *config.LLM, billing string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()

	if rs.inRecovery {
		// Already in recovery - just reset the timer by keeping enteredAt as-is
		// but don't advance the schedule
		return
	}

	rs.inRecovery = true
	rs.enteredAt = time.Now()
	rs.scheduleIndex = 0
	rs.llmID = llmID
	rs.llmConfig = llmConfig
	rs.billing = billing
}

// exitRecovery exits recovery mode
func (rs *recoveryState) exitRecovery() {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.inRecovery = false
	rs.scheduleIndex = 0
	rs.llmID = ""
	rs.llmConfig = nil
	rs.billing = ""
}

// advanceSchedule moves to the next interval in the test schedule
func (rs *recoveryState) advanceSchedule() {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.scheduleIndex++
	rs.enteredAt = time.Now() // restarts the time shouldAbort measures
}

// getWaitDuration returns how long to wait before the next probe
func (rs *recoveryState) getWaitDuration() time.Duration {
	rs.mu.Lock()
	defer rs.mu.Unlock()

	if rs.llmConfig == nil || rs.llmConfig.RecoveryConfig == nil || len(rs.llmConfig.RecoveryConfig.TestScheduleSeconds) == 0 {
		// Default schedule: 30 seconds
		return 30 * time.Second
	}

	schedule := rs.llmConfig.RecoveryConfig.TestScheduleSeconds
	idx := rs.scheduleIndex
	if idx >= len(schedule) {
		idx = len(schedule) - 1 // stay at last interval
	}

	return time.Duration(schedule[idx]) * time.Second
}

// shouldAbort reports whether more than abort_after_seconds (default 12
// hours) have passed since recovery mode was entered or since the last failed
// probe (advanceSchedule restarts the time). It is checked before each probe
// wait, so in practice it fires only at the first wait after entering
// recovery mode; it is not a limit on the total time in recovery.
func (rs *recoveryState) shouldAbort() bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()

	if !rs.inRecovery {
		return false
	}

	if rs.llmConfig == nil || rs.llmConfig.RecoveryConfig == nil || rs.llmConfig.RecoveryConfig.AbortAfterSeconds == 0 {
		// Default: 12 hours
		return time.Since(rs.enteredAt) > 12*time.Hour
	}

	return time.Since(rs.enteredAt) > time.Duration(rs.llmConfig.RecoveryConfig.AbortAfterSeconds)*time.Second
}

// isInRecovery returns whether we're in recovery mode
func (rs *recoveryState) isInRecovery() bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.inRecovery
}

// getLLMID returns the LLM ID that triggered recovery
func (rs *recoveryState) getLLMID() string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.llmID
}

// getBilling returns the billing code of the task that triggered recovery
func (rs *recoveryState) getBilling() string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.billing
}

// runBudget tracks LLM call budget for a run to prevent runaway costs
type runBudget struct {
	maxCalls  int64
	usedCalls int64 // accessed atomically
	exceeded  bool  // set when budget exceeded, prevents further calls
	bufferPct float64
}

// newRunBudget calculates an LLM call budget based on tasks and the limits
// of each task's task set (limitsOf).
// Formula per task: maxWorker + maxQA (QA calls include revision cycle)
// Then add a buffer percentage (default 10%)
func (r *Runner) newRunBudget(tasks []*global.Task, limitsOf func(*global.Task) global.Limits, bufferPct float64) *runBudget {
	var totalCalls int64
	for _, task := range tasks {
		// Apply defaults if limits are zero
		limits := limitsOf(task).WithDefaults()

		// Work phase: up to MaxWorker calls
		taskCalls := int64(limits.MaxWorker)

		// QA phase: if enabled, add QA calls
		if task.QA.Enabled {
			taskCalls += int64(limits.MaxQA)
		}

		totalCalls += taskCalls
	}

	// Add buffer
	if bufferPct <= 0 {
		bufferPct = 0.10 // default 10%
	}
	maxCalls := int64(float64(totalCalls) * (1.0 + bufferPct))

	return &runBudget{
		maxCalls:  maxCalls,
		bufferPct: bufferPct,
	}
}

// checkAndIncrement checks if budget allows another call and increments if so
// Returns true if call is allowed, false if budget exceeded
func (b *runBudget) checkAndIncrement() bool {
	if b == nil {
		return true // no budget means unlimited
	}
	if b.exceeded {
		return false
	}
	newCount := atomic.AddInt64(&b.usedCalls, 1)
	if newCount > b.maxCalls {
		b.exceeded = true
		return false
	}
	return true
}

// used returns current call count
func (b *runBudget) used() int64 {
	if b == nil {
		return 0
	}
	return atomic.LoadInt64(&b.usedCalls)
}

// ValidationErrorDetails contains detailed information about a schema validation failure
type ValidationErrorDetails struct {
	TaskID           int              `json:"task_id"`
	TaskUUID         string           `json:"task_uuid"`
	TaskTitle        string           `json:"task_title"`
	Timestamp        time.Time        `json:"timestamp"`
	Phase            string           `json:"phase"`                  // "worker" or "qa"
	ErrorType        string           `json:"error_type"`             // "schema_validation" or "parse_error"
	Summary          string           `json:"summary"`                // Brief human-readable summary
	ValidationErrors []string         `json:"validation_errors"`      // User-friendly error messages
	RawErrors        []string         `json:"raw_errors,omitempty"`   // Original error messages from validator
	LLMResponse      string           `json:"llm_response"`           // What the LLM actually returned
	LLMStderr        string           `json:"llm_stderr,omitempty"`   // Stderr from LLM command (if any)
	ExpectedSchema   string           `json:"expected_schema"`        // The JSON schema that was expected
	Invocation       int              `json:"invocation"`             // Which invocation number this was
	LLMModelID       string           `json:"llm_model_id,omitempty"` // Which LLM was used
	History          []global.Message `json:"history,omitempty"`      // Task execution history for debugging
}

// writeErrorFile writes detailed error information to a file in the results directory
// Returns the filename (not full path) for logging
func (r *Runner) writeErrorFile(project string, details *ValidationErrorDetails) (string, error) {
	resultsDir := r.tasks.GetResultsDir(project)
	if err := global.MkdirAllExact(resultsDir, r.config.DirMode()); err != nil {
		return "", fmt.Errorf("failed to create results directory: %w", err)
	}

	filename := details.TaskUUID + "-error.json"
	filePath := filepath.Join(resultsDir, filename)

	data, err := json.MarshalIndent(details, "", "  ")
	if err != nil {
		return "", fmt.Errorf("failed to marshal error details: %w", err)
	}

	if err := global.WriteFileExact(filePath, data, r.config.FileMode()); err != nil {
		return "", fmt.Errorf("failed to write error file: %w", err)
	}

	return filename, nil
}

// formatValidationSummary creates a brief summary of validation errors
func formatValidationSummary(errors []string) string {
	if len(errors) == 0 {
		return "No validation errors"
	}
	if len(errors) == 1 {
		return errors[0]
	}
	return fmt.Sprintf("%d validation errors: %s", len(errors), errors[0])
}

// SchemaValidationError is returned when a response fails schema validation
// but can potentially be retried with the error feedback
type SchemaValidationError struct {
	Phase            string   // "worker" or "qa"
	ValidationErrors []string // User-friendly error messages
	ErrorFilename    string   // Name of the error details file
	CanRetry         bool     // Whether retry is allowed (under limits)
}

func (e *SchemaValidationError) Error() string {
	return fmt.Sprintf("%s schema validation failed (%d errors)", e.Phase, len(e.ValidationErrors))
}

// IsSchemaValidationError checks if an error is a SchemaValidationError
func IsSchemaValidationError(err error) (*SchemaValidationError, bool) {
	if sve, ok := err.(*SchemaValidationError); ok {
		return sve, true
	}
	return nil, false
}

// New creates a new Runner
func New(cfg *config.Config, logger *logging.Logger, lib *library.Service, playbooksSvc *playbooks.Service, refSvc *reference.Service, llmSvc llm.Dispatcher, tasksSvc *tasks.Service, projectsSvc *projects.Service) *Runner {
	runnerConfig := cfg.Runner()

	return &Runner{
		config:      cfg,
		logger:      logger,
		library:     lib,
		playbooks:   playbooksSvc,
		reference:   refSvc,
		llm:         llmSvc,
		tasks:       tasksSvc,
		projects:    projectsSvc,
		validator:   templates.New(logger),
		rateLimiter: NewRateLimiter(runnerConfig.RateLimit.MaxRequests, runnerConfig.RateLimit.PeriodSeconds),
	}
}

// SetHostDispatched marks the runner as driven by a host-injected dispatcher that
// owns model selection. In that mode the runner does not resolve or validate any
// Maestro LLM — it dispatches the prompt and lets the host choose the model.
//
// It may be called again while a run is in progress (an embedding host
// re-registers the provider on the same runner), hence the atomic flag.
func (r *Runner) SetHostDispatched(v bool) { r.hostDispatched.Store(v) }

// detachContext returns a context for an asynchronous run: it carries every
// value from the caller's request context (so a host dispatcher sees the same
// orchestration state — notably sub-agent depth — as the tool call that started
// the run) but is never cancelled by it, because the run outlives the call.
func detachContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return context.WithoutCancel(ctx)
}

// dispatchLLMID returns the model label to record for a dispatch. Under
// host-dispatch the host selects the model, so Maestro neither resolves aliases
// nor validates against its own (empty) LLM config and never fails for lack of a
// model — it returns a neutral "host" label (used only for logging/result files;
// the host ignores it). ok is false only in standalone mode when no LLM is
// available.
func (r *Runner) dispatchLLMID(requested string) (id string, ok bool) {
	if r.hostDispatched.Load() {
		if requested != "" && requested != "default" {
			return requested, true // preserve any explicit hint for logs only
		}
		return "host", true
	}
	if requested == "" || requested == "default" {
		if d := r.config.DefaultLLM(); d != "" {
			return d, true
		}
		if e := r.config.EnabledLLMs(); len(e) > 0 {
			return e[0].ID, true
		}
		return "", false
	}
	return r.config.ResolveID(requested), true
}

// logToProject appends a message to the project log (best effort)
func (r *Runner) logToProject(project, message string) {
	if err := r.tasks.AppendLog(project, message); err != nil {
		r.logger.Warnf("Failed to append to project log: %v", err)
	}
}

// logTaskFinished logs a final "Finished" message when a task reaches a terminal state.
// This is only called for terminal states (done, failed, escalate), not for tasks that will be retried.
func (r *Runner) logTaskFinished(project string, task *global.Task) {
	// Determine the final status string
	var finalStatus string

	// Check if task is in a terminal state
	if task.Work.Status == global.ExecutionStatusWaiting || task.Work.Status == global.ExecutionStatusRetry {
		// Task will be retried, not finished yet
		return
	}

	switch task.Work.Status {
	case global.ExecutionStatusFailed:
		finalStatus = "failed"
	case global.ExecutionStatusDone:
		// Check QA verdict if QA was enabled
		if task.QA.Enabled {
			switch task.QA.Verdict {
			case global.QAVerdictEscalate:
				finalStatus = "escalate"
			case global.QAVerdictPass:
				finalStatus = "done"
			case global.QAVerdictFail:
				// QA failed but task is done - this means max QA retries reached
				finalStatus = "done (QA failed)"
			default:
				finalStatus = "done"
			}
		} else {
			finalStatus = "done"
		}
	default:
		// Unknown or processing state - don't log finished
		return
	}

	r.logger.Infof("Task %d: Finished with status %s", task.ID, finalStatus)
	r.logToProject(project, fmt.Sprintf("Task %d: Finished with status %s", task.ID, finalStatus))
}

// recordHistoryResponse records a response message to task history.
// Persists envelope-summary and resource-accounting fields from the
// DispatchResult so callers downstream (and audit consumers reading
// results/<uuid>.json) can see them.
func (r *Runner) recordHistoryResponse(taskUUID, role string, result *llm.DispatchResult, llmID string, invocation int) {
	exitCode := 0
	var msg global.Message
	msg.Timestamp = time.Now()
	msg.Role = role
	msg.Invocation = invocation
	msg.LLMModelID = llmID
	msg.Type = "response" // Legacy field for compatibility

	if result != nil {
		exitCode = result.ExitCode
		msg.Stdout = result.Stdout
		msg.Stderr = result.Stderr
		msg.Content = result.Stdout // Legacy field for compatibility
		msg.ResponseSize = result.ResponseSize

		// Provider envelope summary
		msg.ProviderModel = result.ProviderModel
		msg.StopReason = result.StopReason
		msg.IsError = result.IsError
		msg.Success = result.Success
		msg.NumTurns = result.NumTurns

		// Resource accounting
		msg.InputTokens = result.InputTokens
		msg.OutputTokens = result.OutputTokens
		msg.CacheReadTokens = result.CacheReadTokens
		msg.CacheCreationTokens = result.CacheCreationTokens
		msg.CostUSD = result.CostUSD
		msg.DurationMs = result.DurationMs
		msg.BytesSent = result.BytesSent
		msg.BytesReceived = result.BytesReceived
	}
	msg.ExitCode = &exitCode

	existing, _ := r.taskHistory.LoadOrStore(taskUUID, []global.Message{})
	history := existing.([]global.Message)
	history = append(history, msg)
	r.taskHistory.Store(taskUUID, history)
}

// recordHistoryError records an infrastructure error to task history
func (r *Runner) recordHistoryError(taskUUID, role, errorMsg, llmID string, invocation int) {
	msg := global.Message{
		Timestamp:  time.Now(),
		Role:       role,
		Invocation: invocation,
		LLMModelID: llmID,
		Error:      errorMsg,
		Type:       "error",  // Legacy field for compatibility
		Content:    errorMsg, // Legacy field for compatibility
	}

	existing, _ := r.taskHistory.LoadOrStore(taskUUID, []global.Message{})
	history := existing.([]global.Message)
	history = append(history, msg)
	r.taskHistory.Store(taskUUID, history)
}

// recordHistory appends a message to task history (legacy function for compatibility)
func (r *Runner) recordHistory(project, taskUUID, role, msgType, content, llmID string, invocation int, stderr ...string) {
	msg := global.Message{
		Timestamp:  time.Now(),
		Role:       role,
		Type:       msgType,
		Content:    content,
		LLMModelID: llmID,
		Invocation: invocation,
	}
	// Include stderr if provided
	if len(stderr) > 0 && stderr[0] != "" {
		msg.Stderr = stderr[0]
	}

	// Append to in-memory history (will be saved to result file)
	existing, _ := r.taskHistory.LoadOrStore(taskUUID, []global.Message{})
	history := existing.([]global.Message)
	history = append(history, msg)
	r.taskHistory.Store(taskUUID, history)
}

// llmFinishErrorMaxLen caps the ErrorMsg field included in the "LLM finish"
// log record so a verbose provider error doesn't blow out the log line.
const llmFinishErrorMaxLen = 500

// logLLMDispatch emits a structured "LLM dispatch" INFO record before
// invoking an LLM. Mirrors the host's dispatch logging shape.
func (r *Runner) logLLMDispatch(taskID int, project, path, llmID string, promptBytes int) {
	r.logger.Infof("LLM dispatch task_id=%d project=%q path=%q llm_id=%q prompt_bytes=%d",
		taskID, project, path, llmID, promptBytes)
}

// logLLMFinish emits a structured "LLM finish" INFO record after an LLM
// invocation returns, regardless of success or error. Mirrors the host's
// finish logging shape. errorMsg is truncated to llmFinishErrorMaxLen.
func (r *Runner) logLLMFinish(taskID int, llmID string, result *llm.DispatchResult, errorMsg string) {
	if result == nil {
		// Shouldn't happen — but log what we have so we don't lose the event.
		r.logger.Infof("LLM finish task_id=%d llm_id=%q error_msg=%q",
			taskID, llmID, truncateForLog(errorMsg, llmFinishErrorMaxLen))
		return
	}
	r.logger.Infof("LLM finish task_id=%d llm_id=%q provider_model=%q success=%t exit_code=%d is_error=%t stop_reason=%q num_turns=%d input_tokens=%d output_tokens=%d cache_read_tokens=%d cache_creation_tokens=%d cost_usd=%.6f duration_ms=%d bytes_sent=%d bytes_received=%d error_msg=%q",
		taskID,
		llmID,
		result.ProviderModel,
		result.Success,
		result.ExitCode,
		result.IsError,
		result.StopReason,
		result.NumTurns,
		result.InputTokens,
		result.OutputTokens,
		result.CacheReadTokens,
		result.CacheCreationTokens,
		result.CostUSD,
		result.DurationMs,
		result.BytesSent,
		result.BytesReceived,
		truncateForLog(errorMsg, llmFinishErrorMaxLen),
	)
}

// truncateForLog returns s truncated to at most maxLen runes, suffixed with a
// "…(truncated)" marker when truncation occurs.
func truncateForLog(s string, maxLen int) string {
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "…(truncated)"
}

// dispatchErrorMessage builds a human-readable error string for a
// DispatchResult that the runner has decided to treat as a failure. It
// distinguishes exit-code failures (existing wording preserved verbatim) from
// envelope-only failures detected via DispatchResult.ProviderReportedError.
func dispatchErrorMessage(result *llm.DispatchResult) string {
	if result == nil {
		return "LLM dispatch returned nil result"
	}
	if result.ExitCode != 0 {
		msg := fmt.Sprintf("LLM exited with code %d", result.ExitCode)
		if result.Stderr != "" {
			msg += fmt.Sprintf(": %s", result.Stderr)
		}
		return msg
	}
	return fmt.Sprintf("LLM reported error envelope: stop_reason=%q is_error=%t",
		result.StopReason, result.IsError)
}

// collectUniqueLLMs collects unique LLM IDs from tasks (worker + QA)
func (r *Runner) collectUniqueLLMs(tasks []*global.Task) []string {
	seen := make(map[string]bool)
	var llms []string

	// Get default LLM
	defaultLLM := r.config.DefaultLLM()
	if defaultLLM == "" {
		enabledLLMs := r.config.EnabledLLMs()
		if len(enabledLLMs) > 0 {
			defaultLLM = enabledLLMs[0].ID
		}
	}

	for _, task := range tasks {
		// Worker LLM
		workerLLM := task.Work.LLMModelID
		if workerLLM == "" || workerLLM == "default" {
			workerLLM = defaultLLM
		}
		if workerLLM != "" {
			workerLLM = r.config.ResolveID(workerLLM)
		}
		if workerLLM != "" && !seen[workerLLM] {
			seen[workerLLM] = true
			llms = append(llms, workerLLM)
		}

		// QA LLM (if enabled)
		if task.QA.Enabled {
			qaLLM := task.QA.LLMModelID
			if qaLLM == "" || qaLLM == "default" {
				qaLLM = defaultLLM
			}
			if qaLLM != "" {
				qaLLM = r.config.ResolveID(qaLLM)
			}
			if qaLLM != "" && !seen[qaLLM] {
				seen[qaLLM] = true
				llms = append(llms, qaLLM)
			}
		}
	}

	return llms
}

// resumeTaskHistory makes the history on file the task's history in memory,
// for a task re-entering with its work already done. The file is the source
// of truth: entries this process holds from before the file's last entry are
// dropped (another process wrote the file since, and its file includes what
// it needs), while entries recorded after it, which this process has not
// written yet (a QA attempt that was not saved to the result file), are kept.
func (r *Runner) resumeTaskHistory(taskUUID string, onFile []global.Message) {
	history := append([]global.Message(nil), onFile...)
	var last time.Time
	if n := len(onFile); n > 0 {
		last = onFile[n-1].Timestamp
	}
	for _, m := range r.getTaskHistory(taskUUID) {
		if m.Timestamp.After(last) {
			history = append(history, m)
		}
	}
	r.taskHistory.Store(taskUUID, history)
}

// getTaskHistory retrieves accumulated history for a task
func (r *Runner) getTaskHistory(taskUUID string) []global.Message {
	if existing, ok := r.taskHistory.Load(taskUUID); ok {
		return existing.([]global.Message)
	}
	return nil
}

// TaskStatusResult represents the status of tasks in a project
type TaskStatusResult struct {
	Project       string           `json:"project"`
	TotalTasks    int              `json:"total_tasks"`
	Pending       int              `json:"pending"`
	InProgress    int              `json:"in_progress"`
	Done          int              `json:"done"`
	Failed        int              `json:"failed"`
	RunInProgress bool             `json:"run_in_progress"`
	Tasks         []TaskStatusInfo `json:"tasks"`
	// Runs are the project's runs and dispatches in progress or interrupted
	// (omitted when there are none).
	Runs []RunStatusInfo `json:"runs,omitempty"`
}

// TaskStatusInfo represents basic task information for status checking
type TaskStatusInfo struct {
	ID     int    `json:"id"`
	Status string `json:"status"`
}

// GetTaskStatus returns the current status of tasks in a project
func (r *Runner) GetTaskStatus(project, path, taskType string) (*TaskStatusResult, error) {
	if !r.tasks.ProjectExists(project) {
		return nil, fmt.Errorf("project not found: %s", project)
	}

	// List task sets at path prefix (empty means all)
	taskSetList, err := r.tasks.ListTaskSets(project, path)
	if err != nil {
		return nil, fmt.Errorf("failed to list task sets: %w", err)
	}

	// Aggregate task counts across all task sets
	result := &TaskStatusResult{
		Project: project,
		Tasks:   []TaskStatusInfo{},
	}

	for _, taskSet := range taskSetList.TaskSets {
		for _, task := range taskSet.Tasks {
			// Apply type filter if provided
			if taskType != "" && task.Type != taskType {
				continue
			}

			result.TotalTasks++

			// Count by status
			switch task.Work.Status {
			case global.ExecutionStatusWaiting, global.ExecutionStatusRetry:
				result.Pending++
			case global.ExecutionStatusProcessing:
				result.InProgress++
			case global.ExecutionStatusDone:
				result.Done++
			case global.ExecutionStatusFailed:
				result.Failed++
			}

			// Add task info
			result.Tasks = append(result.Tasks, TaskStatusInfo{
				ID:     task.ID,
				Status: task.Work.Status,
			})
		}
	}

	// Check if a run is in progress: in this runner, or in any process
	// sharing the directory (a live run record), as task_run checks.
	runs, err := r.scanRunRecords(project)
	if err != nil {
		return nil, err
	}
	_, runInProgress := r.runningProjects.Load(project)
	result.RunInProgress = runInProgress || liveRunIn(runs, "")
	result.Runs = runStatuses(runs, path)

	return result, nil
}

// Run executes eligible tasks for a project in the background
// Returns immediately with the count of tasks queued
func (r *Runner) Run(ctx context.Context, req *global.RunRequest, notify CompletionSink) (*global.RunResult, error) {
	// The host's billing code is captured now, on the request's context: the
	// run continues on a detached context, by when it may have changed.
	billing := runBilling{explicit: req.Billing}
	if billing.explicit == "" {
		billing.host = r.hostBillingFor(ctx)
	}

	// Validate project exists, and name it as its directory is named.
	project, err := r.ProjectName(req.Project)
	if err != nil {
		return nil, err
	}
	canonical := *req
	canonical.Project = project
	req = &canonical

	// List task sets to determine if any require validation (i.e., have SkipValidation=false)
	taskSetListForCheck, err := r.tasks.ListTaskSets(req.Project, req.Path)
	if err != nil {
		return nil, fmt.Errorf("failed to list task sets: %w", err)
	}

	// Check if at least one taskset requires validation (SkipValidation=false)
	requiresValidation := false
	for _, ts := range taskSetListForCheck.TaskSets {
		if !ts.SkipValidation {
			requiresValidation = true
			break
		}
	}

	// Only check disclaimer_template if at least one eligible taskset has SkipValidation=false
	if requiresValidation {
		proj, err := r.projects.Get(req.Project)
		if err != nil {
			return nil, fmt.Errorf("failed to get project: %w", err)
		}
		if proj.DisclaimerTemplate == "" {
			return nil, fmt.Errorf("disclaimer_template is not configured for project %s: update project with disclaimer_template set to a playbook path or 'none'", req.Project)
		}
		// If "none", the report generation will use empty string (current behavior)
		// If a path, validate the file exists before starting
		if proj.DisclaimerTemplate != "none" {
			parts := strings.SplitN(proj.DisclaimerTemplate, "/", 2)
			if len(parts) < 2 {
				return nil, fmt.Errorf("invalid disclaimer_template format: must be 'playbook-name/path/to/file.md', got: %s", proj.DisclaimerTemplate)
			}
			fullPath := filepath.Join(r.config.PlaybooksDir(), parts[0], parts[1])
			if _, err := os.Stat(fullPath); os.IsNotExist(err) {
				return nil, fmt.Errorf("disclaimer template not found: %s", proj.DisclaimerTemplate)
			}
		}
	}

	// Check if a run is already in progress: in this runner, then in any
	// process sharing the directory (a live run record).
	alreadyRunning := &global.RunResult{
		Project:    req.Project,
		Path:       req.Path,
		TasksFound: 0,
		Message:    fmt.Sprintf("a run is already in progress for project: %s", req.Project),
	}
	if _, inThisRunner := r.runningProjects.LoadOrStore(req.Project, true); inThisRunner {
		return alreadyRunning, nil
	}
	run, start, err := r.startRun(RunRecord{
		ID:              req.RunID,
		Kind:            global.RunKindRun,
		Project:         req.Project,
		Path:            req.Path,
		Type:            req.Type,
		Parallel:        req.Parallel,
		Billing:         billing.explicit,
		HostBilling:     billing.host,
		Target:          req.Target,
		ConfirmDelivery: req.ConfirmDelivery,
	})
	if err != nil {
		r.runningProjects.Delete(req.Project)
		if errors.Is(err, errRunInProgress) {
			return alreadyRunning, nil
		}
		return nil, fmt.Errorf("failed to start run: %w", err)
	}
	// Every return before the run's goroutine starts ends the run here.
	launched := false
	defer func() {
		if !launched {
			run.finish()
			r.runningProjects.Delete(req.Project)
		}
	}()

	// The task sets at path (empty means all), listed by startRun.
	taskSetList := start.taskSets

	// Validate templates for task sets where SkipValidation=false
	var templateErrors []string
	for _, taskSet := range taskSetList.TaskSets {
		if taskSet.SkipValidation {
			continue
		}
		errors := r.validateTaskSetTemplates(req.Project, taskSet)
		for _, e := range errors {
			templateErrors = append(templateErrors, fmt.Sprintf("task set '%s': %s", taskSet.Path, e))
		}
	}
	if len(templateErrors) > 0 {
		return nil, fmt.Errorf("template validation failed:\n  - %s", strings.Join(templateErrors, "\n  - "))
	}

	// Collect eligible tasks from all task sets, and the task sets they are
	// in, leaving out those of dispatches in progress: they are running.
	taskSetList = withoutTaskSets(taskSetList, start.busySets)
	eligibleTasks, runTaskSets := collectEligible(taskSetList, req.Type)

	// The run reports on its own task sets and on those of the interrupted
	// runs it replaces.
	callbackSets := runTaskSets
	for _, path := range inheritedSets(start.covered) {
		if !slices.Contains(callbackSets, path) {
			callbackSets = append(callbackSets, path)
		}
	}

	// Create result
	result := &global.RunResult{
		Project:    req.Project,
		Path:       req.Path,
		TasksFound: len(eligibleTasks),
	}

	// Take over the interrupted runs it covers: their task sets first, then
	// their records, so that nothing they owed is lost if this process stops
	// in between.
	supersedes := make([]string, 0, len(start.covered))
	for _, rec := range start.covered {
		supersedes = append(supersedes, rec.ID)
	}
	if len(callbackSets) > 0 || len(supersedes) > 0 {
		if err := run.commitTaskSets(callbackSets, supersedes); err != nil {
			return nil, fmt.Errorf("failed to start run: %w", err)
		}
		r.takeOver(run, supersedes)
	}

	// If no tasks found and nothing is owed, release lock and return
	if len(callbackSets) == 0 {
		result.Message = "no eligible tasks found"
		return result, nil
	}
	if len(eligibleTasks) == 0 {
		result.Message = "no eligible tasks found; reporting on the interrupted run it replaces"
	} else {
		result.Message = fmt.Sprintf("%d tasks queued for execution", len(eligibleTasks))
	}

	// Prepare execution parameters. The run outlives the tool call, so detach
	// from the caller's cancellation (e.g. the stdio connection closing after the
	// response is returned) while keeping its values: a host dispatcher relies on
	// them for orchestration state such as sub-agent recursion depth.
	execParams := &runExecutionParams{
		ctx:           withActiveRun(withRunBilling(detachContext(ctx), billing), run),
		req:           req,
		taskSetList:   taskSetList,
		eligibleTasks: eligibleTasks,
		result:        result,
		notify:        notify,
		callbackSets:  callbackSets,
	}

	// Async execution - return immediately. The goroutine keeps updating result
	// (TasksExecuted and friends), so the caller gets a snapshot taken before it
	// starts rather than a pointer it would read while the run writes to it.
	snapshot := *result
	r.activeRuns.Add(1)
	launched = true
	go func() {
		defer r.activeRuns.Done()
		defer r.runningProjects.Delete(req.Project)
		// Runs first: the record is gone before the project is free again.
		defer run.end()
		defer r.takeOverAtEnd(run)
		r.executeRun(execParams)
	}()

	return &snapshot, nil
}

// runExecutionParams holds parameters for task execution
type runExecutionParams struct {
	ctx           context.Context
	req           *global.RunRequest
	taskSetList   *tasks.TaskSetListResult
	eligibleTasks []*global.Task
	result        *global.RunResult
	notify        CompletionSink // host completion sink; nil ⇒ no callback
	callbackSets  []string       // task sets owed a completion callback
}

// revisionSaved reports whether the result history shows work saved after
// the response of the task's last QA call (qaInvocations): the revision that
// call asked for has been saved. A file whose last QA response is an earlier
// call's has not caught up with the task, and proves nothing.
func revisionSaved(history []global.Message, qaInvocations int) bool {
	lastQA, lastWork := -1, -1
	for i, m := range history {
		if m.Type != "response" {
			continue
		}
		switch m.Role {
		case "qa":
			lastQA = i
		case "worker":
			lastWork = i
		}
	}
	return lastQA >= 0 && history[lastQA].Invocation == qaInvocations && lastWork > lastQA
}

// withoutTaskSets returns list without the task sets at the paths in skip.
func withoutTaskSets(list *tasks.TaskSetListResult, skip []string) *tasks.TaskSetListResult {
	if len(skip) == 0 {
		return list
	}
	out := &tasks.TaskSetListResult{}
	for _, ts := range list.TaskSets {
		if !slices.Contains(skip, ts.Path) {
			out.TaskSets = append(out.TaskSets, ts)
		}
	}
	out.Total = len(out.TaskSets)
	return out
}

// collectEligible returns the tasks of taskSetList that a run executes
// (waiting or retry, of taskType if set) and the task sets they are in.
func collectEligible(taskSetList *tasks.TaskSetListResult, taskType string) ([]*global.Task, []string) {
	var eligible []*global.Task
	var sets []string
	for _, taskSet := range taskSetList.TaskSets {
		for i := range taskSet.Tasks {
			task := &taskSet.Tasks[i]
			if task.Work.Status != global.ExecutionStatusWaiting && task.Work.Status != global.ExecutionStatusRetry {
				continue
			}
			if taskType != "" && task.Type != taskType {
				continue
			}
			eligible = append(eligible, task)
			if n := len(sets); n == 0 || sets[n-1] != taskSet.Path {
				sets = append(sets, taskSet.Path)
			}
		}
	}
	return eligible, sets
}

// executeRun performs the actual task execution, then reports: the report
// (for task sets that are validated) and a completion callback for every task
// set the run owes one. Every way the execution ends comes back here for the
// callbacks. A resumed run whose tasks had all finished before the
// interruption has no eligible tasks, and only reports.
func (r *Runner) executeRun(params *runExecutionParams) {
	// task_stop may stop the run from now on (watchStop); a forced stop
	// cancels ctx, which aborts the model calls out.
	ar := activeRunFrom(params.ctx)
	ctx, cancel := context.WithCancel(params.ctx)
	defer cancel()
	params.ctx = ctx
	ar.watchStop(cancel)

	var notice completionNotice
	if len(params.eligibleTasks) > 0 && !ar.stopRequested() {
		notice = r.executeEligible(params)
	}
	if ar.endWork() {
		r.giveBackAborted(params.req.Project, ar)
		rec := ar.record()
		r.logToProject(params.req.Project, fmt.Sprintf("Run %s stopped by task_stop: tasks not finished stay waiting; %s.", shortRunID(rec.ID), continueHint(&rec)))
		if notice.code != callbackErrorPreflight {
			notice = stopNotice()
		}
	}

	// Determine if any taskset requires report generation (has SkipValidation=false)
	needsReport := false
	for _, ts := range params.taskSetList.TaskSets {
		if !ts.SkipValidation {
			needsReport = true
			break
		}
	}

	// Auto-generate report only for tasksets with SkipValidation=false, and
	// not when the run never started its tasks.
	if needsReport && notice.code != callbackErrorPreflight {
		if _, err := r.generateAndSaveReport(params.req.Project, params.req.Path); err != nil {
			r.logger.Errorf("Failed to generate report for project %s: %v", params.req.Project, err)
		}
	}

	// Fire a completion callback for every taskset the run owes one: those
	// that had an eligible task when the run started (not historical task sets
	// that happen to share the path prefix, such as old dispatch/*), and those
	// of the interrupted runs it took over.
	r.deliverCompletions(params.req.Project, activeRunFrom(params.ctx), params.callbackSets, params.notify, notice)
}

// executeEligible runs the eligible tasks of a run: budget, pre-flight check,
// then the tasks, sequentially or in parallel. A failed pre-flight check is
// returned as the notice for the completion callbacks.
func (r *Runner) executeEligible(params *runExecutionParams) completionNotice {
	// Each task uses the limits of its own task set.
	limits := r.newTaskSetLimits(params.req.Project, params.taskSetList)
	setOf := make(map[string]string, len(params.eligibleTasks))
	for _, ts := range params.taskSetList.TaskSets {
		for _, task := range ts.Tasks {
			setOf[task.UUID] = ts.Path
		}
	}
	limitsOf := func(task *global.Task) global.Limits { return limits.forSet(setOf[task.UUID]) }

	// Calculate LLM call budget to prevent runaway costs
	budget := r.newRunBudget(params.eligibleTasks, limitsOf, 0.10)
	described := limits.describe(params.eligibleTasks, setOf)
	r.logger.Infof("Starting run for project %s: %d eligible tasks, LLM budget: %d calls (%s)",
		params.req.Project, len(params.eligibleTasks), budget.maxCalls, described)
	r.logToProject(params.req.Project, fmt.Sprintf("Run started: %d eligible tasks, LLM call budget: %d (%s)",
		len(params.eligibleTasks), budget.maxCalls, described))

	// Pre-flight LLM check: test all LLMs that will be used
	llmsToTest := r.collectUniqueLLMs(params.eligibleTasks)
	if len(llmsToTest) > 0 {
		r.logger.Infof("Pre-flight check: testing %d LLM(s) (%s)", len(llmsToTest), strings.Join(llmsToTest, ", "))
		r.logToProject(params.req.Project, fmt.Sprintf("Pre-flight check: testing %d LLM(s)", len(llmsToTest)))

		for _, llmID := range llmsToTest {
			available, err := r.llm.TestLLM(llmID)
			if err != nil {
				msg := fmt.Sprintf("Pre-flight check failed for %s: %v", llmID, err)
				r.logger.Errorf("%s", msg)
				r.logToProject(params.req.Project, msg)
				return completionNotice{code: callbackErrorPreflight, message: msg}
			}
			if !available {
				msg := fmt.Sprintf("Pre-flight check: LLM %s is not available (possibly rate limited)", llmID)
				r.logger.Errorf("Pre-flight check: LLM %s is not available", llmID)
				r.logToProject(params.req.Project, msg)
				return completionNotice{code: callbackErrorPreflight, message: msg}
			}
			r.logger.Infof("Pre-flight check: %s OK", llmID)
		}
		r.logger.Infof("Pre-flight check: all LLMs available, starting %d tasks", len(params.eligibleTasks))
		r.logToProject(params.req.Project, fmt.Sprintf("Pre-flight check passed, starting %d tasks", len(params.eligibleTasks)))
	}

	// Determine parallel mode: req.Parallel overrides taskset.Parallel
	runParallel := false
	if params.req.Parallel != nil {
		// Explicit override from task_run
		runParallel = *params.req.Parallel
	} else if len(params.taskSetList.TaskSets) > 0 {
		// Use taskset setting
		runParallel = params.taskSetList.TaskSets[0].Parallel
	}

	if runParallel && !r.config.Runner().ParallelAllowed() {
		r.logger.Warnf("Project %s: parallel execution requested but not allowed by runner configuration; running sequentially", params.req.Project)
		r.logToProject(params.req.Project, "Parallel execution requested but not allowed by runner configuration; running sequentially")
		runParallel = false
	}

	if runParallel {
		// Get max concurrency from config
		maxConcurrent := r.config.Runner().MaxConcurrent
		r.runParallel(params.ctx, params.req.Project, params.req.Path, params.req.Type, params.eligibleTasks, params.result, maxConcurrent, budget, limits)
	} else {
		r.runSequential(params.ctx, params.req.Project, params.req.Path, params.req.Type, params.eligibleTasks, params.result, budget, limits)
	}

	// Log budget usage
	r.logger.Infof("Run completed for project %s: executed=%d, succeeded=%d, failed=%d, skipped=%d, LLM calls: %d/%d",
		params.req.Project, params.result.TasksExecuted, params.result.TasksSucceeded, params.result.TasksFailed, params.result.TasksSkipped,
		budget.used(), budget.maxCalls)
	ended := "completed"
	if stopRequested(params.ctx) {
		ended = "stopped"
	}
	completionMsg := fmt.Sprintf("Run %s: executed=%d, succeeded=%d, failed=%d, skipped=%d, LLM calls: %d/%d",
		ended, params.result.TasksExecuted, params.result.TasksSucceeded, params.result.TasksFailed, params.result.TasksSkipped,
		budget.used(), budget.maxCalls)
	if budget.exceeded {
		completionMsg += " [BUDGET EXCEEDED - some tasks skipped]"
	}
	r.logToProject(params.req.Project, completionMsg)
	return completionNotice{}
}

// Wait blocks until all active runs complete. Used for graceful shutdown.
func (r *Runner) Wait() {
	r.activeRuns.Wait()
}

// IsRunning returns true if any runs are currently in progress.
func (r *Runner) IsRunning() bool {
	running := false
	r.runningProjects.Range(func(_, _ interface{}) bool {
		running = true
		return false // stop iteration
	})
	return running
}

// getTasksNeedingRetry returns the tasks a later round of the run executes:
// those under path, of taskType if set, in waiting or retry status, chosen as
// round 1 chose them (collectEligible). In a recorded run (ctx carries its
// record) only the run's own task sets count: a task set under the path that
// the run did not take, such as one of a dispatch in progress, is not the
// run's to execute.
func (r *Runner) getTasksNeedingRetry(ctx context.Context, project, path, taskType string) []*global.Task {
	taskSetList, err := r.tasks.ListTaskSets(project, path)
	if err != nil {
		r.logger.Warnf("Failed to list task sets for retry check: %v", err)
		return nil
	}
	if ar := activeRunFrom(ctx); ar != nil {
		own := ar.record().TaskSets
		ownList := &tasks.TaskSetListResult{}
		for _, ts := range taskSetList.TaskSets {
			if slices.Contains(own, ts.Path) {
				ownList.TaskSets = append(ownList.TaskSets, ts)
			}
		}
		taskSetList = ownList
	}
	tasksNeedingRetry, _ := collectEligible(taskSetList, taskType)
	return tasksNeedingRetry
}

// runSequential executes tasks one at a time.
// In sequential mode, tasks are assumed to be dependent on previous tasks completing.
// If a task is not done (failed, waiting, etc.), the pass ends and we move to the next round.
func (r *Runner) runSequential(ctx context.Context, project, path, taskType string, tasks []*global.Task, result *global.RunResult, budget *runBudget, limits *taskSetLimits) {
	maxRounds := r.config.Runner().MaxRounds
	runnerConfig := r.config.Runner()
	roundDelay := time.Duration(runnerConfig.RoundDelaySeconds) * time.Second
	recovery := newRecoveryState()

	// Process tasks in rounds until no more need processing
	for round := 1; round <= maxRounds; round++ {
		if stopRequested(ctx) {
			return
		}
		// Apply round delay before second and subsequent rounds
		if round > 1 && roundDelay > 0 {
			r.logger.Infof("Round delay: waiting %v before starting round %d", roundDelay, round)
			r.logToProject(project, fmt.Sprintf("Round delay: waiting %v before round %d", roundDelay, round))
			select {
			case <-ctx.Done():
				return
			case <-stopChan(ctx):
				return
			case <-time.After(roundDelay):
			}
		}

		var tasksToProcess []*global.Task

		if round == 1 {
			// First round uses the initial task list
			tasksToProcess = tasks
		} else {
			// Subsequent rounds re-fetch tasks in waiting status
			tasksToProcess = r.getTasksNeedingRetry(ctx, project, path, taskType)
			if len(tasksToProcess) == 0 {
				break // No more tasks need processing
			}
			r.logger.Infof("Round %d/%d: %d task(s) need processing", round, maxRounds, len(tasksToProcess))
			r.logToProject(project, fmt.Sprintf("Round %d/%d: %d task(s) need processing", round, maxRounds, len(tasksToProcess)))
		}

		passComplete := true // assume we'll complete the pass unless a task isn't done

		for _, task := range tasksToProcess {
			if ctx.Err() != nil || stopRequested(ctx) {
				return
			}

			// Check if we should abort due to recovery timeout
			if recovery.shouldAbort() {
				r.logger.Warnf("Recovery timeout reached, aborting run. Uncompleted tasks remain in waiting status.")
				r.logToProject(project, "Recovery timeout reached, aborting run. Uncompleted tasks remain in waiting status.")
				return
			}

			// Handle recovery mode - wait and probe before continuing
			if recovery.isInRecovery() {
				if !r.handleRecovery(ctx, project, recovery) {
					// Recovery failed or aborted
					return
				}
			}

			// Check if budget exceeded before starting task
			if budget != nil && budget.exceeded {
				r.logger.Warnf("Task %d: Skipping - LLM budget exceeded", task.ID)
				r.logToProject(project, fmt.Sprintf("Task %d: Skipped - LLM budget exceeded", task.ID))
				result.TasksSkipped++
				passComplete = false
				break // End this pass - budget exceeded
			}

			// Need to find the task set path for this task
			taskInfo, taskSetPath, err := r.tasks.GetTask(project, task.UUID)
			if err != nil {
				r.logger.Errorf("Task %d: Failed to get task set path: %v", task.ID, err)
				result.TasksSkipped++
				passComplete = false
				break // End this pass - can't proceed without task info
			}

			// Execute the task
			r.executeTaskWithRecovery(ctx, project, taskSetPath, taskInfo, result, budget, limits.forSet(taskSetPath), recovery)

			// Refresh task status after execution
			updatedTask, _, err := r.tasks.GetTask(project, task.UUID)
			if err != nil {
				r.logger.Errorf("Task %d: Failed to refresh task status: %v", task.ID, err)
				passComplete = false
				break
			}

			// Sequential mode: if task is not done, end this pass
			if updatedTask.Work.Status != global.ExecutionStatusDone {
				passComplete = false
				break // End this pass - task not complete, will retry next round
			}
		}

		// If we completed the pass with all tasks done, we're finished
		if passComplete {
			remaining := r.getTasksNeedingRetry(ctx, project, path, taskType)
			if len(remaining) == 0 {
				break // All done!
			}
		}
	}

	// Check if max rounds reached with tasks still waiting
	// Note: We don't mark tasks as failed here - they remain in waiting status
	// so a future run can pick them up
	remainingTasks := r.getTasksNeedingRetry(ctx, project, path, taskType)
	if len(remainingTasks) > 0 {
		r.logger.Warnf("Max rounds (%d) reached with %d task(s) still waiting", maxRounds, len(remainingTasks))
		r.logToProject(project, fmt.Sprintf("Max rounds (%d) reached with %d task(s) still waiting. Tasks remain in waiting status for future runs.", maxRounds, len(remainingTasks)))
	}
}

// runParallel executes tasks concurrently with a worker pool.
// In parallel mode, tasks are independent and can run concurrently.
// If a task fails, other tasks continue. Recovery mode is checked between rounds.
func (r *Runner) runParallel(ctx context.Context, project, path, taskType string, tasks []*global.Task, result *global.RunResult, maxConcurrent int, budget *runBudget, limits *taskSetLimits) {
	var mu sync.Mutex
	sem := make(chan struct{}, maxConcurrent)
	maxRounds := r.config.Runner().MaxRounds
	runnerConfig := r.config.Runner()
	roundDelay := time.Duration(runnerConfig.RoundDelaySeconds) * time.Second
	recovery := newRecoveryState()

	// Process tasks in rounds until no more need processing
	for round := 1; round <= maxRounds; round++ {
		if stopRequested(ctx) {
			return
		}
		// Apply round delay before second and subsequent rounds
		if round > 1 && roundDelay > 0 {
			r.logger.Infof("Round delay: waiting %v before starting round %d", roundDelay, round)
			r.logToProject(project, fmt.Sprintf("Round delay: waiting %v before round %d", roundDelay, round))
			select {
			case <-ctx.Done():
				return
			case <-stopChan(ctx):
				return
			case <-time.After(roundDelay):
			}
		}

		// Check if we should abort due to recovery timeout
		if recovery.shouldAbort() {
			r.logger.Warnf("Recovery timeout reached, aborting run. Uncompleted tasks remain in waiting status.")
			r.logToProject(project, "Recovery timeout reached, aborting run. Uncompleted tasks remain in waiting status.")
			return
		}

		// Handle recovery mode - wait and probe before continuing with this round
		if recovery.isInRecovery() {
			if !r.handleRecovery(ctx, project, recovery) {
				// Recovery failed or aborted
				return
			}
		}

		var tasksToProcess []*global.Task

		if round == 1 {
			// First round uses the initial task list
			tasksToProcess = tasks
		} else {
			// Subsequent rounds re-fetch tasks in waiting status
			tasksToProcess = r.getTasksNeedingRetry(ctx, project, path, taskType)
			if len(tasksToProcess) == 0 {
				break // No more tasks need processing
			}
			r.logger.Infof("Round %d/%d: %d task(s) need processing", round, maxRounds, len(tasksToProcess))
			r.logToProject(project, fmt.Sprintf("Round %d/%d: %d task(s) need processing", round, maxRounds, len(tasksToProcess)))
		}

		var wg sync.WaitGroup

		for _, task := range tasksToProcess {
			if ctx.Err() != nil || stopRequested(ctx) {
				wg.Wait() // Wait for in-flight tasks before returning
				return
			}

			// Check if budget exceeded before starting task
			if budget != nil && budget.exceeded {
				r.logger.Warnf("Task %d: Skipping - LLM budget exceeded", task.ID)
				r.logToProject(project, fmt.Sprintf("Task %d: Skipped - LLM budget exceeded", task.ID))
				mu.Lock()
				result.TasksSkipped++
				mu.Unlock()
				continue
			}

			wg.Add(1)
			sem <- struct{}{}

			go func(t *global.Task) {
				defer wg.Done()
				defer func() { <-sem }()
				if stopRequested(ctx) {
					return // stopped while it waited for a slot: it stays waiting
				}

				// Need to find the task set path for this task
				taskInfo, taskSetPath, err := r.tasks.GetTask(project, t.UUID)
				if err != nil {
					r.logger.Errorf("Task %d: Failed to get task set path: %v", t.ID, err)
					mu.Lock()
					result.TasksSkipped++
					mu.Unlock()
					return
				}

				localResult := &global.RunResult{}
				r.executeTask(ctx, project, taskSetPath, taskInfo, localResult, budget, limits.forSet(taskSetPath))

				// Merge results
				mu.Lock()
				result.TasksExecuted += localResult.TasksExecuted
				result.TasksSucceeded += localResult.TasksSucceeded
				result.TasksFailed += localResult.TasksFailed
				result.TasksSkipped += localResult.TasksSkipped
				mu.Unlock()

				// Check if task failed and we should enter recovery mode
				// This is checked after task completion to allow other workers to finish
				updatedTask, _, getErr := r.tasks.GetTask(project, t.UUID)
				if getErr == nil && updatedTask.Work.Status != global.ExecutionStatusDone && !stopRequested(ctx) {
					llmID := t.Work.LLMModelID
					if llmID == "" {
						llmID = r.config.DefaultLLM()
						if llmID == "" {
							enabledLLMs := r.config.EnabledLLMs()
							if len(enabledLLMs) > 0 {
								llmID = enabledLLMs[0].ID
							}
						}
					}
					// Resolve alias to canonical id so recovery state always stores canonical form
					llmID = r.config.ResolveID(llmID)
					llmConfig := r.llm.GetLLM(llmID)
					if llmConfig != nil && llmConfig.RecoveryConfig != nil {
						r.logger.Infof("Task %d: Failed - entering recovery mode for LLM %s", t.ID, llmID)
						r.logToProject(project, fmt.Sprintf("Task %d: Failed - entering recovery mode for LLM %s", t.ID, llmID))
						recovery.enterRecovery(llmID, llmConfig, updatedTask.Work.Billing)
					}
				}
			}(task)
		}

		wg.Wait()
	}

	// Check if max rounds reached with tasks still waiting
	// Note: We don't mark tasks as failed here - they remain in waiting status
	// so a future run can pick them up
	remainingTasks := r.getTasksNeedingRetry(ctx, project, path, taskType)
	if len(remainingTasks) > 0 {
		r.logger.Warnf("Max rounds (%d) reached with %d task(s) still waiting", maxRounds, len(remainingTasks))
		r.logToProject(project, fmt.Sprintf("Max rounds (%d) reached with %d task(s) still waiting. Tasks remain in waiting status for future runs.", maxRounds, len(remainingTasks)))
	}
}

// handleRecovery waits for recovery mode to complete by probing the LLM.
// Returns true if recovery succeeded (LLM is available), false if aborted or cancelled.
func (r *Runner) handleRecovery(ctx context.Context, project string, recovery *recoveryState) bool {
	for recovery.isInRecovery() {
		if stopRequested(ctx) {
			return false
		}
		// Check abort timeout
		if recovery.shouldAbort() {
			r.logger.Warnf("Project %s: Recovery timeout exceeded, aborting run", project)
			r.logToProject(project, "Recovery timeout exceeded, aborting run. Remaining tasks left in waiting status.")
			return false
		}

		// Wait for the scheduled duration
		waitDuration := recovery.getWaitDuration()
		llmID := recovery.getLLMID()
		r.logger.Infof("Project %s: Recovery mode - waiting %v before probing LLM %s", project, waitDuration, llmID)
		r.logToProject(project, fmt.Sprintf("Recovery mode: waiting %v before probing LLM %s", waitDuration, llmID))

		select {
		case <-ctx.Done():
			r.logger.Infof("Project %s: Run cancelled during recovery", project)
			return false
		case <-stopChan(ctx):
			r.logger.Infof("Project %s: Run stopped during recovery", project)
			return false
		case <-time.After(waitDuration):
		}

		// Probe the LLM with test prompt
		llmConfig := r.llm.GetLLM(llmID)
		if llmConfig == nil {
			r.logger.Errorf("Project %s: Recovery failed - LLM %s not found", project, llmID)
			recovery.exitRecovery()
			return false
		}

		testPrompt := "test"
		if llmConfig.RecoveryConfig != nil && llmConfig.RecoveryConfig.TestPrompt != "" {
			testPrompt = llmConfig.RecoveryConfig.TestPrompt
		}

		r.logger.Infof("Project %s: Probing LLM %s with test prompt", project, llmID)
		r.logToProject(project, fmt.Sprintf("Probing LLM %s", llmID))

		req := &llm.DispatchRequest{
			LLMID:   llmID,
			Prompt:  testPrompt,
			Billing: recovery.getBilling(),
		}
		result, err := r.llm.Dispatch(ctx, req)

		if err != nil {
			r.logger.Warnf("Project %s: Probe failed (infrastructure error): %v", project, err)
			r.logToProject(project, fmt.Sprintf("Probe failed: %v", err))
			recovery.advanceSchedule()
			continue
		}

		if result.ExitCode != 0 {
			r.logger.Warnf("Project %s: Probe failed (exit code %d)", project, result.ExitCode)
			r.logToProject(project, fmt.Sprintf("Probe failed: exit code %d", result.ExitCode))
			recovery.advanceSchedule()
			continue
		}

		// Probe succeeded - exit recovery mode
		r.logger.Infof("Project %s: Probe succeeded - LLM %s is available", project, llmID)
		r.logToProject(project, fmt.Sprintf("Probe succeeded - LLM %s is available, resuming tasks", llmID))
		recovery.exitRecovery()
		return true
	}

	return true
}

// executeTaskWithRecovery executes a task and enters recovery mode if it fails.
// This wrapper is used in sequential mode where we need to pause on failures.
func (r *Runner) executeTaskWithRecovery(ctx context.Context, project, path string, task *global.Task, result *global.RunResult, budget *runBudget, limits global.Limits, recovery *recoveryState) {
	// Check for cancellation
	select {
	case <-ctx.Done():
		return
	default:
	}

	// Execute the task
	r.executeTask(ctx, project, path, task, result, budget, limits)
	if stopRequested(ctx) {
		return // a task the stop left unfinished has not failed
	}

	// Check if the task failed - if so, we may need to enter recovery mode
	updatedTask, _, err := r.tasks.GetTask(project, task.UUID)
	if err != nil {
		r.logger.Warnf("Task %d: Failed to get task status after execution: %v", task.ID, err)
		return
	}

	// If task is not done (failed or retry status), check if we should enter recovery
	if updatedTask.Work.Status != global.ExecutionStatusDone {
		llmID := task.Work.LLMModelID
		if llmID == "" {
			llmID = r.config.DefaultLLM()
			if llmID == "" {
				enabledLLMs := r.config.EnabledLLMs()
				if len(enabledLLMs) > 0 {
					llmID = enabledLLMs[0].ID
				}
			}
		}
		// Resolve alias to canonical id so recovery state always stores canonical form
		llmID = r.config.ResolveID(llmID)

		llmConfig := r.llm.GetLLM(llmID)
		if llmConfig != nil && llmConfig.RecoveryConfig != nil {
			r.logger.Infof("Task %d: Failed - entering recovery mode for LLM %s", task.ID, llmID)
			r.logToProject(project, fmt.Sprintf("Task %d: Failed - entering recovery mode for LLM %s", task.ID, llmID))
			recovery.enterRecovery(llmID, llmConfig, updatedTask.Work.Billing)
		}
	}
}

// executeTask executes a single task
func (r *Runner) executeTask(ctx context.Context, project, path string, task *global.Task, result *global.RunResult, budget *runBudget, limits global.Limits) {
	// Panic recovery to prevent crashes
	defer func() {
		if rec := recover(); rec != nil {
			errMsg := fmt.Sprintf("PANIC in task execution: %v", rec)
			r.logger.Errorf("Task %d: %s", task.ID, errMsg)
			r.logToProject(project, fmt.Sprintf("Task %d crashed: %v", task.ID, rec))
			r.finishTask(project, path, task, "", errMsg, "", "", result, limits, false, "")
		}
	}()

	// Wait for rate limiter
	r.logger.Infof("Task %d: Waiting for rate limiter", task.ID)
	if _, ok := r.rateLimiter.WaitOrStop(stopChan(ctx)); !ok {
		return // the run was stopped (task_stop) while it waited
	}
	r.logger.Infof("Task %d: Rate limiter passed", task.ID)
	if stopRequested(ctx) {
		return // the run was stopped (task_stop): the task stays as it is
	}

	// Resolve and stamp the billing code before any model call, including the
	// QA-only path below.
	r.resolveBilling(ctx, project, task)

	// Check if work has already completed successfully (has results file with worker response)
	// This prevents re-calling the worker LLM when only QA needs to be retried
	resultsDir := r.tasks.GetResultsDir(project)
	resultPath := filepath.Join(resultsDir, task.UUID+".json")
	if data, err := os.ReadFile(resultPath); err == nil {
		var existingResult global.TaskResult
		if err := json.Unmarshal(data, &existingResult); err == nil && existingResult.Worker.Status == global.ExecutionStatusDone {
			// Work already completed - skip to QA workflow if needed
			r.logger.Infof("Task %d: Work already completed (found existing result), checking QA status", task.ID)
			r.logToProject(project, fmt.Sprintf("Task %d: Work already completed, checking QA", task.ID))

			// The QA and revision writers replace the result file's history
			// with this process's, so start from the history on file: another
			// process may have done the work, or later steps, since this one
			// last touched the task.
			r.resumeTaskHistory(task.UUID, existingResult.History)

			// Update local task with the response for QA
			task.Work.Status = global.ExecutionStatusDone

			// QA asked for a revision. If the revision was saved but the
			// task's status was not (the process stopped in between), QA
			// reviews it now; otherwise revise now, then QA goes on as usual.
			if task.QA.Enabled && task.QA.Status == global.ExecutionStatusDone && task.QA.Verdict == global.QAVerdictFail &&
				revisionSaved(existingResult.History, task.QA.Invocations) {
				r.logger.Infof("Task %d: revision already saved, starting QA on it", task.ID)
				r.logToProject(project, fmt.Sprintf("Task %d: Revision already saved, checking it with QA", task.ID))
				if _, err := r.tasks.UpdateTask(project, task.UUID, map[string]interface{}{
					"work": map[string]interface{}{"status": global.ExecutionStatusDone},
				}); err != nil {
					r.logger.Errorf("Task %d: failed to save work status: %v", task.ID, err)
					return
				}
				r.executeQAWorkflow(ctx, project, path, task, result, budget, limits)
				return
			}
			if task.QA.Enabled && task.QA.Status == global.ExecutionStatusDone && task.QA.Verdict == global.QAVerdictFail {
				r.logger.Infof("Task %d: QA asked for a revision, starting it", task.ID)
				if r.reviseAfterQAFail(ctx, project, path, task, budget, limits) {
					r.executeQAWorkflow(ctx, project, path, task, result, budget, limits)
				}
				return
			}

			// Check if QA needs to be run
			if task.QA.Enabled && task.QA.Status != global.ExecutionStatusDone {
				r.logger.Infof("Task %d: QA enabled and not complete, starting QA workflow", task.ID)
				r.executeQAWorkflow(ctx, project, path, task, result, budget, limits)
			}
			return
		}
	}

	// Determine which LLM will be used (host-dispatch: the host selects it).
	llmID, ok := r.dispatchLLMID(task.Work.LLMModelID)
	if !ok {
		r.logToProject(project, fmt.Sprintf("Task %d: Failed - no LLMs are enabled", task.ID))
		r.logger.Errorf("Task %d: Failed - no LLMs are enabled", task.ID)
		r.failTaskPreExecution(project, task, "no_llm_enabled", "no LLMs are enabled", result)
		return
	}
	// Store resolved canonical LLM ID for result file
	task.Work.LLMModelID = llmID

	// Load the task's knowledge before any invocation is counted: a task whose
	// required records cannot be provided fails now, without retry.
	knowledgeText, err := r.knowledgeSection(ctx, task)
	if err != nil && callAborted(ctx) {
		return // cut off by a forced stop: nothing has been counted yet
	}
	if err != nil {
		r.logToProject(project, fmt.Sprintf("Task %d: Failed - %v", task.ID, err))
		r.logger.Errorf("Task %d: Failed - %v", task.ID, err)
		r.failTaskPreExecution(project, task, global.ErrorCodeKnowledgeFailed, err.Error(), result)
		return
	}

	// Update task metadata but keep status as 'waiting' until fully complete
	// This ensures restarts will pick up interrupted tasks
	r.logger.Infof("Task %d: Updating task metadata (status stays waiting until complete)", task.ID)
	if task.Work.Invocations == 0 {
		// A new execution (a new task, or one that was reset): history kept
		// in memory from an earlier execution is not part of it.
		r.taskHistory.Delete(task.UUID)
	}
	now := time.Now()
	task.Work.Invocations++
	task.Work.LastAttemptAt = &now
	task.UpdatedAt = now

	// Save task metadata update (status remains 'waiting')
	updates := map[string]interface{}{
		"work": map[string]interface{}{
			"invocations":     task.Work.Invocations,
			"last_attempt_at": &now,
		},
	}
	if _, err := r.tasks.UpdateTask(project, task.UUID, updates); err != nil {
		r.logger.Warnf("Task %d: Failed to save task metadata: %v", task.ID, err)
	}

	result.TasksExecuted++
	r.logger.Infof("Task %d: Beginning execution", task.ID)

	// Build prompt from instructions_file, instructions, prompt
	r.logger.Infof("Task %d: Building prompt", task.ID)
	fullPrompt, err := r.buildPrompt(project, path, task, knowledgeText)
	if err != nil {
		r.logger.Errorf("Task %d: Failed to build prompt: %v", task.ID, err)
		r.logToProject(project, fmt.Sprintf("Task %d: Failed to build prompt: %v", task.ID, err))
		r.recordHistory(project, task.UUID, "system", "error", fmt.Sprintf("Failed to build prompt: %v", err), "", task.Work.Invocations)
		r.finishTask(project, path, task, "", err.Error(), "", "", result, limits, false, "")
		return
	}
	promptSize := len(fullPrompt)
	r.logger.Infof("Task %d: Prompt built (%d bytes)", task.ID, promptSize)

	// Record worker prompt in history
	r.recordHistory(project, task.UUID, "worker", "prompt", fullPrompt, llmID, task.Work.Invocations)

	// Check budget before LLM call
	if !budget.checkAndIncrement() {
		r.logger.Warnf("Task %d: LLM budget exceeded, skipping", task.ID)
		r.logToProject(project, fmt.Sprintf("Task %d: LLM budget exceeded, skipping", task.ID))
		r.finishTask(project, path, task, "", "LLM budget exceeded", fullPrompt, "", result, limits, false, "")
		return
	}

	// Call LLM - get exec info for detailed logging
	execInfo := r.llm.GetExecInfo(llmID)
	displayName := llmID
	mode := "command"
	promptInput := "args"
	if execInfo != nil {
		mode = execInfo.Mode
		promptInput = execInfo.PromptInput
	}
	r.logger.Infof("Task %d: Calling LLM: %s, mode: %s, prompt: %s, size: %d bytes", task.ID, displayName, mode, promptInput, promptSize)
	r.logToProject(project, fmt.Sprintf("Task %d: Calling LLM: %s, mode: %s, prompt: %s, size: %d bytes", task.ID, displayName, mode, promptInput, promptSize))

	dispatchReq := &llm.DispatchRequest{
		LLMID:   llmID,
		Prompt:  fullPrompt,
		Billing: task.Work.Billing,
	}

	r.logger.Infof("Task %d: Dispatching to LLM service", task.ID)
	r.logLLMDispatch(task.ID, project, path, llmID, len(fullPrompt))
	llmStartTime := time.Now()
	dispatchResult, err := r.dispatchTask(ctx, task.UUID, global.RunStageWorker, dispatchReq)
	if errors.Is(err, errCallAborted) {
		r.logToProject(project, fmt.Sprintf("Task %d: worker call aborted by task_stop", task.ID))
		return // given back as the run ends (giveBackAborted)
	}

	// Handle infrastructure errors (command couldn't execute at all)
	if err != nil {
		r.logger.Errorf("Task %d: Infrastructure error: %v", task.ID, err)
		r.logToProject(project, fmt.Sprintf("Task %d: Infrastructure error: %v", task.ID, err))
		r.recordHistoryError(task.UUID, "worker", err.Error(), llmID, task.Work.Invocations)
		// Emit a finish record for the infra failure so log scrapes always
		// see a paired dispatch/finish event.
		r.logLLMFinish(task.ID, llmID, nil, err.Error())

		// A permanent error (e.g. the host refusing to nest deeper, or an
		// unknown model hint) can never succeed on retry: fail the task now
		// rather than burning the infrastructure-retry budget on it.
		if llm.IsPermanent(err) {
			r.logger.Errorf("Task %d: Permanent dispatch error, not retrying: %v", task.ID, err)
			r.logToProject(project, fmt.Sprintf("Task %d: Permanent dispatch error, not retrying: %v", task.ID, err))
			r.finishTaskWithTerminalError(project, task, fmt.Sprintf("permanent dispatch error: %s", err.Error()), "dispatch_permanent_error", fullPrompt, result)
			return
		}

		// Increment infrastructure retry counter
		task.Work.InfraRetries++
		if task.Work.InfraRetries >= limits.MaxRetries {
			r.logger.Errorf("Task %d: Max infrastructure retries (%d) exceeded", task.ID, limits.MaxRetries)
			r.logToProject(project, fmt.Sprintf("Task %d: Max infrastructure retries exceeded", task.ID))
			r.finishTaskWithTerminalError(project, task, fmt.Sprintf("max infrastructure retries exceeded: %s", err.Error()), "infra_max_retries_exceeded", fullPrompt, result)
		} else {
			// Schedule retry
			r.logger.Infof("Task %d: Will retry (%d/%d infrastructure retries)", task.ID, task.Work.InfraRetries, limits.MaxRetries)
			r.logToProject(project, fmt.Sprintf("Task %d: Will retry (%d/%d infrastructure retries)", task.ID, task.Work.InfraRetries, limits.MaxRetries))
			updates := map[string]interface{}{
				"work": map[string]interface{}{
					"status":        global.ExecutionStatusRetry,
					"error":         err.Error(),
					"infra_retries": task.Work.InfraRetries,
				},
			}
			if _, updateErr := r.tasks.UpdateTask(project, task.UUID, updates); updateErr != nil {
				r.logger.Errorf("Task %d: Failed to save retry status: %v", task.ID, updateErr)
			}
			result.TasksFailed++
		}
		return
	}

	// LLM was invoked - record response with full details. Treat envelope
	// errors (Codex turn.failed, Claude is_error, etc.) the same way as a
	// non-zero exit code so they enter the retry path rather than the
	// schema-validation path.
	llmElapsed := time.Since(llmStartTime).Seconds()
	providerError := dispatchResult.ProviderReportedError()
	dispatchFailed := dispatchResult.ExitCode != 0 || providerError
	finishErrMsg := ""
	if dispatchFailed {
		finishErrMsg = dispatchErrorMessage(dispatchResult)
	}
	r.logLLMFinish(task.ID, llmID, dispatchResult, finishErrMsg)
	r.logToProject(project, fmt.Sprintf("Task %d: LLM finished exit_code=%d success=%t bytes_received=%d duration_ms=%d (wall=%.1fs)",
		task.ID, dispatchResult.ExitCode, dispatchResult.Success, dispatchResult.BytesReceived, dispatchResult.DurationMs, llmElapsed))

	// Record response in history with full DispatchResult
	r.recordHistoryResponse(task.UUID, "worker", dispatchResult, llmID, task.Work.Invocations)

	// Check for dispatch failure: non-zero exit code OR provider-reported error envelope.
	if dispatchFailed {
		errorMsg := finishErrMsg
		r.logger.Warnf("Task %d: %s", task.ID, errorMsg)
		r.logToProject(project, fmt.Sprintf("Task %d: %s", task.ID, errorMsg))

		// Check if we're under the invocation limit
		if task.Work.Invocations >= limits.MaxWorker {
			r.logger.Errorf("Task %d: Max worker invocations (%d) exceeded", task.ID, limits.MaxWorker)
			r.finishTask(project, path, task, "", errorMsg, fullPrompt, dispatchResult.Stderr, result, limits, false, dispatchResult.StopReason)
		} else {
			// Schedule retry
			r.logger.Infof("Task %d: Will retry (%d/%d worker invocations)", task.ID, task.Work.Invocations, limits.MaxWorker)
			r.logToProject(project, fmt.Sprintf("Task %d: Will retry (%d/%d worker invocations)", task.ID, task.Work.Invocations, limits.MaxWorker))
			updates := map[string]interface{}{
				"work": map[string]interface{}{
					"status": global.ExecutionStatusRetry,
					"error":  errorMsg,
				},
			}
			if _, updateErr := r.tasks.UpdateTask(project, task.UUID, updates); updateErr != nil {
				r.logger.Errorf("Task %d: Failed to save retry status: %v", task.ID, updateErr)
			}
			result.TasksFailed++
		}
		return
	}

	// Success - use parsed Text as response; only fall back to raw Stdout if parsing did not succeed
	response := dispatchResult.Text
	if response == "" && !dispatchResult.ResponseParsed {
		response = dispatchResult.Stdout
	}
	r.logger.Infof("Task %d: Saving result", task.ID)
	r.finishTask(project, path, task, response, "", fullPrompt, dispatchResult.Stderr, result, limits, dispatchResult.NormalTermination, dispatchResult.StopReason)

	// Check if QA is enabled after successful work completion
	if task.QA.Enabled && task.Work.Status == global.ExecutionStatusDone {
		r.logger.Infof("Task %d: QA enabled, starting QA workflow", task.ID)
		r.executeQAWorkflow(ctx, project, path, task, result, budget, limits)
	}

	// Log final "Finished" status for terminal states only
	// Re-fetch task to get final status after all updates
	finalTask, _, err := r.tasks.GetTask(project, task.UUID)
	if err == nil {
		r.logTaskFinished(project, finalTask)
	}
}

// loadInstructionsFile loads instructions from the appropriate source
func (r *Runner) loadInstructionsFile(project string, task *global.Task) (string, error) {
	source := task.Work.InstructionsFileSource
	if source == "" {
		source = "project" // Default
	}

	var content string
	var err error

	switch source {
	case "project":
		content, err = r.tasks.GetProjectFile(project, task.Work.InstructionsFile)
		if err != nil {
			return "", fmt.Errorf("failed to load instructions file %s from project: %w", task.Work.InstructionsFile, err)
		}

	case "playbook":
		if r.playbooks == nil {
			return "", fmt.Errorf("playbooks service not available")
		}
		// instructions_file should be "playbook-name/path/to/file.md"
		// Parse playbook name and path
		parts := strings.SplitN(task.Work.InstructionsFile, "/", 2)
		if len(parts) != 2 {
			return "", fmt.Errorf("invalid playbook instructions_file format (expected 'playbook-name/path'): %s", task.Work.InstructionsFile)
		}
		playbookName := parts[0]
		path := parts[1]

		item, err := r.playbooks.GetFile(playbookName, path, 0, 0)
		if err != nil {
			return "", fmt.Errorf("failed to load instructions file %s from playbook %s: %w", path, playbookName, err)
		}
		content = item.Content

	case "reference":
		if r.reference == nil {
			return "", fmt.Errorf("reference service not available")
		}
		item, err := r.reference.Get(task.Work.InstructionsFile, 0, 0)
		if err != nil {
			return "", fmt.Errorf("failed to load instructions file %s from reference: %w", task.Work.InstructionsFile, err)
		}
		content = item.Content

	default:
		return "", fmt.Errorf("invalid instructions_file_source: %s (must be project, playbook, or reference)", source)
	}

	// Replace <project> placeholders with actual project name (cross-project isolation)
	content = strings.ReplaceAll(content, "<project>", project)
	content = strings.ReplaceAll(content, "\"<project>\"", fmt.Sprintf("\"%s\"", project))

	return content, nil
}

// templateLoaders returns the sources a project's report templates,
// template manifests, and response schemas are looked up in. The order is
// reporting.Loaders': playbook, project, then reference.
func (r *Runner) templateLoaders(project string) reporting.Loaders {
	var l reporting.Loaders
	if r.playbooks != nil {
		l.Playbook = reporting.ContentLoaderFunc(func(path string) (string, error) {
			parts := strings.SplitN(path, "/", 2)
			if len(parts) < 2 {
				return "", fmt.Errorf("invalid playbook path: %s (expected playbook-name/path)", path)
			}
			item, err := r.playbooks.GetFile(parts[0], parts[1], 0, 0)
			if err != nil {
				return "", err
			}
			return item.Content, nil
		})
	}
	if r.tasks != nil {
		l.Project = reporting.ContentLoaderFunc(func(path string) (string, error) {
			return r.tasks.GetProjectFile(project, path)
		})
	}
	if r.reference != nil {
		l.Reference = reporting.ContentLoaderFunc(func(path string) (string, error) {
			item, err := r.reference.Get(path, 0, 0)
			if err != nil {
				return "", err
			}
			return item.Content, nil
		})
	}
	return l
}

// reporterFor returns a reporter that finds the project's templates.
func (r *Runner) reporterFor(project string) *reporting.Reporter {
	return reporting.New(r.logger, reporting.WithLoaders(r.templateLoaders(project)), reporting.WithFileModes(r.config.DirMode(), r.config.FileMode()))
}

// ResponseSchema returns the response schema schemaPath names: an inline JSON
// schema (text starting with '{') as is, otherwise the file found by the one
// lookup task_run uses (playbook, project, then reference). The error wraps
// reporting.ErrNotFound when no source has the file.
func (r *Runner) ResponseSchema(project, schemaPath string) (string, error) {
	if strings.HasPrefix(strings.TrimSpace(schemaPath), "{") {
		return schemaPath, nil
	}
	return r.templateLoaders(project).Find(schemaPath)
}

// loadSchemaContent loads schema content from a path, as ResponseSchema
// does. It returns "" when there is none.
func (r *Runner) loadSchemaContent(project, schemaPath string) string {
	if schemaPath == "" {
		return ""
	}
	content, err := r.ResponseSchema(project, schemaPath)
	if err != nil {
		r.logger.Warnf("Failed to load schema from path: %s", schemaPath)
		return ""
	}
	return content
}

// templateFileExists checks if a template file exists (may be empty), as
// templateLoaders finds it.
func (r *Runner) templateFileExists(project, templatePath string) bool {
	if templatePath == "" {
		return false
	}
	_, err := r.templateLoaders(project).Find(templatePath)
	return err == nil
}

// validateTaskSetTemplates validates that all required templates in a task set exist
// Worker templates are REQUIRED. QA templates are required if any task has QA enabled.
// For manifest files (.json), all referenced template files must exist.
// Returns a list of errors for any missing or invalid templates.
func (r *Runner) validateTaskSetTemplates(project string, ts *global.TaskSet) []string {
	var errors []string

	// Worker response template is REQUIRED
	if ts.WorkerResponseTemplate == "" {
		errors = append(errors, "worker_response_template is required but not specified")
	} else {
		content := r.loadSchemaContent(project, ts.WorkerResponseTemplate)
		if content == "" {
			errors = append(errors, fmt.Sprintf("worker_response_template not found: %s", ts.WorkerResponseTemplate))
		}
	}

	// Worker report template is REQUIRED
	if ts.WorkerReportTemplate == "" {
		errors = append(errors, "worker_report_template is required but not specified")
	} else {
		// For manifest files, validate all referenced templates
		errs := r.validateReportTemplate(project, ts.WorkerReportTemplate, "worker_report_template")
		errors = append(errors, errs...)
	}

	// Check if any task has QA enabled
	qaEnabled := false
	for _, task := range ts.Tasks {
		if task.QA.Enabled {
			qaEnabled = true
			break
		}
	}

	// QA templates are required if any task has QA enabled
	if qaEnabled {
		// QA response template is REQUIRED when QA is enabled
		if ts.QAResponseTemplate == "" {
			errors = append(errors, "qa_response_template is required (QA is enabled) but not specified")
		} else {
			content := r.loadSchemaContent(project, ts.QAResponseTemplate)
			if content == "" {
				errors = append(errors, fmt.Sprintf("qa_response_template not found: %s", ts.QAResponseTemplate))
			}
		}

		// QA report template is REQUIRED when QA is enabled
		if ts.QAReportTemplate == "" {
			errors = append(errors, "qa_report_template is required (QA is enabled) but not specified")
		} else {
			// For manifest files, validate all referenced templates
			errs := r.validateReportTemplate(project, ts.QAReportTemplate, "qa_report_template")
			errors = append(errors, errs...)
		}
	}

	return errors
}

// validateReportTemplate validates a report template path (single .md or .json manifest)
// For manifest files, validates that all referenced template files exist
func (r *Runner) validateReportTemplate(project, templatePath, templateName string) []string {
	var errors []string

	// First check if the template path itself exists
	content := r.loadSchemaContent(project, templatePath)
	if content == "" {
		errors = append(errors, fmt.Sprintf("%s not found: %s", templateName, templatePath))
		return errors
	}

	// If it's a manifest file (.json), parse and validate all referenced templates
	if strings.HasSuffix(templatePath, ".json") {
		var configs []global.ReportTemplateConfig
		if err := json.Unmarshal([]byte(content), &configs); err != nil {
			errors = append(errors, fmt.Sprintf("%s manifest parse error: %v", templateName, err))
			return errors
		}

		if len(configs) == 0 {
			errors = append(errors, fmt.Sprintf("%s manifest is empty", templateName))
			return errors
		}

		// Validate each file in the manifest
		manifestDir := filepath.Dir(templatePath)
		for _, config := range configs {
			if config.File == "" {
				errors = append(errors, fmt.Sprintf("%s manifest: entry with suffix '%s' has empty file path", templateName, config.Suffix))
				continue
			}

			// Resolve relative path from manifest location
			var resolvedPath string
			if filepath.IsAbs(config.File) {
				resolvedPath = config.File
			} else {
				resolvedPath = filepath.Join(manifestDir, config.File)
			}

			if !r.templateFileExists(project, resolvedPath) {
				errors = append(errors, fmt.Sprintf("%s manifest: template file not found: %s (suffix: %s)", templateName, resolvedPath, config.Suffix))
			}
		}
	}

	return errors
}

// buildPrompt builds the full prompt from project context, instructions_file, instructions_text, and prompt
func (r *Runner) buildPrompt(project, path string, task *global.Task, knowledgeText string) (string, error) {
	var sb strings.Builder

	// 0. Always inject project name (mandatory for cross-project isolation)
	sb.WriteString("=== PROJECT CONTEXT ===\n\n")
	fmt.Fprintf(&sb, "Project: %s\n", project)
	sb.WriteString("IMPORTANT: Use this project name (with source=project) for ALL file operations (file_list, file_get, file_search).\n\n")

	// Append optional user-defined context if available
	if proj, err := r.projects.Get(project); err == nil && proj.Context != "" {
		sb.WriteString(proj.Context)
		sb.WriteString("\n\n")
	}

	// 1. Load instructions from file if specified
	if task.Work.InstructionsFile != "" {
		content, err := r.loadInstructionsFile(project, task)
		if err != nil {
			return "", err
		}
		sb.WriteString(content)
		sb.WriteString("\n\n")
	}

	// 2. Append inline instructions text if specified
	if task.Work.InstructionsText != "" {
		sb.WriteString(task.Work.InstructionsText)
		sb.WriteString("\n\n")
	}

	// 2.5. Insert the task's knowledge, if any
	sb.WriteString(knowledgeText)

	// 3. Append task-specific prompt with separator
	if task.Work.Prompt != "" {
		sb.WriteString("=== TASK PROMPT ===\n\n")
		sb.WriteString(task.Work.Prompt)
		sb.WriteString("\n\n")
	}

	// 4. Include expected response schema with clear instructions if configured
	if taskSet, err := r.tasks.GetTaskSet(project, path); err == nil && taskSet.WorkerResponseTemplate != "" {
		schema := r.loadSchemaContent(project, taskSet.WorkerResponseTemplate)
		if schema != "" {
			sb.WriteString("=== REQUIRED RESPONSE FORMAT ===\n\n")
			sb.WriteString("IMPORTANT: You MUST respond with a valid JSON object that matches the schema below.\n")
			sb.WriteString("Your response will be validated against this schema. If validation fails, you will be asked to retry.\n\n")
			sb.WriteString("Expected JSON Schema:\n```json\n")
			sb.WriteString(schema)
			sb.WriteString("\n```\n\n")
		}
	}

	// 5. If there was a previous schema error, include it for retry
	if task.Work.Error != "" && task.Work.Invocations > 0 && strings.Contains(task.Work.Error, "schema") {
		sb.WriteString("=== PREVIOUS ATTEMPT FAILED - PLEASE FIX ===\n\n")
		sb.WriteString("Your previous response did not match the required schema. Please review the errors below and provide a corrected response.\n\n")
		sb.WriteString("Validation errors from your previous response:\n")
		sb.WriteString(task.Work.Error)
		sb.WriteString("\n\n")
	}

	return sb.String(), nil
}

// finishTaskWithTerminalError marks a task as failed with no further retries,
// recording finalError on the task and writing a result file tagged with reason.
func (r *Runner) finishTaskWithTerminalError(project string, task *global.Task, finalError, reason, fullPrompt string, result *global.RunResult) {
	updates := map[string]interface{}{
		"work": map[string]interface{}{
			"status":        global.ExecutionStatusFailed,
			"error":         finalError,
			"infra_retries": task.Work.InfraRetries,
		},
	}
	if _, err := r.tasks.UpdateTask(project, task.UUID, updates); err != nil {
		r.logger.Errorf("Task %d: Failed to save failed status: %v", task.ID, err)
	}

	// Write result file with history for debugging
	r.writeFailedTaskResult(project, task, fullPrompt, "", finalError, reason)

	result.TasksFailed++
}

// finishTask completes a task with success or failure
// llmStderr is optional stderr output from LLM command (pass empty string if not applicable)
// normalTermination and stopReason describe how the LLM terminated (only meaningful on success path)
func (r *Runner) finishTask(project, path string, task *global.Task, response, errorMsg, fullPrompt, llmStderr string, result *global.RunResult, limits global.Limits, normalTermination bool, stopReason string) {
	now := time.Now()

	updates := make(map[string]interface{})
	workUpdates := make(map[string]interface{})

	if errorMsg != "" {
		// Failure
		isFinalFailure := task.Work.Invocations >= limits.MaxWorker
		if isFinalFailure {
			workUpdates["status"] = global.ExecutionStatusFailed
			r.logToProject(project, fmt.Sprintf("Task %d: Failed (max worker invocations reached): %s", task.ID, errorMsg))
			r.logger.Errorf("Task %d: Failed (max worker invocations reached): %s", task.ID, errorMsg)
		} else {
			workUpdates["status"] = global.ExecutionStatusWaiting // Allow retry
			r.logToProject(project, fmt.Sprintf("Task %d: Failed, will retry (%d/%d): %s", task.ID, task.Work.Invocations, limits.MaxWorker, errorMsg))
			r.logger.Warnf("Task %d: Failed, will retry (%d/%d): %s", task.ID, task.Work.Invocations, limits.MaxWorker, errorMsg)
		}
		workUpdates["error"] = errorMsg
		updates["work"] = workUpdates
		result.TasksFailed++

		// Save task updates
		if _, err := r.tasks.UpdateTask(project, task.UUID, updates); err != nil {
			r.logger.Errorf("Task %d: Failed to save task status: %v", task.ID, err)
		}

		// Write result file with history for debugging (only on final failure)
		if isFinalFailure {
			r.writeFailedTaskResult(project, task, fullPrompt, response, errorMsg, "max_invocations_exceeded")
		}
	} else {
		// Validate response against task set schema if configured (skip if SkipValidation=true).
		// ExtractJSON is only applied when a schema is configured (avoids corrupting plain-text responses).
		if taskSet, err := r.tasks.GetTaskSet(project, path); err == nil && taskSet.WorkerResponseTemplate != "" && !taskSet.SkipValidation {
			response = templates.ExtractJSON(response)
			schema := r.loadSchemaContent(project, taskSet.WorkerResponseTemplate)
			if schema != "" {
				validationResult, validationErr := r.validator.ValidateJSON([]byte(response), schema)
				if validationErr != nil || (validationResult != nil && !validationResult.Valid) {
					// Build error details
					var errorMessages []string
					var rawErrors []string
					var errorType string

					if validationErr != nil {
						errorType = "parse_error"
						errorMessages = []string{fmt.Sprintf("Failed to parse response: %v", validationErr)}
						rawErrors = errorMessages
					} else {
						errorType = "schema_validation"
						errorMessages = validationResult.Errors
						rawErrors = validationResult.RawErrors
					}

					summary := formatValidationSummary(errorMessages)
					canRetry := task.Work.Invocations < limits.MaxWorker

					// Write error details to file
					errorDetails := &ValidationErrorDetails{
						TaskID:           task.ID,
						TaskUUID:         task.UUID,
						TaskTitle:        task.Title,
						Timestamp:        time.Now(),
						Phase:            "worker",
						ErrorType:        errorType,
						Summary:          summary,
						ValidationErrors: errorMessages,
						RawErrors:        rawErrors,
						LLMResponse:      response,
						LLMStderr:        llmStderr,
						ExpectedSchema:   schema,
						Invocation:       task.Work.Invocations,
						LLMModelID:       task.Work.LLMModelID,
						History:          r.getTaskHistory(task.UUID),
					}
					errorFilename, writeErr := r.writeErrorFile(project, errorDetails)
					if writeErr != nil {
						r.logger.Warnf("Task %d: Failed to write error file: %v", task.ID, writeErr)
						errorFilename = "(failed to write)"
					}

					// Log brief message with file reference
					r.logger.Warnf("Task %d: Worker schema validation failed (%d errors). Details: results/%s", task.ID, len(errorMessages), errorFilename)
					r.logToProject(project, fmt.Sprintf("Task %d: Worker schema validation failed (%d errors). Details: results/%s", task.ID, len(errorMessages), errorFilename))

					// Record in history (without the full schema)
					historyMsg := fmt.Sprintf("Worker schema validation failed:\n- %s", strings.Join(errorMessages, "\n- "))
					r.recordHistory(project, task.UUID, "system", "validation", historyMsg, task.Work.LLMModelID, task.Work.Invocations)

					if canRetry {
						workUpdates["status"] = global.ExecutionStatusWaiting // Allow retry
						r.logToProject(project, fmt.Sprintf("Task %d: Schema validation failed, will retry (%d/%d)", task.ID, task.Work.Invocations, limits.MaxWorker))
						r.logger.Warnf("Task %d: Schema validation failed, will retry (%d/%d)", task.ID, task.Work.Invocations, limits.MaxWorker)
					} else {
						workUpdates["status"] = global.ExecutionStatusFailed
						r.logToProject(project, fmt.Sprintf("Task %d: Schema validation failed, max retries reached", task.ID))
						r.logger.Errorf("Task %d: Schema validation failed, max retries reached (%d/%d)", task.ID, task.Work.Invocations, limits.MaxWorker)
					}
					workUpdates["error"] = historyMsg
					updates["work"] = workUpdates
					result.TasksFailed++

					if _, err := r.tasks.UpdateTask(project, task.UUID, updates); err != nil {
						r.logger.Errorf("Task %d: Failed to save task status: %v", task.ID, err)
					}

					// Write result file with history for final failures
					if !canRetry {
						r.writeFailedTaskResult(project, task, fullPrompt, response, historyMsg, errorType)
					}
					return
				}
				r.logger.Infof("Task %d: Response validated against schema", task.ID)
			}
		}

		// Success
		task.Work.Status = global.ExecutionStatusDone // Update local status for QA check
		workUpdates["error"] = ""

		// Only persist 'done' status if QA is NOT enabled
		// If QA is enabled, status stays 'waiting' until QA completes
		if !task.QA.Enabled {
			workUpdates["status"] = global.ExecutionStatusDone
		}
		// Note: if QA enabled, status remains 'waiting' - will be set to 'done' after QA completes

		responseSize := len(response)
		r.logToProject(project, fmt.Sprintf("Task %d: Worker completed successfully (response: %d bytes)", task.ID, responseSize))
		r.logger.Infof("Task %d: Worker completed successfully (response: %d bytes)", task.ID, responseSize)

		// Save result to file with complete audit trail
		taskResult := global.TaskResult{
			TaskID:      task.ID,
			TaskUUID:    task.UUID,
			TaskTitle:   task.Title,
			TaskType:    task.Type,
			CreatedAt:   task.CreatedAt,
			CompletedAt: now,
			Worker: global.WorkerResult{
				InstructionsFile:       task.Work.InstructionsFile,
				InstructionsFileSource: task.Work.InstructionsFileSource,
				InstructionsText:       task.Work.InstructionsText,
				TaskPrompt:             task.Work.Prompt,
				FullPrompt:             fullPrompt,
				Response:               response,
				LLMModelID:             task.Work.LLMModelID,
				Invocations:            task.Work.Invocations,
				Status:                 global.ExecutionStatusDone,
				NormalTermination:      normalTermination,
				StopReason:             stopReason,
			},
			History: r.getTaskHistory(task.UUID),
		}

		// Save individual result file
		resultsDir := r.tasks.GetResultsDir(project)
		if err := global.MkdirAllExact(resultsDir, r.config.DirMode()); err != nil {
			r.logger.Warnf("Task %d: Failed to create results directory: %v", task.ID, err)
		} else {
			resultFilename := task.UUID + ".json"
			resultPath := filepath.Join(resultsDir, resultFilename)
			resultData, err := json.MarshalIndent(taskResult, "", "  ")
			if err == nil {
				if writeErr := global.AtomicWrite(resultPath, resultData, r.config.DirMode(), r.config.FileMode()); writeErr != nil {
					r.logger.Warnf("Task %d: Failed to save result file: %v", task.ID, writeErr)
				} else {
					r.logger.Infof("Task %d: Results written to %s (%d bytes)", task.ID, resultFilename, len(resultData))
					r.logToProject(project, fmt.Sprintf("Task %d: Results written to %s", task.ID, resultFilename))
				}
			} else {
				r.logger.Warnf("Task %d: Failed to marshal result: %v", task.ID, err)
			}
		}

		// Note: result is stored in results/<uuid>.json, not in tasks.json
		updates["work"] = workUpdates
		result.TasksSucceeded++

		// Save task updates
		if _, err := r.tasks.UpdateTask(project, task.UUID, updates); err != nil {
			r.logger.Errorf("Task %d: Failed to save task status: %v", task.ID, err)
		}
	}
}

// failTaskPreExecution marks a task as terminally failed before any LLM execution
// can be attempted (e.g. no enabled LLMs). It updates the task status, writes a
// failure result file, and increments the run's TasksFailed counter.
func (r *Runner) failTaskPreExecution(project string, task *global.Task, errorCode, errorMsg string, result *global.RunResult) {
	updates := map[string]interface{}{
		"work": map[string]interface{}{
			"status":     global.ExecutionStatusFailed,
			"error":      errorMsg,
			"error_code": errorCode,
		},
	}
	if _, err := r.tasks.UpdateTask(project, task.UUID, updates); err != nil {
		r.logger.Errorf("Task %d: Failed to save pre-execution failed status: %v", task.ID, err)
	}

	// Mirror the persisted state on the in-memory copy for any subsequent reads.
	task.Work.Status = global.ExecutionStatusFailed
	task.Work.Error = errorMsg
	task.Work.ErrorCode = errorCode

	r.writeFailedTaskResult(project, task, "", "", errorMsg, errorCode)

	if result != nil {
		result.TasksFailed++
	}
}

// writeFailedTaskResult writes a result file for a failed task, preserving history for debugging.
// errorCode is an optional machine-readable failure code (empty when not classified).
func (r *Runner) writeFailedTaskResult(project string, task *global.Task, fullPrompt, response, errorMsg, errorCode string) {
	now := time.Now()

	taskResult := global.TaskResult{
		TaskID:      task.ID,
		TaskUUID:    task.UUID,
		TaskTitle:   task.Title,
		TaskType:    task.Type,
		CreatedAt:   task.CreatedAt,
		CompletedAt: now,
		Worker: global.WorkerResult{
			InstructionsFile:       task.Work.InstructionsFile,
			InstructionsFileSource: task.Work.InstructionsFileSource,
			InstructionsText:       task.Work.InstructionsText,
			TaskPrompt:             task.Work.Prompt,
			FullPrompt:             fullPrompt,
			Response:               response,
			LLMModelID:             task.Work.LLMModelID,
			Invocations:            task.Work.Invocations,
			Status:                 global.ExecutionStatusFailed,
			Error:                  errorMsg,
			ErrorCode:              errorCode,
		},
		History: r.getTaskHistory(task.UUID),
	}

	resultsDir := r.tasks.GetResultsDir(project)
	if err := global.MkdirAllExact(resultsDir, r.config.DirMode()); err != nil {
		r.logger.Warnf("Task %d: Failed to create results directory: %v", task.ID, err)
		return
	}

	resultFilename := task.UUID + ".json"
	resultPath := filepath.Join(resultsDir, resultFilename)
	resultData, err := json.MarshalIndent(taskResult, "", "  ")
	if err != nil {
		r.logger.Warnf("Task %d: Failed to marshal failed result: %v", task.ID, err)
		return
	}

	if writeErr := global.AtomicWrite(resultPath, resultData, r.config.DirMode(), r.config.FileMode()); writeErr != nil {
		r.logger.Warnf("Task %d: Failed to save failed result file: %v", task.ID, writeErr)
	} else {
		r.logger.Infof("Task %d: Failed task results written to %s (%d bytes)", task.ID, resultFilename, len(resultData))
		r.logToProject(project, fmt.Sprintf("Task %d: Failed task results written to %s", task.ID, resultFilename))
	}
}

// GetResults retrieves task results
func (r *Runner) GetResults(req *global.ResultsRequest) (*global.ResultsResponse, error) {
	if !r.tasks.ProjectExists(req.Project) {
		return nil, fmt.Errorf("project not found: %s", req.Project)
	}

	// Compile regex patterns if provided
	var workerRegex, qaRegex *regexp.Regexp
	var err error
	if req.WorkerPattern != "" {
		workerRegex, err = regexp.Compile(req.WorkerPattern)
		if err != nil {
			return nil, fmt.Errorf("invalid worker_pattern regex: %w", err)
		}
	}
	if req.QAPattern != "" {
		qaRegex, err = regexp.Compile(req.QAPattern)
		if err != nil {
			return nil, fmt.Errorf("invalid qa_pattern regex: %w", err)
		}
	}

	// If a specific task ID is requested, return single result
	if req.TaskID != nil {
		// Search for the task by ID across all task sets
		taskSetList, err := r.tasks.ListTaskSets(req.Project, req.Path)
		if err != nil {
			return nil, fmt.Errorf("failed to list task sets: %w", err)
		}

		for _, taskSet := range taskSetList.TaskSets {
			for _, task := range taskSet.Tasks {
				if task.ID == *req.TaskID {
					// Check status filter
					if req.Status != "" && task.Work.Status != req.Status {
						return &global.ResultsResponse{
							Project:       req.Project,
							Path:          req.Path,
							TotalCount:    0,
							ReturnedCount: 0,
							Results:       []global.TaskResult{},
						}, nil
					}

					// Load result file if task is done
					if task.Work.Status == global.ExecutionStatusDone {
						resultPath := filepath.Join(r.tasks.GetResultsDir(req.Project), task.UUID+".json")
						data, err := os.ReadFile(resultPath)
						if err != nil {
							return nil, fmt.Errorf("failed to read result file: %w", err)
						}

						var taskResult global.TaskResult
						if err := json.Unmarshal(data, &taskResult); err != nil {
							return nil, fmt.Errorf("failed to parse result file: %w", err)
						}

						// Apply regex filter (OR logic)
						if !r.matchesPatterns(taskResult, workerRegex, qaRegex) {
							return &global.ResultsResponse{
								Project:       req.Project,
								Path:          req.Path,
								TotalCount:    0,
								ReturnedCount: 0,
								Results:       []global.TaskResult{},
							}, nil
						}

						// Return summary or full result
						if req.Summary {
							return &global.ResultsResponse{
								Project:       req.Project,
								Path:          req.Path,
								TotalCount:    1,
								ReturnedCount: 1,
								Summaries: []global.TaskResultSummary{{
									TaskID:     taskResult.TaskID,
									TaskUUID:   taskResult.TaskUUID,
									TaskTitle:  taskResult.TaskTitle,
									WorkStatus: taskResult.Worker.Status,
								}},
							}, nil
						}

						return &global.ResultsResponse{
							Project:       req.Project,
							Path:          req.Path,
							TotalCount:    1,
							ReturnedCount: 1,
							Results:       []global.TaskResult{taskResult},
						}, nil
					}

					// Task exists but not completed
					return &global.ResultsResponse{
						Project:       req.Project,
						Path:          req.Path,
						TotalCount:    0,
						ReturnedCount: 0,
						Results:       []global.TaskResult{},
					}, nil
				}
			}
		}

		return nil, fmt.Errorf("task not found: id=%d", *req.TaskID)
	}

	// List task sets at path
	taskSetList, err := r.tasks.ListTaskSets(req.Project, req.Path)
	if err != nil {
		return nil, fmt.Errorf("failed to list task sets: %w", err)
	}

	// Collect all completed tasks
	allResults := make([]global.TaskResult, 0)
	resultsDir := r.tasks.GetResultsDir(req.Project)

	for _, taskSet := range taskSetList.TaskSets {
		for _, task := range taskSet.Tasks {
			// Apply status filter
			if req.Status != "" && task.Work.Status != req.Status {
				continue
			}

			// Only include completed tasks
			if task.Work.Status == global.ExecutionStatusDone {
				resultPath := filepath.Join(resultsDir, task.UUID+".json")
				data, err := os.ReadFile(resultPath)
				if err != nil {
					r.logger.Warnf("Failed to read result file for task %s: %v", task.UUID, err)
					continue
				}

				var taskResult global.TaskResult
				if err := json.Unmarshal(data, &taskResult); err != nil {
					r.logger.Warnf("Failed to parse result file for task %s: %v", task.UUID, err)
					continue
				}

				// Apply regex filter (OR logic)
				if !r.matchesPatterns(taskResult, workerRegex, qaRegex) {
					continue
				}

				allResults = append(allResults, taskResult)
			}
		}
	}

	// Apply pagination
	total := len(allResults)
	offset := req.Offset
	limit := req.Limit

	if limit <= 0 {
		limit = global.DefaultLimit
	}

	if offset >= total {
		allResults = []global.TaskResult{}
	} else {
		end := offset + limit
		if end > total {
			end = total
		}
		allResults = allResults[offset:end]
	}

	// Return summary or full results
	if req.Summary {
		summaries := make([]global.TaskResultSummary, len(allResults))
		for i, result := range allResults {
			summaries[i] = global.TaskResultSummary{
				TaskID:     result.TaskID,
				TaskUUID:   result.TaskUUID,
				TaskTitle:  result.TaskTitle,
				WorkStatus: result.Worker.Status,
			}
		}
		return &global.ResultsResponse{
			Project:       req.Project,
			Path:          req.Path,
			TotalCount:    total,
			ReturnedCount: len(summaries),
			Offset:        offset,
			Summaries:     summaries,
		}, nil
	}

	return &global.ResultsResponse{
		Project:       req.Project,
		Path:          req.Path,
		TotalCount:    total,
		ReturnedCount: len(allResults),
		Offset:        offset,
		Results:       allResults,
	}, nil
}

// matchesPatterns checks if a task result matches the provided regex patterns.
// Uses OR logic: if both patterns are provided, task matches if either matches.
// If no patterns provided, returns true.
func (r *Runner) matchesPatterns(result global.TaskResult, workerRegex, qaRegex *regexp.Regexp) bool {
	// No patterns means no filtering
	if workerRegex == nil && qaRegex == nil {
		return true
	}

	// OR logic: match if either pattern matches
	if workerRegex != nil && workerRegex.MatchString(result.Worker.Response) {
		return true
	}
	if qaRegex != nil && result.QA != nil && qaRegex.MatchString(result.QA.Response) {
		return true
	}

	// If patterns were provided but none matched
	return false
}

// ValidateTaskInstructions validates task instructions without loading files
func ValidateTaskInstructions(instructionsFile, instructionsFileSource string) error {
	if instructionsFile == "" {
		return nil // No instructions file specified
	}

	source := instructionsFileSource
	if source == "" {
		source = "project" // Default
	}

	switch source {
	case "project":
		// Project files can be any relative path
		return nil

	case "playbook":
		// Must be in format "playbook-name/path"
		parts := strings.SplitN(instructionsFile, "/", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return fmt.Errorf("invalid playbook instructions_file format - must be 'playbook-name/path/to/file', got: %s", instructionsFile)
		}
		return nil

	case "reference":
		// Reference files can be any path
		return nil

	default:
		return fmt.Errorf("invalid instructions_file_source: %s (must be project, playbook, or reference)", source)
	}
}

// executeQAWorkflow executes the QA workflow after successful work completion
func (r *Runner) executeQAWorkflow(ctx context.Context, project, path string, task *global.Task, result *global.RunResult, budget *runBudget, limits global.Limits) {
	r.logger.Infof("Task %d: Starting QA workflow (invocations: %d, max: %d)", task.ID, task.QA.Invocations, limits.MaxQA)
	r.logToProject(project, fmt.Sprintf("Task %d: Starting QA workflow", task.ID))

	for task.QA.Invocations < limits.MaxQA {
		if stopRequested(ctx) {
			r.leaveForNextRun(project, task)
			return
		}
		// Check budget before QA call
		if budget != nil && budget.exceeded {
			r.logger.Warnf("Task %d: LLM budget exceeded, stopping QA workflow", task.ID)
			r.logToProject(project, fmt.Sprintf("Task %d: LLM budget exceeded, QA stopped", task.ID))
			return
		}

		// Execute QA
		err := r.executeQA(ctx, project, path, task, budget, limits)
		if errors.Is(err, errCallAborted) {
			r.logToProject(project, fmt.Sprintf("Task %d: QA call aborted by task_stop", task.ID))
			return // given back as the run ends (giveBackAborted)
		}
		if err != nil {
			// Check if it's a schema validation error that can be retried
			if sve, ok := IsSchemaValidationError(err); ok {
				if sve.CanRetry {
					r.logger.Infof("Task %d: QA schema validation failed, will retry (%d/%d). Error file: results/%s",
						task.ID, task.QA.Invocations, limits.MaxQA, sve.ErrorFilename)
					r.logToProject(project, fmt.Sprintf("Task %d: QA schema validation failed, will retry (%d/%d)",
						task.ID, task.QA.Invocations, limits.MaxQA))
					// Continue the loop to retry
					continue
				}
				// Max retries reached - status already set to failed in executeQA
				r.logger.Errorf("Task %d: QA schema validation failed, max retries reached (%d/%d)",
					task.ID, task.QA.Invocations, limits.MaxQA)
				r.logToProject(project, fmt.Sprintf("Task %d: QA schema validation failed, max retries reached",
					task.ID))
				return
			}

			// Other errors - mark as failed
			r.logger.Errorf("Task %d: QA execution failed: %v", task.ID, err)
			r.logToProject(project, fmt.Sprintf("Task %d: QA execution failed: %v", task.ID, err))

			// Mark both QA and Work as failed to prevent infinite retry rounds
			qaUpdates := map[string]interface{}{
				"work": map[string]interface{}{
					"status": global.ExecutionStatusFailed,
				},
				"qa": map[string]interface{}{
					"status": global.ExecutionStatusFailed,
				},
			}
			if _, updateErr := r.tasks.UpdateTask(project, task.UUID, qaUpdates); updateErr != nil {
				r.logger.Errorf("Task %d: Failed to save QA failure status: %v", task.ID, updateErr)
			}
			return
		}

		// Handle QA verdict
		switch task.QA.Verdict {
		case global.QAVerdictPass:
			r.logger.Infof("Task %d: QA passed", task.ID)
			r.logToProject(project, fmt.Sprintf("Task %d: QA passed", task.ID))
			return

		case global.QAVerdictEscalate:
			r.logger.Warnf("Task %d: QA escalated - cannot be resolved by QA", task.ID)
			r.logToProject(project, fmt.Sprintf("Task %d: QA escalated", task.ID))
			// Status is already set to "done" with verdict "escalate" - no further action needed
			return

		case global.QAVerdictFail:
			if !r.reviseAfterQAFail(ctx, project, path, task, budget, limits) {
				return
			}
		}
	}
}

// reviseAfterQAFail handles a QA verdict "fail": the task fails if QA has
// had its last call, and is otherwise revised with the QA feedback. It
// returns true when QA should run again on the revised work.
func (r *Runner) reviseAfterQAFail(ctx context.Context, project, path string, task *global.Task, budget *runBudget, limits global.Limits) bool {
	// Check if we can retry
	if task.QA.Invocations >= limits.MaxQA {
		r.logger.Warnf("Task %d: QA failed and max QA invocations reached (%d/%d)", task.ID, task.QA.Invocations, limits.MaxQA)
		r.logToProject(project, fmt.Sprintf("Task %d: QA failed, max invocations reached", task.ID))

		// Mark both QA and Work as failed to prevent infinite retry rounds
		qaUpdates := map[string]interface{}{
			"work": map[string]interface{}{
				"status": global.ExecutionStatusFailed,
			},
			"qa": map[string]interface{}{
				"status": global.ExecutionStatusFailed,
			},
		}
		if _, updateErr := r.tasks.UpdateTask(project, task.UUID, qaUpdates); updateErr != nil {
			r.logger.Errorf("Task %d: Failed to save QA failure status: %v", task.ID, updateErr)
		}
		return false
	}

	// Check budget before revision. The task ends as it is: done, with QA
	// verdict fail.
	if budget != nil && budget.exceeded {
		r.logger.Warnf("Task %d: LLM budget exceeded, stopping QA workflow", task.ID)
		r.logToProject(project, fmt.Sprintf("Task %d: LLM budget exceeded, revision stopped", task.ID))
		if _, updateErr := r.tasks.UpdateTask(project, task.UUID, map[string]interface{}{
			"work": map[string]interface{}{"status": global.ExecutionStatusDone},
		}); updateErr != nil {
			r.logger.Errorf("Task %d: Failed to save work status: %v", task.ID, updateErr)
		}
		return false
	}

	// A stopped run starts no revision: the task stays waiting with its QA
	// verdict, and the next run revises it.
	if stopRequested(ctx) {
		r.logToProject(project, fmt.Sprintf("Task %d: revision not started: the run was stopped (task_stop); the next task_run revises it", task.ID))
		return false
	}

	// Revise work with QA feedback
	r.logger.Infof("Task %d: QA verdict 'fail', revising work (%d/%d)", task.ID, task.QA.Invocations, limits.MaxQA)
	r.logToProject(project, fmt.Sprintf("Task %d: QA failed, revising work (%d/%d)", task.ID, task.QA.Invocations, limits.MaxQA))

	if err := r.reviseWork(ctx, project, path, task, budget, limits); err != nil {
		if errors.Is(err, errCallAborted) {
			r.logToProject(project, fmt.Sprintf("Task %d: revision call aborted by task_stop", task.ID))
			return false // given back as the run ends (giveBackAborted)
		}
		r.logger.Errorf("Task %d: Work revision failed: %v", task.ID, err)
		r.logToProject(project, fmt.Sprintf("Task %d: Work revision failed: %v", task.ID, err))

		// Mark both QA and Work as failed to prevent infinite retry rounds
		qaUpdates := map[string]interface{}{
			"work": map[string]interface{}{
				"status": global.ExecutionStatusFailed,
			},
			"qa": map[string]interface{}{
				"status":      global.ExecutionStatusFailed,
				"invocations": task.QA.Invocations,
			},
		}
		if _, updateErr := r.tasks.UpdateTask(project, task.UUID, qaUpdates); updateErr != nil {
			r.logger.Errorf("Task %d: Failed to save QA failure status: %v", task.ID, updateErr)
		}
		return false
	}
	return true
}

// executeQA executes the QA step for a task
func (r *Runner) executeQA(ctx context.Context, project, path string, task *global.Task, budget *runBudget, limits global.Limits) error {
	r.logger.Infof("Task %d: Executing QA", task.ID)

	// QA checks the answer against the same knowledge the worker had.
	knowledgeText, err := r.knowledgeSection(ctx, task)
	if err != nil {
		if callAborted(ctx) {
			return errCallAborted // nothing counted yet
		}
		return err
	}

	// Increment QA invocation count
	task.QA.Invocations++

	// Build QA prompt
	qaPrompt, err := r.buildQAPrompt(project, path, task, knowledgeText)
	if err != nil {
		return fmt.Errorf("failed to build QA prompt: %w", err)
	}

	qaPromptSize := len(qaPrompt)
	r.logger.Infof("Task %d: QA prompt built (%d bytes)", task.ID, qaPromptSize)

	// Determine QA LLM (host-dispatch: the host selects it).
	qaLLMID, ok := r.dispatchLLMID(task.QA.LLMModelID)
	if !ok {
		return fmt.Errorf("no LLMs are enabled")
	}
	// Store resolved canonical LLM ID back to task so results always record canonical form
	task.QA.LLMModelID = qaLLMID

	// Get exec info for detailed logging
	qaExecInfo := r.llm.GetExecInfo(qaLLMID)
	qaDisplayName := qaLLMID
	qaMode := "command"
	qaPromptInput := "args"
	if qaExecInfo != nil {
		qaMode = qaExecInfo.Mode
		qaPromptInput = qaExecInfo.PromptInput
	}
	r.logger.Infof("Task %d: Calling QA LLM: %s, mode: %s, prompt: %s, size: %d bytes", task.ID, qaDisplayName, qaMode, qaPromptInput, qaPromptSize)
	r.logToProject(project, fmt.Sprintf("Task %d: Calling QA LLM: %s, mode: %s, prompt: %s, size: %d bytes", task.ID, qaDisplayName, qaMode, qaPromptInput, qaPromptSize))

	// Record QA prompt in history
	r.recordHistory(project, task.UUID, "qa", "prompt", qaPrompt, qaLLMID, task.QA.Invocations)

	// Update QA status to processing with invocation count
	qaUpdates := map[string]interface{}{
		"qa": map[string]interface{}{
			"status":      global.ExecutionStatusProcessing,
			"invocations": task.QA.Invocations,
		},
	}
	if _, err := r.tasks.UpdateTask(project, task.UUID, qaUpdates); err != nil {
		r.logger.Warnf("Task %d: Failed to save QA processing status: %v", task.ID, err)
	}

	// Check budget before LLM call
	if !budget.checkAndIncrement() {
		return fmt.Errorf("LLM budget exceeded")
	}

	// Call LLM
	dispatchReq := &llm.DispatchRequest{
		LLMID:   qaLLMID,
		Prompt:  qaPrompt,
		Billing: task.Work.Billing,
	}

	r.logLLMDispatch(task.ID, project, path, qaLLMID, len(qaPrompt))
	qaLLMStartTime := time.Now()
	dispatchResult, err := r.dispatchTask(ctx, task.UUID, global.RunStageQA, dispatchReq)
	if errors.Is(err, errCallAborted) {
		return err
	}
	if err != nil {
		r.recordHistory(project, task.UUID, "system", "error", fmt.Sprintf("QA LLM call failed: %v", err), qaLLMID, task.QA.Invocations)
		r.logLLMFinish(task.ID, qaLLMID, nil, err.Error())
		return fmt.Errorf("QA LLM call failed: %w", err)
	}

	// Extract response text using parsed output, fall back to raw stdout
	qaResponse := dispatchResult.Text
	if qaResponse == "" {
		qaResponse = dispatchResult.Stdout
	}

	qaLLMElapsed := time.Since(qaLLMStartTime).Seconds()
	r.logLLMFinish(task.ID, qaLLMID, dispatchResult, "")
	r.logToProject(project, fmt.Sprintf("Task %d: QA LLM exited with code %d and returned %d bytes in %.1fs", task.ID, dispatchResult.ExitCode, len(qaResponse), qaLLMElapsed))

	// Record QA response in history with full DispatchResult (raw response before JSON extraction)
	r.recordHistoryResponse(task.UUID, "qa", dispatchResult, qaLLMID, task.QA.Invocations)

	// Validate QA response against task set schema if configured.
	// ExtractJSON is only applied when a schema is configured (avoids corrupting plain-text responses).
	if taskSet, err := r.tasks.GetTaskSet(project, path); err == nil && taskSet.QAResponseTemplate != "" {
		qaResponse = templates.ExtractJSON(qaResponse)
		schema := r.loadSchemaContent(project, taskSet.QAResponseTemplate)
		if schema != "" {
			validationResult, validationErr := r.validator.ValidateJSON([]byte(qaResponse), schema)
			if validationErr != nil || (validationResult != nil && !validationResult.Valid) {
				// Build error details
				var errorMessages []string
				var rawErrors []string
				var errorType string

				if validationErr != nil {
					errorType = "parse_error"
					errorMessages = []string{fmt.Sprintf("Failed to parse response: %v", validationErr)}
					rawErrors = errorMessages
				} else {
					errorType = "schema_validation"
					errorMessages = validationResult.Errors
					rawErrors = validationResult.RawErrors
				}

				summary := formatValidationSummary(errorMessages)
				canRetry := task.QA.Invocations < limits.MaxQA

				// Write error details to file
				errorDetails := &ValidationErrorDetails{
					TaskID:           task.ID,
					TaskUUID:         task.UUID,
					TaskTitle:        task.Title,
					Timestamp:        time.Now(),
					Phase:            "qa",
					ErrorType:        errorType,
					Summary:          summary,
					ValidationErrors: errorMessages,
					RawErrors:        rawErrors,
					LLMResponse:      qaResponse,
					LLMStderr:        dispatchResult.Stderr,
					ExpectedSchema:   schema,
					Invocation:       task.QA.Invocations,
					LLMModelID:       qaLLMID,
					History:          r.getTaskHistory(task.UUID),
				}
				errorFilename, writeErr := r.writeErrorFile(project, errorDetails)
				if writeErr != nil {
					r.logger.Warnf("Task %d: Failed to write error file: %v", task.ID, writeErr)
					errorFilename = "(failed to write)"
				}

				// Log brief message with file reference
				r.logger.Warnf("Task %d: QA schema validation failed (%d errors). Details: results/%s", task.ID, len(errorMessages), errorFilename)
				r.logToProject(project, fmt.Sprintf("Task %d: QA schema validation failed (%d errors). Details: results/%s", task.ID, len(errorMessages), errorFilename))

				// Record in history (without the full schema)
				historyMsg := fmt.Sprintf("QA schema validation failed:\n- %s", strings.Join(errorMessages, "\n- "))
				r.recordHistory(project, task.UUID, "system", "validation", historyMsg, qaLLMID, task.QA.Invocations)

				// Save QA response and error for audit trail and retry prompt
				qaUpdates = map[string]interface{}{
					"qa": map[string]interface{}{
						"result":      qaResponse,
						"error":       historyMsg,
						"invocations": task.QA.Invocations,
					},
				}

				// Set status based on retry capability
				if canRetry {
					qaUpdates["qa"].(map[string]interface{})["status"] = global.ExecutionStatusWaiting
				} else {
					qaUpdates["qa"].(map[string]interface{})["status"] = global.ExecutionStatusFailed
					// Also mark work as failed to prevent infinite retry rounds
					qaUpdates["work"] = map[string]interface{}{
						"status": global.ExecutionStatusFailed,
					}
				}

				if _, updateErr := r.tasks.UpdateTask(project, task.UUID, qaUpdates); updateErr != nil {
					r.logger.Warnf("Task %d: Failed to save QA error state: %v", task.ID, updateErr)
				}

				return &SchemaValidationError{
					Phase:            "qa",
					ValidationErrors: errorMessages,
					ErrorFilename:    errorFilename,
					CanRetry:         canRetry,
				}
			}
			r.logger.Infof("Task %d: QA response validated against schema", task.ID)
		}
	}

	// Parse QA response to extract verdict
	qaResult, err := r.validator.ParseQAResponse([]byte(qaResponse))
	if err != nil {
		return fmt.Errorf("failed to parse QA response: %w", err)
	}

	r.logger.Infof("Task %d: QA response parsed (verdict: %s)", task.ID, qaResult.Verdict)

	// Store resolved canonical LLM ID for result file (mirrors worker/revision pattern)
	task.QA.LLMModelID = qaLLMID

	// Update task with QA results AND set work.status to done: the task is
	// complete, unless the verdict "fail" leaves a revision to do, when work
	// stays waiting until the revision is saved. A stop before then leaves
	// the task eligible, and its next run revises it.
	workStatus := global.ExecutionStatusDone
	if qaResult.Verdict == global.QAVerdictFail && task.QA.Invocations < limits.MaxQA {
		workStatus = global.ExecutionStatusWaiting
	}
	qaUpdates = map[string]interface{}{
		"work": map[string]interface{}{
			"status": workStatus,
		},
		"qa": map[string]interface{}{
			"status":       global.ExecutionStatusDone,
			"result":       qaResponse,
			"verdict":      qaResult.Verdict,
			"invocations":  task.QA.Invocations,
			"llm_model_id": qaLLMID,
		},
	}

	// Update result file with QA data first: the revision a verdict "fail"
	// asks for reads its feedback from the file, so the task's status may
	// only say QA is done once the file has the verdict. A stop in between
	// leaves QA processing with its result saved, which Runner.Recover
	// completes from the file (refundInterrupted).
	resultsDir := r.tasks.GetResultsDir(project)
	resultFilename := task.UUID + ".json"
	resultPath := filepath.Join(resultsDir, resultFilename)

	// Load existing result
	resultData, err := os.ReadFile(resultPath)
	if err != nil {
		r.logger.Warnf("Task %d: Failed to read result file for QA update: %v", task.ID, err)
	} else {
		var taskResult global.TaskResult
		if err := json.Unmarshal(resultData, &taskResult); err != nil {
			r.logger.Warnf("Task %d: Failed to parse result file for QA update: %v", task.ID, err)
		} else {
			// Add QA result
			taskResult.QA = &global.QAResult{
				InstructionsFile:       task.QA.InstructionsFile,
				InstructionsFileSource: task.QA.InstructionsFileSource,
				InstructionsText:       task.QA.InstructionsText,
				FullPrompt:             qaPrompt,
				Response:               qaResponse,
				Verdict:                qaResult.Verdict,
				LLMModelID:             qaLLMID,
				Invocations:            task.QA.Invocations,
				Status:                 global.ExecutionStatusDone,
			}

			// Update history with latest messages
			taskResult.History = r.getTaskHistory(task.UUID)

			// Save updated result
			updatedData, err := json.MarshalIndent(taskResult, "", "  ")
			if err == nil {
				if writeErr := global.AtomicWrite(resultPath, updatedData, r.config.DirMode(), r.config.FileMode()); writeErr != nil {
					return fmt.Errorf("failed to save QA result to file: %w", writeErr)
				} else {
					r.logger.Infof("Task %d: QA results written to %s (%d bytes)", task.ID, resultFilename, len(updatedData))
					r.logToProject(project, fmt.Sprintf("Task %d: QA results written to %s", task.ID, resultFilename))
				}
			} else {
				r.logger.Warnf("Task %d: Failed to marshal QA result: %v", task.ID, err)
			}
		}
	}

	updatedTask, err := r.tasks.UpdateTask(project, task.UUID, qaUpdates)
	if err != nil {
		return fmt.Errorf("failed to save QA results: %w", err)
	}

	// Update local task reference
	task.QA = updatedTask.QA

	return nil
}

// buildQAPrompt builds the QA prompt from project context, instructions and work result
func (r *Runner) buildQAPrompt(project, path string, task *global.Task, knowledgeText string) (string, error) {
	var sb strings.Builder

	// 0. Always inject project name (mandatory for cross-project isolation)
	sb.WriteString("=== PROJECT CONTEXT ===\n\n")
	fmt.Fprintf(&sb, "Project: %s\n", project)
	sb.WriteString("IMPORTANT: Use this project name (with source=project) for ALL file operations (file_list, file_get, file_search).\n\n")

	// Append optional user-defined context if available
	if proj, err := r.projects.Get(project); err == nil && proj.Context != "" {
		sb.WriteString(proj.Context)
		sb.WriteString("\n\n")
	}

	// 1. Load instructions from file if specified
	if task.QA.InstructionsFile != "" {
		// Temporarily use QA's instructions for loading
		originalFile := task.Work.InstructionsFile
		originalSource := task.Work.InstructionsFileSource

		task.Work.InstructionsFile = task.QA.InstructionsFile
		task.Work.InstructionsFileSource = task.QA.InstructionsFileSource

		content, err := r.loadInstructionsFile(project, task)

		// Restore original values
		task.Work.InstructionsFile = originalFile
		task.Work.InstructionsFileSource = originalSource

		if err != nil {
			return "", err
		}
		sb.WriteString(content)
		sb.WriteString("\n\n")
	}

	// 2. Append inline instructions text if specified
	if task.QA.InstructionsText != "" {
		sb.WriteString(task.QA.InstructionsText)
		sb.WriteString("\n\n")
	}

	// 2.5. Insert the task's knowledge, if any
	sb.WriteString(knowledgeText)

	// 3. Append QA-specific prompt with separator
	if task.QA.Prompt != "" {
		sb.WriteString("=== QA TASK PROMPT ===\n\n")
		sb.WriteString(task.QA.Prompt)
		sb.WriteString("\n\n")
	}

	// 3.5. Include expected response schema with clear instructions
	//
	// fail = "Work needs revision, send back to worker"
	// escalate = "Cannot be resolved by QA, flag for escalation".
	//
	if taskSet, err := r.tasks.GetTaskSet(project, path); err == nil && taskSet.QAResponseTemplate != "" {
		schema := r.loadSchemaContent(project, taskSet.QAResponseTemplate)
		if schema != "" {
			sb.WriteString("=== REQUIRED RESPONSE FORMAT ===\n\n")
			sb.WriteString("IMPORTANT: You MUST respond with a valid JSON object that matches the schema below.\n")
			sb.WriteString("Your response will be validated against this schema. If validation fails, you will be asked to retry.\n\n")
			sb.WriteString("CRITICAL: Your JSON response MUST include a 'verdict' field with one of these exact values:\n")
			sb.WriteString("  - \"pass\" - The work meets all requirements\n")
			sb.WriteString("  - \"fail\" - The work needs revision; it will be sent back to the worker (if retries remain)\n")
			sb.WriteString("  - \"escalate\" - The work cannot be fixed by revision; it is flagged for a human and NOT sent back to the worker\n\n")
			sb.WriteString("Expected JSON Schema:\n```json\n")
			sb.WriteString(schema)
			sb.WriteString("\n```\n\n")
		}
	}

	// 3.6. If there was a previous schema error, include it for retry
	if task.QA.Error != "" && task.QA.Invocations > 0 {
		sb.WriteString("=== PREVIOUS ATTEMPT FAILED - PLEASE FIX ===\n\n")
		sb.WriteString("Your response did not match the required schema. Please review the errors below and provide a corrected response.\n\n")
		sb.WriteString("Common mistakes to avoid:\n")
		sb.WriteString("  - Using 'passed: true/false' instead of 'verdict: \"pass\"/\"fail\"'\n")
		sb.WriteString("  - Using 'qa_verdict' instead of 'verdict'\n")
		sb.WriteString("  - Missing the 'verdict' field entirely\n")
		sb.WriteString("  - Using boolean values where strings are expected\n\n")
		sb.WriteString("Validation errors from your previous response:\n")
		sb.WriteString(task.QA.Error)
		sb.WriteString("\n\n")
	}

	// 4. Append work result for QA to review (load full result from results file)
	sb.WriteString("=== WORK RESULT TO REVIEW ===\n\n")

	// Load full result from results file
	var fullResult string
	resultsDir := r.tasks.GetResultsDir(project)
	resultPath := filepath.Join(resultsDir, task.UUID+".json")
	if data, err := os.ReadFile(resultPath); err == nil {
		var taskResult global.TaskResult
		if err := json.Unmarshal(data, &taskResult); err == nil {
			fullResult = taskResult.Worker.Response
			r.logger.Infof("Task %d: Loaded full result for QA (%d bytes)", task.ID, len(fullResult))
		}
	}

	if fullResult == "" {
		return "", fmt.Errorf("work result not found in results file")
	}

	// The work is another model's output: QA reads it as data, told first
	// what to do with it.
	sb.WriteString(qaReviewDirective)
	sb.WriteString(global.WrapUntrusted(global.SourceWorker, fullResult))

	return sb.String(), nil
}

// reviseWork re-executes the work with QA feedback
func (r *Runner) reviseWork(ctx context.Context, project, path string, task *global.Task, budget *runBudget, limits global.Limits) error {
	r.logger.Infof("Task %d: Revising work with QA feedback", task.ID)
	r.logToProject(project, fmt.Sprintf("Task %d: Revising work with QA feedback", task.ID))

	knowledgeText, err := r.knowledgeSection(ctx, task)
	if err != nil {
		if callAborted(ctx) {
			return errCallAborted // nothing counted yet
		}
		return err
	}

	// Build revised prompt with QA feedback appended
	var sb strings.Builder

	// 0. Always inject project name (mandatory for cross-project isolation)
	sb.WriteString("=== PROJECT CONTEXT ===\n\n")
	fmt.Fprintf(&sb, "Project: %s\n", project)
	sb.WriteString("IMPORTANT: Use this project name (with source=project) for ALL file operations (file_list, file_get, file_search).\n\n")

	// Append optional user-defined context if available
	if proj, err := r.projects.Get(project); err == nil && proj.Context != "" {
		sb.WriteString(proj.Context)
		sb.WriteString("\n\n")
	}

	// 1. Load instructions from file if specified
	if task.Work.InstructionsFile != "" {
		content, err := r.loadInstructionsFile(project, task)
		if err != nil {
			return fmt.Errorf("failed to load instructions file: %w", err)
		}
		sb.WriteString(content)
		sb.WriteString("\n\n")
	}

	// 2. Append inline instructions text if specified
	if task.Work.InstructionsText != "" {
		sb.WriteString(task.Work.InstructionsText)
		sb.WriteString("\n\n")
	}

	// 2.5. Insert the task's knowledge, if any
	sb.WriteString(knowledgeText)

	// 3. Append task-specific prompt with separator
	if task.Work.Prompt != "" {
		sb.WriteString("=== TASK PROMPT ===\n\n")
		sb.WriteString(task.Work.Prompt)
		sb.WriteString("\n\n")
	}

	// 4. Include expected response schema with clear instructions if configured
	if taskSet, err := r.tasks.GetTaskSet(project, path); err == nil && taskSet.WorkerResponseTemplate != "" {
		schema := r.loadSchemaContent(project, taskSet.WorkerResponseTemplate)
		if schema != "" {
			sb.WriteString("=== REQUIRED RESPONSE FORMAT ===\n\n")
			sb.WriteString("IMPORTANT: You MUST respond with a valid JSON object that matches the schema below.\n")
			sb.WriteString("Your response will be validated against this schema. If validation fails, you will be asked to retry.\n\n")
			sb.WriteString("Expected JSON Schema:\n```json\n")
			sb.WriteString(schema)
			sb.WriteString("\n```\n\n")
		}
	}

	// 5. Append QA feedback
	// Include the full QA result so the worker can see all feedback details
	sb.WriteString("=== QA FEEDBACK ===\n\n")
	fmt.Fprintf(&sb, "The previous attempt was reviewed by QA and received verdict: %s\n\n", task.QA.Verdict)
	sb.WriteString(reviseDirective)

	// Load QA result from results file
	resultsDir := r.tasks.GetResultsDir(project)
	resultPath := filepath.Join(resultsDir, task.UUID+".json")
	if data, err := os.ReadFile(resultPath); err == nil {
		var taskResult global.TaskResult
		if err := json.Unmarshal(data, &taskResult); err == nil && taskResult.QA != nil {
			// QA's response is another model's output: the worker reads it as data.
			sb.WriteString(global.WrapUntrusted(global.SourceQA, taskResult.QA.Response))
		} else {
			sb.WriteString("(QA response not found in results file)")
		}
	} else {
		sb.WriteString("(Failed to load QA result)")
	}

	fullPrompt := sb.String()
	promptSize := len(fullPrompt)
	r.logger.Infof("Task %d: Revised prompt built (%d bytes)", task.ID, promptSize)

	// Determine LLM (host-dispatch: the host selects it).
	llmID, ok := r.dispatchLLMID(task.Work.LLMModelID)
	if !ok {
		return fmt.Errorf("no LLMs are enabled")
	}
	// Store resolved canonical LLM ID for result file
	task.Work.LLMModelID = llmID

	// Get exec info for detailed logging
	revExecInfo := r.llm.GetExecInfo(llmID)
	revDisplayName := llmID
	revMode := "command"
	revPromptInput := "args"
	if revExecInfo != nil {
		revMode = revExecInfo.Mode
		revPromptInput = revExecInfo.PromptInput
	}
	r.logger.Infof("Task %d: Calling revision LLM: %s, mode: %s, prompt: %s, size: %d bytes", task.ID, revDisplayName, revMode, revPromptInput, promptSize)
	r.logToProject(project, fmt.Sprintf("Task %d: Calling revision LLM: %s, mode: %s, prompt: %s, size: %d bytes", task.ID, revDisplayName, revMode, revPromptInput, promptSize))

	// Update work metadata (keep status as 'waiting' until fully complete)
	now := time.Now()
	task.Work.Invocations++

	// Record revision prompt in history
	r.recordHistory(project, task.UUID, "worker", "prompt", fullPrompt, llmID, task.Work.Invocations)
	workUpdates := map[string]interface{}{
		"work": map[string]interface{}{
			"invocations":     task.Work.Invocations,
			"last_attempt_at": &now,
		},
	}
	if _, err := r.tasks.UpdateTask(project, task.UUID, workUpdates); err != nil {
		r.logger.Warnf("Task %d: Failed to save work metadata: %v", task.ID, err)
	}

	// Check budget before LLM call
	if !budget.checkAndIncrement() {
		return fmt.Errorf("LLM budget exceeded")
	}

	// Call LLM
	dispatchReq := &llm.DispatchRequest{
		LLMID:   llmID,
		Prompt:  fullPrompt,
		Billing: task.Work.Billing,
	}

	r.logLLMDispatch(task.ID, project, path, llmID, len(fullPrompt))
	revisionLLMStartTime := time.Now()
	dispatchResult, err := r.dispatchTask(ctx, task.UUID, global.RunStageRevision, dispatchReq)
	if errors.Is(err, errCallAborted) {
		return err
	}
	if err != nil {
		r.recordHistory(project, task.UUID, "system", "error", fmt.Sprintf("Revision LLM call failed: %v", err), llmID, task.Work.Invocations)
		r.logLLMFinish(task.ID, llmID, nil, err.Error())
		// Update work with error
		workUpdates = map[string]interface{}{
			"work": map[string]interface{}{
				"status": global.ExecutionStatusFailed,
				"error":  err.Error(),
			},
		}
		if _, updateErr := r.tasks.UpdateTask(project, task.UUID, workUpdates); updateErr != nil {
			r.logger.Errorf("Task %d: Failed to save work error: %v", task.ID, updateErr)
		}
		return fmt.Errorf("LLM call failed: %w", err)
	}

	// Extract response text using parsed output; only fall back to raw stdout if parsing did not succeed
	response := dispatchResult.Text
	if response == "" && !dispatchResult.ResponseParsed {
		response = dispatchResult.Stdout
	}

	responseSize := len(response)
	revisionLLMElapsed := time.Since(revisionLLMStartTime).Seconds()
	r.logLLMFinish(task.ID, llmID, dispatchResult, "")
	r.logToProject(project, fmt.Sprintf("Task %d: Work revision LLM exited with code %d and returned %d bytes in %.1fs", task.ID, dispatchResult.ExitCode, responseSize, revisionLLMElapsed))

	// Record revision response in history with full DispatchResult (raw response before JSON extraction)
	r.recordHistoryResponse(task.UUID, "worker", dispatchResult, llmID, task.Work.Invocations)

	// Extract JSON only when a worker response schema is configured (avoids corrupting plain-text responses)
	if taskSet, err := r.tasks.GetTaskSet(project, path); err == nil && taskSet.WorkerResponseTemplate != "" {
		response = templates.ExtractJSON(response)
	}

	// Save revised work result
	resultsDir = r.tasks.GetResultsDir(project)
	taskResult := global.TaskResult{
		TaskID:      task.ID,
		TaskUUID:    task.UUID,
		TaskTitle:   task.Title,
		TaskType:    task.Type,
		CreatedAt:   task.CreatedAt,
		CompletedAt: time.Now(),
		Worker: global.WorkerResult{
			InstructionsFile:       task.Work.InstructionsFile,
			InstructionsFileSource: task.Work.InstructionsFileSource,
			InstructionsText:       task.Work.InstructionsText,
			TaskPrompt:             task.Work.Prompt,
			FullPrompt:             fullPrompt,
			Response:               response,
			LLMModelID:             task.Work.LLMModelID,
			Invocations:            task.Work.Invocations,
			Status:                 global.ExecutionStatusDone,
		},
		History: r.getTaskHistory(task.UUID),
	}

	// Save individual result file
	if err := global.MkdirAllExact(resultsDir, r.config.DirMode()); err != nil {
		r.logger.Warnf("Task %d: Failed to create results directory: %v", task.ID, err)
	} else {
		resultFilename := task.UUID + ".json"
		resultPath := filepath.Join(resultsDir, resultFilename)
		resultData, err := json.MarshalIndent(taskResult, "", "  ")
		if err == nil {
			if writeErr := global.AtomicWrite(resultPath, resultData, r.config.DirMode(), r.config.FileMode()); writeErr != nil {
				r.logger.Warnf("Task %d: Failed to save result file: %v", task.ID, writeErr)
			} else {
				r.logger.Infof("Task %d: Revised results written to %s (%d bytes)", task.ID, resultFilename, len(resultData))
				r.logToProject(project, fmt.Sprintf("Task %d: Revised results written to %s", task.ID, resultFilename))
			}
		} else {
			r.logger.Warnf("Task %d: Failed to marshal result: %v", task.ID, err)
		}
	}

	// Update work with revised result (store full result for template rendering)
	workUpdates = map[string]interface{}{
		"work": map[string]interface{}{
			"status":      global.ExecutionStatusDone,
			"result":      response,
			"error":       "",
			"invocations": task.Work.Invocations,
		},
	}

	updatedTask, err := r.tasks.UpdateTask(project, task.UUID, workUpdates)
	if err != nil {
		return fmt.Errorf("failed to save revised work result: %w", err)
	}

	// Update local task reference
	task.Work = updatedTask.Work

	r.logger.Infof("Task %d: Work revision completed successfully", task.ID)
	r.logToProject(project, fmt.Sprintf("Task %d: Work revision completed", task.ID))

	return nil
}

// GenerateReport (generateAndSaveReport) generates reports after task execution completes.
// Supports multiple reports via JSON manifest files. If a taskset's WorkerReportTemplate
// points to a .json file, it's parsed as a manifest containing multiple {suffix, file} entries.
// Each suffix produces a separate report file (e.g., Report.md, Internal.md, Summary.md).
// GenerateReport generates reports for a project's task results.
// This is the public API for report generation, callable from handlers.
// Returns the list of generated report filenames.
func (r *Runner) GenerateReport(project, pathFilter string) ([]string, error) {
	return r.generateAndSaveReport(project, pathFilter)
}

func (r *Runner) generateAndSaveReport(project, pathFilter string) ([]string, error) {
	r.logger.Infof("Starting report generation for project %s", project)
	r.logToProject(project, "Starting report generation")

	// Check if projects service is available
	if r.projects == nil {
		r.logger.Warnf("Projects service not available, skipping report generation")
		return nil, fmt.Errorf("projects service not available")
	}

	// Get all task sets (optionally filtered by path)
	taskSetList, err := r.tasks.ListTaskSets(project, pathFilter)
	if err != nil {
		r.logger.Errorf("Failed to list task sets for report: %v", err)
		r.logToProject(project, fmt.Sprintf("Auto-report generation failed: %v", err))
		return nil, fmt.Errorf("failed to list task sets: %w", err)
	}

	// Add each taskset to the report manifest (before generating content)
	for _, ts := range taskSetList.TaskSets {
		if _, err := r.projects.AddToManifest(project, ts.Path); err != nil {
			r.logger.Warnf("Failed to add taskset %s to manifest: %v", ts.Path, err)
		}
	}

	// Build the report
	filter := &reporting.ReportFilter{
		PathPrefix: pathFilter,
	}
	resultsDir := r.tasks.GetResultsDir(project)
	reporter := r.reporterFor(project)
	report := reporter.BuildReport(project, taskSetList.TaskSets, filter, resultsDir)

	// Collect all unique report suffixes and their template configs
	// Map: suffix -> template file path (from first taskset that defines it)
	reportConfigs := make(map[string]string)

	for _, ts := range report.TaskSets {
		configs := reporter.LoadTemplateConfigs(ts.WorkerReportTemplate)
		for _, cfg := range configs {
			if _, exists := reportConfigs[cfg.Suffix]; !exists {
				reportConfigs[cfg.Suffix] = cfg.File
			}
		}
	}

	// If no configs found, use default "Report" with no template
	if len(reportConfigs) == 0 {
		reportConfigs["Report"] = ""
	}

	// Generate content for each report suffix
	var generatedReports []string
	prefix, _ := r.projects.GetReportPrefix(project)

	for suffix, templateFile := range reportConfigs {
		var content strings.Builder

		for _, ts := range report.TaskSets {
			// Find the template file for this suffix from this taskset
			tsTemplateFile := templateFile // default from first taskset
			tsConfigs := reporter.LoadTemplateConfigs(ts.WorkerReportTemplate)
			for _, cfg := range tsConfigs {
				if cfg.Suffix == suffix {
					tsTemplateFile = cfg.File
					break
				}
			}

			// Write task set header (## level since main report has # header)
			fmt.Fprintf(&content, "## %s\n\n", ts.Title)

			// Write each task - template handles the full output including header
			for _, task := range ts.Tasks {
				if task.WorkResult != "" {
					// Use template if configured, otherwise raw result
					renderedResult := reporter.RenderWithTemplate(task, tsTemplateFile)
					trimmedResult := strings.TrimSpace(renderedResult)
					// Only add content and separator if template produced output
					if trimmedResult != "" {
						content.WriteString(trimmedResult)
						content.WriteString("\n\n---\n\n")
					}
				} else {
					// No result yet - just show basic task info
					fmt.Fprintf(&content, "### %s\n\n", task.Title)
					fmt.Fprintf(&content, "**Task**: %d (%s)\n\n---\n\n", task.ID, task.WorkStatus)
				}
			}
		}

		// Determine report name based on suffix
		var reportName string
		if suffix == "Report" {
			reportName = "" // Empty means main report
		} else {
			reportName = suffix
		}

		// Append to report using reports domain
		if err := r.projects.AppendReport(project, content.String(), reportName); err != nil {
			r.logger.Errorf("Failed to append to report %s: %v", suffix, err)
			r.logToProject(project, fmt.Sprintf("Failed to save auto-report %s: %v", suffix, err))
			continue
		}

		filename := prefix + suffix + ".md"
		// Note: projects.AppendReport already logs the write
		r.logToProject(project, fmt.Sprintf("Wrote to report: %s", filename))
		generatedReports = append(generatedReports, filename)
	}

	// Sync the logger to ensure all log entries are flushed before we return
	// This is important for graceful shutdown - we need logs written before exit
	if err := r.logger.Sync(); err != nil {
		r.logger.Warnf("Failed to sync logger: %v", err)
	}

	r.logger.Infof("Report generation complete for project %s: %d report(s) written", project, len(generatedReports))
	r.logToProject(project, fmt.Sprintf("Report generation complete: %d report(s) written", len(generatedReports)))

	return generatedReports, nil
}

// Callback event types. The "completed" event is fired when every task in the
// taskset reached the done state; "failed" is fired when any task ended in a
// non-done terminal state.
// "interrupted" is fired when a run interrupted by restarts is given up
// (Runner.Recover).
const (
	callbackEventCompleted   = "completed"
	callbackEventFailed      = "failed"
	callbackEventInterrupted = "interrupted"
)

// Run-level error codes of a callback payload: they replace the first failed
// task's code when the run itself, not a task, is why it ended.
const (
	callbackErrorPreflight   = "preflight_failed" // a model failed the pre-flight check; no task was started
	callbackErrorInterrupted = "run_interrupted"  // event "interrupted"
)

// completionNotice is what a run's end adds to its callbacks beyond the task
// statuses. The zero value adds nothing.
type completionNotice struct {
	event   string // overrides the event derived from the task statuses
	code    string // run-level error code
	message string // run-level error message
}

// CompletionSink receives the JSON-encoded CallbackPayload when a taskset run
// finishes. An embedding host application injects one to deliver the
// completion to the agent; standalone Maestro passes nil (no callback). This
// replaces the former HTTP callback_url POST.
type CompletionSink func(payloadJSON []byte)

// CallbackTask represents a single task's status in a callback payload.
type CallbackTask struct {
	ID                   int    `json:"id"`
	UUID                 string `json:"uuid"`
	Title                string `json:"title"`
	Status               string `json:"status"`
	Error                string `json:"error,omitempty"`      // Human-readable failure message (empty on success)
	ErrorCode            string `json:"error_code,omitempty"` // Machine-readable failure code (empty on success)
	RetrievalInstruction string `json:"retrieval_instruction"`
}

// CallbackPayload is the JSON document delivered to the CompletionSink when a
// taskset run finishes.
type CallbackPayload struct {
	Event        string         `json:"event"` // "completed", "failed" or "interrupted"
	Project      string         `json:"project"`
	Path         string         `json:"path"`
	RunID        string         `json:"run_id,omitempty"`  // the run's id (for Runner.Delivered)
	Resumes      int            `json:"resumes,omitempty"` // times the run was resumed after an interruption
	CompletedAt  time.Time      `json:"completed_at"`
	ErrorCode    string         `json:"error_code,omitempty"`    // Machine-readable failure code (event=failed only)
	ErrorMessage string         `json:"error_message,omitempty"` // Human-readable failure message (event=failed only)
	Tasks        []CallbackTask `json:"tasks"`
}

// deliverCompletions hands the completion callback of each task set in sets
// to the injected CompletionSink (the host turns it into an agent
// notification). Every run tells its own caller about every task set it owes,
// whatever earlier runs of the same task sets sent; a task set this run has
// already reported on (before a restart) is skipped, unless its notification
// is still awaiting the host's confirmation (run started with
// ConfirmDelivery): that one is handed over again, unchanged. No-op when no
// sink is injected (standalone Maestro). ar is the run's record, nil outside
// a recorded run.
//
// Delivery is at least once: the run records that it reported on a task set
// right after handing the notification over, so a stop in between hands it
// over again after a restart (with the same run_id and path).
func (r *Runner) deliverCompletions(project string, ar *activeRun, sets []string, notify CompletionSink, notice completionNotice) {
	if notify == nil {
		return
	}
	runID, resumes, confirm, outbox, notified := ar.deliveryState()
	for _, path := range sets {
		if payload, ok := outbox[path]; ok {
			notify(payload)
			ar.markNotified(path)
			r.logger.Infof("Callback: handed over again the completion for taskset %s (run %s)", path, runID)
			continue
		}
		if slices.Contains(notified, path) {
			r.logger.Debugf("Callback: run %s already reported on taskset %s", runID, path)
			continue
		}
		payload, event, ok := r.completionPayload(project, path, runID, resumes, notice)
		if !ok {
			continue
		}
		if confirm {
			ar.addOutbox(path, payload)
		}
		notify(payload)
		ar.markNotified(path)
		r.logger.Infof("Callback: delivered completion for taskset %s (event=%s)", path, event)
		if err := r.tasks.MarkCallbackDelivered(project, path); err != nil {
			r.logger.Warnf("Callback: failed to mark callback delivered for %s: %v", path, err)
		}
	}
}

// completionPayload builds the completion callback of task set path. The
// event and top-level error info are derived from the reloaded task statuses:
// "completed" if every task is done, otherwise "failed" with the first
// non-done task's error_code/error_message surfaced at the payload root;
// notice overrides them. ok is false when the task set cannot be loaded.
func (r *Runner) completionPayload(project, path, runID string, resumes int, notice completionNotice) (payload []byte, event string, ok bool) {
	// Reload the taskset from disk to get final per-task statuses
	reloaded, err := r.tasks.GetTaskSet(project, path)
	if err != nil {
		r.logger.Errorf("Callback: failed to reload taskset %s for project %s: %v", path, project, err)
		return nil, "", false
	}

	event = callbackEventCompleted
	var topErrorCode, topErrorMessage string
	tasks := make([]CallbackTask, 0, len(reloaded.Tasks))

	for _, task := range reloaded.Tasks {
		if task.Work.Status != global.ExecutionStatusDone {
			if event == callbackEventCompleted {
				event = callbackEventFailed
				topErrorCode = task.Work.ErrorCode
				topErrorMessage = task.Work.Error
			}
		}
		tasks = append(tasks, CallbackTask{
			ID:                   task.ID,
			UUID:                 task.UUID,
			Title:                task.Title,
			Status:               task.Work.Status,
			Error:                task.Work.Error,
			ErrorCode:            task.Work.ErrorCode,
			RetrievalInstruction: fmt.Sprintf(`To retrieve the task result, call: task_result_get with project="%s" and uuid="%s"`, project, task.UUID),
		})
	}

	if event == callbackEventFailed && topErrorCode == "" {
		topErrorCode = "task_failed"
	}
	if notice.event != "" {
		event = notice.event
	}
	if notice.code != "" {
		topErrorCode, topErrorMessage = notice.code, notice.message
	}

	data, err := json.Marshal(CallbackPayload{
		Event:        event,
		Project:      project,
		Path:         reloaded.Path,
		RunID:        runID,
		Resumes:      resumes,
		CompletedAt:  time.Now(),
		ErrorCode:    topErrorCode,
		ErrorMessage: topErrorMessage,
		Tasks:        tasks,
	})
	if err != nil {
		r.logger.Errorf("Callback: failed to marshal payload for taskset %s: %v", path, err)
		return nil, "", false
	}
	return data, event, true
}

// DispatchRequest holds parameters for a single-task fire-and-forget dispatch
type DispatchRequest struct {
	Project                string
	Path                   string // auto-generate "dispatch/<uuid8>" if empty
	Title                  string // default "Dispatched task" if empty
	LLMModelID             string
	Prompt                 string
	InstructionsText       string
	InstructionsFile       string
	InstructionsFileSource string
	CallbackURL            string
	Knowledge              *global.KnowledgeRequest // optional; needs a knowledge source (SetKnowledge)
	Billing                string                   // optional billing code; empty: the host's (SetHostBilling)
	// Target is opaque data an embedding host attaches to the dispatch so it
	// can find the caller again; Maestro stores it in the run record unread.
	Target json.RawMessage `json:"-"`
	// ConfirmDelivery is as for global.RunRequest.
	ConfirmDelivery bool `json:"-"`
	// RunID is as for global.RunRequest.
	RunID string `json:"-"`
}

// DispatchResult is returned immediately from RunDispatch
type DispatchResult struct {
	Project              string `json:"project"`
	Path                 string `json:"path"`
	UUID                 string `json:"uuid"`
	Title                string `json:"title"`
	Status               string `json:"status"`
	RetrievalInstruction string `json:"retrieval_instruction"`
	Message              string `json:"message"`
}

// RunDispatch creates a single-task taskset and executes it asynchronously.
// Returns immediately with status "running". Fires a callback when complete if CallbackURL is set.
// Dispatches run concurrently with regular runs and other dispatches. ctx is the
// caller's request context; its values (not its cancellation) are carried into
// the asynchronous execution, see detachContext.
func (r *Runner) RunDispatch(ctx context.Context, req *DispatchRequest, notify CompletionSink) (*DispatchResult, error) {
	// Validate project exists, and name it as its directory is named.
	project, err := r.ProjectName(req.Project)
	if err != nil {
		return nil, err
	}
	canonical := *req
	canonical.Project = project
	req = &canonical

	// Auto-generate path if not provided
	path := req.Path
	if path == "" {
		id := uuid.New().String()
		path = "dispatch/" + id[:8]
	}

	// Default title
	title := req.Title
	if title == "" {
		title = "Dispatched task"
	}

	// The host's billing code is captured now, on the request's context: the
	// task runs on a detached context, by when it may have changed.
	billing := req.Billing
	hostBilling := ""
	if billing == "" {
		hostBilling = r.hostBillingFor(ctx)
		billing = hostBilling
	}

	// Record the dispatch before its task set exists, so a task_run starting
	// meanwhile sees it as in progress and leaves its task alone. Unlike a
	// run it is not checked against other live runs: dispatches run
	// concurrently with runs and with each other. A record whose task set
	// never came to exist is removed by Runner.Recover.
	run, _, err := r.startRun(RunRecord{
		ID:              req.RunID,
		Kind:            global.RunKindDispatch,
		Project:         req.Project,
		Path:            path,
		Billing:         req.Billing,
		HostBilling:     hostBilling,
		TaskSets:        []string{path},
		Target:          req.Target,
		ConfirmDelivery: req.ConfirmDelivery,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to start dispatch: %w", err)
	}

	// Create taskset with SkipValidation=true
	if _, err := r.tasks.CreateTaskSet(req.Project, path, title, "", nil, false, global.Limits{}, true, req.CallbackURL); err != nil {
		run.finish()
		return nil, fmt.Errorf("failed to create dispatch taskset: %w", err)
	}
	// Recorded so that Runner.Recover deletes the set only if it is this
	// dispatch's own. A stop before this leaves an empty set behind.
	if err := run.tryUpdate(func(rec *RunRecord) { rec.CreatedTaskSet = true }); err != nil {
		_ = r.tasks.DeleteTaskSet(req.Project, path)
		run.finish()
		return nil, fmt.Errorf("failed to start dispatch: %w", err)
	}

	// Create the single task
	work := &global.WorkExecution{
		Prompt:                 req.Prompt,
		InstructionsText:       req.InstructionsText,
		InstructionsFile:       req.InstructionsFile,
		InstructionsFileSource: req.InstructionsFileSource,
		LLMModelID:             req.LLMModelID,
		Status:                 global.ExecutionStatusWaiting,
		Knowledge:              req.Knowledge,
		Billing:                billing,
	}

	task, err := r.tasks.CreateTask(req.Project, path, title, "", work, nil)
	if err != nil {
		// Clean up taskset on task creation failure
		_ = r.tasks.DeleteTaskSet(req.Project, path)
		run.finish()
		return nil, fmt.Errorf("failed to create dispatch task: %w", err)
	}

	result := &DispatchResult{
		Project:              req.Project,
		Path:                 path,
		UUID:                 task.UUID,
		Title:                title,
		Status:               "running",
		RetrievalInstruction: fmt.Sprintf(`To retrieve the task result, call: task_result_get with project="%s" and uuid="%s"`, req.Project, task.UUID),
		Message:              "Task dispatched and running asynchronously",
	}

	// Execute asynchronously - does NOT use runningProjects lock so dispatches
	// run concurrently with regular runs and other dispatches
	r.activeRuns.Add(1)
	go r.runDispatchExecution(withActiveRun(detachContext(ctx), run), req, task, path, r.tasks.GetTask, notify)

	return result, nil
}

// runDispatchExecution runs the dispatched task and fires the callback. It owns
// the activeRuns counter. Extracted from RunDispatch
// so tests can drive specific failure paths (e.g. GetTask failing after a successful
// CreateTask) deterministically by injecting initialLoadTask. A resumed
// dispatch whose task had already finished goes straight to the callback.
func (r *Runner) runDispatchExecution(ctx context.Context, req *DispatchRequest, task *global.Task, path string,
	initialLoadTask func(project, taskUUID string) (*global.Task, string, error), notify CompletionSink) {
	defer r.activeRuns.Done()
	run := activeRunFrom(ctx)
	defer run.end()
	defer r.settleSupersedes(run)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	run.watchStop(cancel)

	// Load the task (fresh from disk)
	taskInfo, taskSetPath, err := initialLoadTask(req.Project, task.UUID)
	if err != nil {
		r.logger.Errorf("Dispatch: failed to load task %s: %v", task.UUID, err)
		r.failTaskPreExecution(req.Project, task, "task_load_failed", err.Error(), nil)
		run.endWork() // its work is over: the stop watch ends
		r.deliverCompletions(req.Project, run, []string{path}, notify, completionNotice{})
		return
	}

	if !run.stopRequested() && (taskInfo.Work.Status == global.ExecutionStatusWaiting || taskInfo.Work.Status == global.ExecutionStatusRetry) {
		// Use default limits for dispatch tasks
		limits := r.config.Runner().Limits.WithDefaults()
		budget := r.newRunBudget([]*global.Task{taskInfo}, func(*global.Task) global.Limits { return limits }, 0.10)
		localResult := &global.RunResult{}

		r.executeTask(ctx, req.Project, taskSetPath, taskInfo, localResult, budget, limits)

		// Dispatch is single-shot (unless stopped, below); any non-terminal state after executeTask
		// (e.g. a buildPrompt failure that left the task in 'waiting' for retry)
		// must be coerced to 'failed' so the callback and result file are correct.
		if reloaded, _, getErr := r.tasks.GetTask(req.Project, task.UUID); getErr == nil && !run.stopRequested() {
			if reloaded.Work.Status != global.ExecutionStatusDone && reloaded.Work.Status != global.ExecutionStatusFailed {
				errorMsg := reloaded.Work.Error
				if errorMsg == "" {
					errorMsg = fmt.Sprintf("dispatch ended in non-terminal state %q", reloaded.Work.Status)
				}
				r.failTaskPreExecution(req.Project, reloaded, "dispatch_incomplete", errorMsg, nil)
			}
		}
	}

	notice := completionNotice{}
	if run.endWork() {
		// Stopped (task_stop): its task stays waiting; a task_run with the
		// dispatch's path continues it.
		r.giveBackAborted(req.Project, run)
		rec := run.record()
		r.logToProject(req.Project, fmt.Sprintf("Dispatch %s stopped by task_stop: its task stays waiting; %s.", shortRunID(rec.ID), continueHint(&rec)))
		notice = stopNotice()
	}
	r.deliverCompletions(req.Project, run, []string{path}, notify, notice)
}
