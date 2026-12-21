// Maestro
// License: MIT

package maestro

import (
	"context"
	"strings"
	"testing"

	"go.bison9.com/agent/toolspec"
	"go.bison9.com/maestro/config"
	"go.bison9.com/maestro/llm"
)

// reviewDispatcher answers a QA prompt with a passing verdict and any other
// prompt with a worker response; both fit the shipped default schemas.
type reviewDispatcher struct{}

func (reviewDispatcher) Dispatch(_ context.Context, req *llm.DispatchRequest) (*llm.DispatchResult, error) {
	text := `{"item_id":"5.1","requirement":"Leadership","status":"complete","summary":"Alice's summary","rationale":"Bob's rationale"}`
	if strings.Contains(req.Prompt, "=== WORK RESULT TO REVIEW ===") {
		text = `{"item_id":"5.1","verdict":"pass","document_verification":[{"evidence_num":1,"document":"plan.md","section":"5.1","exists":true,"supports_finding":true}],"comments":"Checked by Bob","issues":[]}`
	}
	return &llm.DispatchResult{ExitCode: 0, Stdout: text, Text: text, ResponseParsed: true, NormalTermination: true, Success: true}, nil
}
func (reviewDispatcher) GetLLM(id string) *config.LLM        { return &config.LLM{ID: id} }
func (reviewDispatcher) GetExecInfo(string) *llm.LLMExecInfo { return &llm.LLMExecInfo{} }
func (reviewDispatcher) TestLLM(string) (bool, error)        { return true, nil }

// reportsOf returns the reports of the project, concatenated.
func reportsOf(t *testing.T, p *Provider, project string) string {
	t.Helper()
	items, err := p.projects.ListReports(project)
	if err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for _, item := range items {
		r, err := p.projects.ReadReport(project, item.Name, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		sb.WriteString(r.Content)
	}
	return sb.String()
}

// TestRun_ShippedDefaultTemplates: a task set that names the shipped default
// schemas and report templates passes task_run's template check without
// skip_validation, runs, and its reports render with the templates. A
// project file of the same path wins over the shipped default on every
// report path: the run's report, report_create, and task_report.
func TestRun_ShippedDefaultTemplates(t *testing.T) {
	tests := []struct {
		name     string
		override bool
		want     string
	}{
		{"shipped defaults", false, "### 5.1 Leadership"},
		{"project template wins", true, "PROJECT REPORT 5.1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := &Provider{}
			p.RegisterTools(toolspec.Deps{Cfg: newPreparedConfig(t), Host: HostDeps{Dispatcher: reviewDispatcher{}}})
			const project = "defaults"
			if _, err := p.projects.Create(project, "Defaults", "", "", "", "none"); err != nil {
				t.Fatal(err)
			}
			if tc.override {
				if _, err := p.projects.PutFile(project, "templates/default-worker-report.md", "PROJECT REPORT {{.item_id}}", ""); err != nil {
					t.Fatal(err)
				}
			}
			mustOK := func(res *toolspec.Result, err error) string {
				t.Helper()
				if err != nil || res.IsError {
					t.Fatalf("%v %+v", err, res)
				}
				return res.ForLLM
			}
			mustOK(p.handleTaskSetCreate(call(decodeArgs(t, `{"project":"`+project+`","path":"main","title":"Main",`+
				`"worker_response_template":"templates/default-worker-response.json","qa_response_template":"templates/default-qa-response.json",`+
				`"worker_report_template":"templates/default-worker-report.md","qa_report_template":"templates/default-qa-report.md"}`))))
			mustOK(p.handleTaskCreate(call(decodeArgs(t, `{"project":"`+project+`","path":"main","title":"Check 5.1","prompt":"Check 5.1","qa_enabled":true,"qa_prompt":"Review it"}`))))

			mustOK(p.handleTaskRun(call(decodeArgs(t, `{"project":"`+project+`"}`))))
			p.runner.Wait()

			status := mustOK(p.handleTaskStatus(call(decodeArgs(t, `{"project":"`+project+`"}`))))
			if !strings.Contains(status, `"done":1`) {
				t.Fatalf("task not done: %s", status)
			}
			if got := reportsOf(t, p, project); !strings.Contains(got, tc.want) {
				t.Errorf("run report: want %q in:\n%s", tc.want, got)
			}
			mustOK(p.handleReportCreate(call(decodeArgs(t, `{"project":"`+project+`"}`))))
			if got := reportsOf(t, p, project); strings.Count(got, tc.want) < 2 {
				t.Errorf("report_create: want %q again in:\n%s", tc.want, got)
			}
			if got := mustOK(p.handleTaskReport(call(decodeArgs(t, `{"project":"`+project+`"}`)))); !strings.Contains(got, tc.want) {
				t.Errorf("task_report: want %q in:\n%s", tc.want, got)
			}
		})
	}
}
