// Maestro
// License: MIT

package maestro

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.bison9.com/maestro/global"
)

// TestTaskReport_ShippedDefaultTemplates: a task set that names the shipped
// default report templates by their reference path renders with them, with
// no copy in a playbook or the project.
func TestTaskReport_ShippedDefaultTemplates(t *testing.T) {
	p := newStateProvider(t)
	res, err := p.handleTaskSetCreate(call(decodeArgs(t, `{"project":"`+stateProject+`","path":"defaults","title":"Defaults",`+
		`"worker_report_template":"templates/default-worker-report.md","qa_report_template":"templates/default-qa-report.md"}`)))
	if err != nil || res.IsError {
		t.Fatalf("taskset_create: %v %+v", err, res)
	}
	work := global.WorkExecution{Status: global.ExecutionStatusDone, Prompt: "do it"}
	task, err := p.tasks.CreateTask(stateProject, "defaults", "Check 5.1", "", &work, &global.QAExecution{Enabled: true, Verdict: global.QAVerdictPass})
	if err != nil {
		t.Fatal(err)
	}
	result := global.TaskResult{
		TaskID:   task.ID,
		TaskUUID: task.UUID,
		Worker:   global.WorkerResult{Response: `{"item_id":"5.1","requirement":"Leadership","status":"complete","summary":"Alice's summary","rationale":"Bob's rationale"}`},
		QA:       &global.QAResult{Response: `{"item_id":"5.1","verdict":"pass","document_verification":[{"evidence_num":1,"document":"plan.md","section":"5.1","exists":true,"supports_finding":true}],"comments":"Checked by Bob","issues":[]}`},
	}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	resultsDir := p.tasks.GetResultsDir(stateProject)
	if err := os.MkdirAll(resultsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(resultsDir, task.UUID+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}

	res, err = p.handleTaskReport(call(decodeArgs(t, `{"project":"`+stateProject+`","path":"defaults"}`)))
	if err != nil || res.IsError {
		t.Fatalf("task_report: %v %+v", err, res)
	}
	for _, want := range []string{"### 5.1 Leadership", "**QA**: ✅ Passed", "Alice's summary", "\n| 1 | plan.md | 5.1 | ✅ | ✅ |", "Checked by Bob"} {
		if !strings.Contains(res.ForLLM, want) {
			t.Errorf("want %q in report:\n%s", want, res.ForLLM)
		}
	}
	if strings.Contains(res.ForLLM, "<no value>") {
		t.Errorf("missing value in report:\n%s", res.ForLLM)
	}
}
