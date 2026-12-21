// Maestro
// License: MIT

package maestro

import (
	"encoding/json"
	"strings"
	"testing"

	"go.bison9.com/agent/toolspec"
)

// TestTaskSet_QAResponseTemplateLookup: taskset_create and taskset_update
// find a qa_response_template where task_run finds it (inline, a playbook,
// the project's files, or the shipped reference), refuse one that no source
// has, and refuse one that is not a valid QA schema, wherever it is.
func TestTaskSet_QAResponseTemplateLookup(t *testing.T) {
	const project = "schemas"
	p := &Provider{}
	p.RegisterTools(toolspec.Deps{Cfg: newPreparedConfig(t), Host: HostDeps{Dispatcher: stubDispatcher{}}})
	if _, err := p.projects.Create(project, "Schemas", "", "", "", "none"); err != nil {
		t.Fatal(err)
	}
	shipped, err := p.reference.Get("templates/default-qa-response.json", 0, 0)
	if err != nil {
		t.Fatalf("shipped QA schema: %v", err)
	}
	valid := shipped.Content
	if err := p.playbooks.Create("alice-book"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.playbooks.PutFile("alice-book", "qa.json", valid, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := p.projects.PutFile(project, "bob-qa.json", valid, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := p.projects.PutFile(project, "no-verdict.json", `{"type":"object","properties":{}}`, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := p.projects.PutFile(project, "empty.json", "", ""); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		ref     string
		wantErr string // "" means accepted
	}{
		{name: "inline", ref: valid},
		{name: "playbook", ref: "alice-book/qa.json"},
		{name: "project", ref: "bob-qa.json"},
		{name: "reference", ref: "templates/default-qa-response.json"},
		{name: "missing", ref: "missing-qa.json",
			wantErr: "qa_response_template not found: missing-qa.json (looked in the playbook, the project's files, and the reference)"},
		{name: "missing in playbook", ref: "alice-book/missing.json",
			wantErr: "qa_response_template not found: alice-book/missing.json"},
		{name: "empty project file", ref: "empty.json", wantErr: "qa_response_template not found: empty.json"},
		{name: "invalid project file", ref: "no-verdict.json",
			wantErr: "invalid qa_response_template: QA schema missing required 'verdict' property"},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ref, _ := json.Marshal(tc.ref)
			path, _ := json.Marshal("set-" + string(rune('a'+i)))
			create := `{"project":"` + project + `","path":` + string(path) + `,"title":"Set","qa_response_template":` + string(ref) + `}`
			checkSchemaResult(t, "taskset_create", tc.wantErr, func() (*toolspec.Result, error) {
				return p.handleTaskSetCreate(call(decodeArgs(t, create)))
			})

			// Update an existing set without the template, so only the update is checked.
			upPath, _ := json.Marshal("up-" + string(rune('a'+i)))
			if res, err := p.handleTaskSetCreate(call(decodeArgs(t, `{"project":"`+project+`","path":`+string(upPath)+`,"title":"Set"}`))); err != nil || res.IsError {
				t.Fatalf("create set to update: %v %+v", err, res)
			}
			update := `{"project":"` + project + `","path":` + string(upPath) + `,"qa_response_template":` + string(ref) + `}`
			checkSchemaResult(t, "taskset_update", tc.wantErr, func() (*toolspec.Result, error) {
				return p.handleTaskSetUpdate(call(decodeArgs(t, update)))
			})
		})
	}
}

func checkSchemaResult(t *testing.T, tool, wantErr string, do func() (*toolspec.Result, error)) {
	t.Helper()
	res, err := do()
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	if wantErr == "" {
		if res.IsError {
			t.Errorf("%s refused: %s", tool, res.ForLLM)
		}
		return
	}
	if !res.IsError || !strings.Contains(res.ForLLM, wantErr) {
		t.Errorf("%s: got error=%v %q, want error containing %q", tool, res.IsError, res.ForLLM, wantErr)
	}
}
