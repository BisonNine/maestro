// Maestro
// License: MIT

package maestro

import (
	"reflect"
	"strings"
	"testing"

	"go.bison9.com/maestro/global"
)

// TestTaskSetUpdate_BoolArgs: taskset_update's parallel and skip_validation
// take a boolean or the text true or false; left out, null, or empty, they
// keep the stored value.
func TestTaskSetUpdate_BoolArgs(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  bool
	}{
		{"boolean true", `true`, true},
		{"text true", `"true"`, true},
		{"text TRUE", `"TRUE"`, true},
		{"empty keeps", `""`, true},
		{"null keeps", `null`, true},
		{"boolean false", `false`, false},
		{"text false", `"false"`, false},
	}
	for _, field := range []string{"parallel", "skip_validation"} {
		p := newKnowledgeProvider(t, false)
		for _, tc := range tests {
			t.Run(field+"/"+tc.name, func(t *testing.T) {
				// Start from true, so "keeps" is told apart from "sets false".
				if res, err := p.handleTaskSetUpdate(call(decodeArgs(t, `{"project":"kp","path":"main","`+field+`":true}`))); err != nil || res.IsError {
					t.Fatalf("reset: %v %+v", err, res)
				}
				res, err := p.handleTaskSetUpdate(call(decodeArgs(t, `{"project":"kp","path":"main","`+field+`":`+tc.value+`}`)))
				if err != nil || res.IsError {
					t.Fatalf("%v %+v", err, res)
				}
				ts, err := p.tasks.GetTaskSet("kp", "main")
				if err != nil {
					t.Fatal(err)
				}
				got := ts.Parallel
				if field == "skip_validation" {
					got = ts.SkipValidation
				}
				if got != tc.want {
					t.Errorf("%s = %v, want %v", field, got, tc.want)
				}
			})
		}
	}
}

// TestTaskRun_ParallelBool: task_run's parallel takes a boolean or the text
// true or false.
func TestTaskRun_ParallelBool(t *testing.T) {
	for _, value := range []string{`true`, `"false"`, `""`} {
		p := newKnowledgeProvider(t, false)
		res, err := p.handleTaskRun(call(decodeArgs(t, `{"project":"kp","parallel":`+value+`}`)))
		if err != nil || res.IsError {
			t.Fatalf("parallel %s: %v %+v", value, err, res)
		}
		p.runner.Wait()
	}
}

// TestListComplete_Bool: the complete filter of list_get_summary and
// list_item_search, and complete and clear_tags on list_item_update, take a
// boolean or the text true or false; an empty filter means no filter.
func TestListComplete_Bool(t *testing.T) {
	p := newKnowledgeProvider(t, false)
	if res, err := p.handleListCreate(call(decodeArgs(t, `{"source":"project","project":"kp","list":"c","name":"N","items":[`+
		`{"id":"a","title":"A","content":"x","tags":["t"]},{"id":"b","title":"B","content":"y","tags":["t"]}]}`))); err != nil || res.IsError {
		t.Fatalf("create: %v %+v", err, res)
	}
	for _, args := range []string{`"complete":"true"`, `"clear_tags":"true"`} {
		if res, err := p.handleListItemUpdate(call(decodeArgs(t, `{"source":"project","project":"kp","list":"c","id":"a",`+args+`}`))); err != nil || res.IsError {
			t.Fatalf("update %s: %v %+v", args, err, res)
		}
	}
	item, err := p.lists.GetItem("project", "kp", "", "c", "a")
	if err != nil {
		t.Fatal(err)
	}
	if !item.Complete || len(item.Tags) != 0 {
		t.Fatalf("item a: complete=%v tags=%v, want complete and no tags", item.Complete, item.Tags)
	}

	tests := []struct {
		value string
		want  []string
	}{
		{`true`, []string{"a"}},
		{`"true"`, []string{"a"}},
		{`false`, []string{"b"}},
		{`"FALSE"`, []string{"b"}},
		{`""`, []string{"a", "b"}},
		{`null`, []string{"a", "b"}},
	}
	for _, tc := range tests {
		for name, handle := range map[string]func(map[string]any) (string, error){
			global.ToolListGetSummary: func(a map[string]any) (string, error) {
				res, err := p.handleListGetSummary(call(a))
				if err == nil && res.IsError {
					t.Fatalf("refused: %s", res.ForLLM)
				}
				return res.ForLLM, err
			},
			global.ToolListItemSearch: func(a map[string]any) (string, error) {
				res, err := p.handleListItemSearch(call(a))
				if err == nil && res.IsError {
					t.Fatalf("refused: %s", res.ForLLM)
				}
				return res.ForLLM, err
			},
		} {
			out, err := handle(decodeArgs(t, `{"source":"project","project":"kp","list":"c","complete":`+tc.value+`}`))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, id := range []string{"a", "b"} {
				if strings.Contains(out, `"id":"`+id+`"`) {
					got = append(got, id)
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("%s complete=%s: items %v, want %v", name, tc.value, got, tc.want)
			}
		}
	}
}
