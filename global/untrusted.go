/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package global

import "go.bison9.com/agent/toolkit/untrusted"

// Sources named in the notice of an untrusted-content block (untrusted.Wrap):
// where text a model reads came from when neither the orchestrator nor the
// operator wrote it.
const (
	// SourceWorker is a worker's output, as QA reads it.
	SourceWorker = "a Maestro worker"
	// SourceQA is a QA reviewer's response, as the worker reads it when
	// revising.
	SourceQA = "a Maestro QA reviewer"
	// SourceKnowledge is a knowledge base's records and passages, as a worker
	// or QA reads them.
	SourceKnowledge = "a knowledge base"
	// SourceTaskResults is task_result_get and task_results: worker and QA
	// output.
	SourceTaskResults = "Maestro task results"
	// SourceTaskRecords is task_get, task_list, taskset_get and taskset_list:
	// a task's error can quote a worker command's output, and its title and
	// prompt can hold list items.
	SourceTaskRecords = "Maestro task records"
	// SourceTaskError is a task's error in a completion notification.
	SourceTaskError = "a Maestro task error"
	// SourceReport is task_report and report_get: reports built from worker
	// and QA output.
	SourceReport = "a Maestro report"
	// SourceProjectFiles is file_get, file_list and file_search on a
	// project's files: imported files and files workers wrote.
	SourceProjectFiles = "Maestro project files"
	// SourceList is list_get, list_get_summary, list_item_get and
	// list_item_search.
	SourceList = "a Maestro list"
	// SourceProjectLog is project_log_get: log lines quote worker and command
	// output.
	SourceProjectLog = "a Maestro project log"
	// SourceLLMDispatch is llm_dispatch: a model's answer.
	SourceLLMDispatch = "a model called through llm_dispatch"
)

// WrapUntrusted returns s as one untrusted block from source, for a model to
// read as data. Text that already is exactly one block is wrapped again from
// its content, so blocks are never nested and the content is neutralised
// whoever wrapped it first. "" stays "".
//
// Only what a model reads is wrapped: never what Maestro stores, validates or
// hands a host as data.
func WrapUntrusted(source, s string) string {
	if s == "" {
		return ""
	}
	if content, ok := untrusted.Unwrap(s); ok {
		s = content
	}
	return untrusted.Wrap(source, s)
}
