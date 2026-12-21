// Maestro
// License: MIT

package maestro

import (
	"reflect"
	"strconv"
	"strings"
	"testing"

	"go.bison9.com/agent/toolspec"
	"go.bison9.com/maestro/global"
)

// TestListCreate_Items: list_create stores well-formed initial items and
// refuses a malformed items value, naming what is wrong, instead of creating
// an empty list.
func TestListCreate_Items(t *testing.T) {
	tests := []struct {
		name      string
		items     string
		wantError string
		wantCount int
	}{
		{"omitted", ``, "", 0},
		{"null", `null`, "", 0},
		{"empty array", `[]`, "", 0},
		{"two items", `[{"id":"a","title":"A","content":"x","tags":["t1"]},{"id":"b","title":"B","content":"y","complete":true}]`, "", 2},
		{"not an array", `"a,b"`, "items must be an array of objects", 0},
		{"object instead of array", `{"id":"a","title":"A","content":"x"}`, "items must be an array of objects", 0},
		{"element not an object", `[{"id":"a","title":"A","content":"x"},"b"]`, "items[1] must be an object", 0},
		{"title not a string", `[{"id":"a","title":5,"content":"x"}]`, "items[0].title must be a string", 0},
		{"tags not strings", `[{"id":"a","title":"A","content":"x","tags":"t1"}]`, "items[0].tags must be an array of strings", 0},
		{"complete not a boolean", `[{"id":"a","title":"A","content":"x","complete":"yes"}]`, "items[0].complete must be a boolean", 0},
	}
	p := newKnowledgeProvider(t, false)
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			listName := "items-" + string(rune('a'+i))
			args := `{"source":"project","project":"kp","list":"` + listName + `","name":"N"`
			if tc.items != "" {
				args += `,"items":` + tc.items
			}
			res, err := p.handleListCreate(call(decodeArgs(t, args+"}")))
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantError != "" {
				if !res.IsError || res.ForLLM != tc.wantError {
					t.Fatalf("got %q (IsError=%v), want error %q", res.ForLLM, res.IsError, tc.wantError)
				}
				if _, err := p.lists.Get("project", "kp", "", listName); err == nil {
					t.Errorf("list %s was created despite the error", listName)
				}
				return
			}
			if res.IsError {
				t.Fatalf("refused: %s", res.ForLLM)
			}
			list, err := p.lists.Get("project", "kp", "", listName)
			if err != nil {
				t.Fatal(err)
			}
			if len(list.Items) != tc.wantCount {
				t.Errorf("stored %d items, want %d", len(list.Items), tc.wantCount)
			}
		})
	}
}

// TestTaskReport_QAFilter: qa_verdict and qa_passed filter the report by QA
// verdict, tasks without QA are always kept, and a bad or conflicting filter
// is refused.
func TestTaskReport_QAFilter(t *testing.T) {
	p := newStateProvider(t)
	done := global.WorkExecution{Status: global.ExecutionStatusDone}
	createStateTask(t, p, "verdict-pass", done, &global.QAExecution{Enabled: true, Verdict: global.QAVerdictPass})
	createStateTask(t, p, "verdict-fail", done, &global.QAExecution{Enabled: true, Verdict: global.QAVerdictFail})
	createStateTask(t, p, "verdict-escalate", done, &global.QAExecution{Enabled: true, Verdict: global.QAVerdictEscalate})
	createStateTask(t, p, "without-qa", done, nil)
	all := []string{"verdict-pass", "verdict-fail", "verdict-escalate", "without-qa"}

	tests := []struct {
		name      string
		args      string
		want      []string
		wantError string
	}{
		{"no filter", ``, all, ""},
		{"qa_passed false", `"qa_passed":false`, []string{"verdict-fail", "without-qa"}, ""},
		{"qa_passed true", `"qa_passed":true`, []string{"verdict-pass", "without-qa"}, ""},
		{"qa_verdict escalate", `"qa_verdict":"escalate"`, []string{"verdict-escalate", "without-qa"}, ""},
		{"both agree", `"qa_passed":false,"qa_verdict":"fail"`, []string{"verdict-fail", "without-qa"}, ""},
		{"both disagree", `"qa_passed":true,"qa_verdict":"escalate"`, nil, `qa_passed=true means qa_verdict "pass", but qa_verdict is "escalate": give one of them`},
		{"unknown verdict", `"qa_verdict":"passed"`, nil, `invalid qa_verdict "passed": must be one of pass, fail, escalate`},
		{"qa_passed not a boolean", `"qa_passed":"no"`, nil, `qa_passed must be true or false`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args := `{"project":"` + stateProject + `","format":"json"`
			if tc.args != "" {
				args += "," + tc.args
			}
			res, err := p.handleTaskReport(call(decodeArgs(t, args+"}")))
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantError != "" {
				if !res.IsError || res.ForLLM != tc.wantError {
					t.Fatalf("got %q (IsError=%v), want error %q", res.ForLLM, res.IsError, tc.wantError)
				}
				return
			}
			if res.IsError {
				t.Fatalf("refused: %s", res.ForLLM)
			}
			for _, title := range all {
				got := strings.Contains(res.ForLLM, `"`+title+`"`)
				want := contains(tc.want, title)
				if got != want {
					t.Errorf("task %s in report = %v, want %v", title, got, want)
				}
			}
		})
	}
}

// TestTaskSetLimits_Negative: a negative max_worker or max_qa is refused by
// taskset_create and taskset_update, like a value above the limit, and
// changes nothing.
func TestTaskSetLimits_Negative(t *testing.T) {
	p := newKnowledgeProvider(t, false)
	for _, args := range []string{`"max_worker":-1`, `"max_qa":-2`} {
		res, err := p.handleTaskSetCreate(call(decodeArgs(t, `{"project":"kp","path":"neg","title":"N",`+args+`}`)))
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || !strings.Contains(res.ForLLM, "must be at least 1") {
			t.Errorf("create with %s: got %q (IsError=%v), want a refusal", args, res.ForLLM, res.IsError)
		}
		if _, err := p.tasks.GetTaskSet("kp", "neg"); err == nil {
			t.Fatalf("create with %s made the task set", args)
		}
	}

	if res, err := p.handleTaskSetCreate(call(decodeArgs(t, `{"project":"kp","path":"neg","title":"N","max_worker":3,"max_qa":4}`))); err != nil || res.IsError {
		t.Fatalf("create: %v %v", err, res)
	}
	for _, args := range []string{`"max_worker":-1`, `"max_qa":-1`} {
		res, err := p.handleTaskSetUpdate(call(decodeArgs(t, `{"project":"kp","path":"neg",`+args+`}`)))
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || !strings.Contains(res.ForLLM, "must be at least 1") {
			t.Errorf("update with %s: got %q (IsError=%v), want a refusal", args, res.ForLLM, res.IsError)
		}
		ts, err := p.tasks.GetTaskSet("kp", "neg")
		if err != nil {
			t.Fatal(err)
		}
		if ts.Limits.MaxWorker != 3 || ts.Limits.MaxQA != 4 {
			t.Errorf("after update with %s: limits %+v, want worker=3 qa=4", args, ts.Limits)
		}
	}
}

// TestProjectLog_Task: project_log_append and project_log_get with task use
// that task's own log, separate from the project log, and refuse a task
// that would name a file outside the project's results.
func TestProjectLog_Task(t *testing.T) {
	p := newKnowledgeProvider(t, false)
	if res, err := p.handleProjectLogAppend(call(decodeArgs(t, `{"project":"kp","task":"t-1","message":"task entry"}`))); err != nil || res.IsError {
		t.Fatalf("append: %v %v", err, res)
	}
	if res, err := p.handleProjectLogAppend(call(decodeArgs(t, `{"project":"kp","message":"project entry"}`))); err != nil || res.IsError {
		t.Fatalf("append: %v %v", err, res)
	}

	res, err := p.handleProjectLogGet(call(decodeArgs(t, `{"project":"kp","task":"t-1"}`)))
	if err != nil || res.IsError {
		t.Fatalf("get: %v %v", err, res)
	}
	if !strings.Contains(res.ForLLM, "task entry") || strings.Contains(res.ForLLM, "project entry") {
		t.Errorf("task log = %s, want only the task entry", res.ForLLM)
	}
	res, err = p.handleProjectLogGet(call(decodeArgs(t, `{"project":"kp"}`)))
	if err != nil || res.IsError {
		t.Fatalf("get: %v %v", err, res)
	}
	if strings.Contains(res.ForLLM, "task entry") || !strings.Contains(res.ForLLM, "project entry") {
		t.Errorf("project log = %s, want only the project entry", res.ForLLM)
	}

	for _, task := range []string{"../../../escape", `..\escape`} {
		want := "invalid task " + strconv.Quote(task) + `: must not contain / or \`
		res, err := p.handleProjectLogAppend(call(map[string]any{"project": "kp", "task": task, "message": "m"}))
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || res.ForLLM != want {
			t.Errorf("append task %q: got %q (IsError=%v), want %q", task, res.ForLLM, res.IsError, want)
		}
		res, err = p.handleProjectLogGet(call(map[string]any{"project": "kp", "task": task}))
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || res.ForLLM != want {
			t.Errorf("get task %q: got %q (IsError=%v), want %q", task, res.ForLLM, res.IsError, want)
		}
	}
}

// TestTaskReport_QAVerdictEnum: task_report declares the values qa_verdict
// accepts.
func TestTaskReport_QAVerdictEnum(t *testing.T) {
	p := &Provider{}
	for _, def := range p.getToolDefinitions() {
		if def.Name != global.ToolTaskReport {
			continue
		}
		for _, prm := range def.Parameters {
			if prm.Name == "qa_verdict" {
				want := []any{global.QAVerdictPass, global.QAVerdictFail, global.QAVerdictEscalate}
				if !reflect.DeepEqual(prm.Enum, want) {
					t.Errorf("qa_verdict enum = %v, want %v", prm.Enum, want)
				}
				return
			}
		}
	}
	t.Fatal("task_report does not declare qa_verdict")
}

// TestListItemTags_Malformed: list_item_add, list_item_update, and
// list_item_search refuse a tags value that is not an array of strings,
// naming what is wrong, instead of ignoring it; absent or null tags are
// accepted.
func TestListItemTags_Malformed(t *testing.T) {
	p := newKnowledgeProvider(t, false)
	if res, err := p.handleListCreate(call(decodeArgs(t, `{"source":"project","project":"kp","list":"tags","name":"N","items":[{"id":"a","title":"A","content":"x","tags":["keep"]}]}`))); err != nil || res.IsError {
		t.Fatalf("create list: %v %+v", err, res)
	}
	tools := []struct {
		name   string
		handle func(*toolspec.ToolCall) (*toolspec.Result, error)
		args   string
	}{
		{"add", p.handleListItemAdd, `"title":"B","content":"y"`},
		{"update", p.handleListItemUpdate, `"id":"a"`},
		{"search", p.handleListItemSearch, ``},
	}
	tests := []struct {
		name      string
		tags      string
		wantError string
	}{
		{"null", `null`, ""},
		{"array of strings", `["keep"]`, ""},
		{"string", `"keep,other"`, "tags must be an array of strings"},
		{"object", `{"keep":true}`, "tags must be an array of strings"},
		{"number element", `["keep",1]`, "tags[1] must be a string"},
		{"null element", `[null]`, "tags[0] must be a string"},
	}
	for _, tool := range tools {
		for _, tc := range tests {
			t.Run(tool.name+"/"+tc.name, func(t *testing.T) {
				args := `{"source":"project","project":"kp","list":"tags","tags":` + tc.tags
				if tool.args != "" {
					args += "," + tool.args
				}
				res, err := tool.handle(call(decodeArgs(t, args+"}")))
				if err != nil {
					t.Fatal(err)
				}
				if tc.wantError == "" {
					if res.IsError {
						t.Fatalf("refused: %s", res.ForLLM)
					}
					return
				}
				if !res.IsError || res.ForLLM != tc.wantError {
					t.Fatalf("got %q (IsError=%v), want error %q", res.ForLLM, res.IsError, tc.wantError)
				}
			})
		}
	}
	item, err := p.lists.GetItem("project", "kp", "", "tags", "a")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(item.Tags, []string{"keep"}) {
		t.Errorf("tags = %v after refused updates, want [keep]", item.Tags)
	}
}

// TestListCreate_ItemIDs: list_create gives initial items without an id an
// id the way list_item_add does, never one an explicit id already uses, and
// refuses two items with the same explicit id, naming it.
func TestListCreate_ItemIDs(t *testing.T) {
	tests := []struct {
		name      string
		items     string
		wantIDs   []string
		wantError string
	}{
		{"no ids", `[{"title":"A","content":"x"},{"title":"B","content":"y"}]`, []string{"item-001", "item-002"}, ""},
		{"mixed", `[{"title":"A","content":"x"},{"id":"item-002","title":"B","content":"y"},{"id":"alice","title":"C","content":"z"}]`, []string{"item-003", "item-002", "alice"}, ""},
		{"duplicate explicit ids", `[{"id":"bob","title":"A","content":"x"},{"id":"bob","title":"B","content":"y"}]`, nil, "duplicate item id: bob"},
	}
	p := newKnowledgeProvider(t, false)
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			listName := "ids-" + strconv.Itoa(i)
			res, err := p.handleListCreate(call(decodeArgs(t, `{"source":"project","project":"kp","list":"`+listName+`","name":"N","items":`+tc.items+`}`)))
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantError != "" {
				if !res.IsError || res.ForLLM != tc.wantError {
					t.Fatalf("got %q (IsError=%v), want error %q", res.ForLLM, res.IsError, tc.wantError)
				}
				return
			}
			if res.IsError {
				t.Fatalf("refused: %s", res.ForLLM)
			}
			list, err := p.lists.Get("project", "kp", "", listName)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, item := range list.Items {
				got = append(got, item.ID)
			}
			if !reflect.DeepEqual(got, tc.wantIDs) {
				t.Errorf("ids = %v, want %v", got, tc.wantIDs)
			}
		})
	}
}

// TestTaskReport_Format: task_report declares the formats it accepts and
// refuses any other instead of producing markdown.
func TestTaskReport_Format(t *testing.T) {
	p := newStateProvider(t)
	for _, format := range []string{"markdown", "md", "json"} {
		res, err := p.handleTaskReport(call(decodeArgs(t, `{"project":"`+stateProject+`","format":"`+format+`"}`)))
		if err != nil || res.IsError {
			t.Fatalf("format %s refused: %v %+v", format, err, res)
		}
	}
	res, err := p.handleTaskReport(call(decodeArgs(t, `{"project":"`+stateProject+`","format":"html"}`)))
	if err != nil {
		t.Fatal(err)
	}
	const want = `invalid format "html": must be one of markdown, md, json`
	if !res.IsError || res.ForLLM != want {
		t.Fatalf("got %q (IsError=%v), want error %q", res.ForLLM, res.IsError, want)
	}
	for _, def := range p.getToolDefinitions() {
		if def.Name != global.ToolTaskReport {
			continue
		}
		for _, prm := range def.Parameters {
			if prm.Name == "format" {
				if want := []any{"markdown", "md", "json"}; !reflect.DeepEqual(prm.Enum, want) {
					t.Errorf("format enum = %v, want %v", prm.Enum, want)
				}
				return
			}
		}
	}
	t.Fatal("task_report does not declare format")
}
