// Maestro
// License: MIT

package maestro

import (
	"encoding/json"
	"fmt"
	"testing"

	"go.bison9.com/agent/toolspec"
	"go.bison9.com/maestro/global"
)

// wrongValues gives, for each declared argument type, a value of another
// type and the error it must get.
var wrongValues = map[string]struct {
	value any
	want  string
}{
	"string":  {5.0, "%s must be a string"},
	"number":  {"five", "%s must be a number"},
	"boolean": {"yes", "%s must be true or false"},
}

// TestArgTypes_AllTools: on every tool, a string, number, or boolean
// argument given a value of another type is refused, naming the argument
// and the type, instead of being replaced by its default. The check runs
// before the tool, so nothing is changed.
func TestArgTypes_AllTools(t *testing.T) {
	providers := map[string][]toolspec.ToolDefinition{}
	standalone := &Provider{}
	providers["standalone"] = standalone.RegisterTools(toolspec.Deps{Cfg: newPreparedConfig(t)})
	hosted := &Provider{}
	providers["hosted"] = hosted.RegisterTools(toolspec.Deps{Cfg: newPreparedConfig(t), Host: HostDeps{Dispatcher: stubDispatcher{}, Knowledge: nullSource{}}})

	// The arguments that used to be declared as the text "true" or "false"
	// are booleans now, and are checked like every other.
	formerlyText := map[string]string{
		global.ToolTaskSetUpdate + "/parallel":        "boolean",
		global.ToolTaskSetUpdate + "/skip_validation": "boolean",
		global.ToolTaskRun + "/parallel":              "boolean",
		global.ToolListGetSummary + "/complete":       "boolean",
		global.ToolListItemSearch + "/complete":       "boolean",
	}
	for _, def := range providers["standalone"] {
		for _, prm := range def.Parameters {
			if want, ok := formerlyText[def.Name+"/"+prm.Name]; ok && prm.Type != want {
				t.Errorf("%s %s is declared %s, want %s", def.Name, prm.Name, prm.Type, want)
			}
		}
	}

	for mode, defs := range providers {
		checked := 0
		for _, def := range defs {
			for _, prm := range def.Parameters {
				wrong, ok := wrongValues[prm.Type]
				if !ok {
					continue
				}
				checked++
				t.Run(mode+"/"+def.Name+"/"+prm.Name, func(t *testing.T) {
					res, err := def.Handler(call(map[string]any{prm.Name: wrong.value}))
					if err != nil {
						t.Fatalf("error %v, want a refusal", err)
					}
					want := fmt.Sprintf(wrong.want, prm.Name)
					if res == nil || !res.IsError || res.ForLLM != want {
						t.Fatalf("got %+v, want error %q", res, want)
					}
				})
			}
		}
		if checked == 0 {
			t.Fatalf("%s: no arguments checked", mode)
		}
	}
}

// TestCheckArgTypes: values of the declared type, in the forms the tools
// read, pass; absent and null arguments are not checked.
func TestCheckArgTypes(t *testing.T) {
	params := []toolspec.Parameter{
		{Name: "s", Type: "string"},
		{Name: "n", Type: "number"},
		{Name: "b", Type: "boolean"},
		{Name: "a", Type: "array"},
		{Name: "o", Type: "object"},
	}
	tests := []struct {
		name string
		args map[string]any
		want string
	}{
		{"none", map[string]any{}, ""},
		{"nulls", map[string]any{"s": nil, "n": nil, "b": nil}, ""},
		{"right types", map[string]any{"s": "x", "n": 2.0, "b": true}, ""},
		{"number forms", map[string]any{"n": "3"}, ""},
		{"int", map[string]any{"n": 3}, ""},
		{"int64", map[string]any{"n": int64(3)}, ""},
		{"json number", map[string]any{"n": json.Number("3")}, ""},
		{"boolean text", map[string]any{"b": "TRUE"}, ""},
		{"boolean false text", map[string]any{"b": "false"}, ""},
		{"empty text means left out", map[string]any{"s": "", "n": "", "b": ""}, ""},
		{"undeclared", map[string]any{"x": 5.0}, ""},
		{"arrays and objects are left to the tool", map[string]any{"a": "x", "o": "y"}, ""},
		{"string given a boolean", map[string]any{"s": true}, "s must be a string"},
		{"string given a list", map[string]any{"s": []any{"x"}}, "s must be a string"},
		{"number given a boolean", map[string]any{"n": true}, "n must be a number"},
		{"boolean given a number", map[string]any{"b": 1.0}, "b must be true or false"},
		{"first problem in declared order", map[string]any{"b": 1.0, "s": 2.0}, "s must be a string"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := checkArgTypes(params, tc.args); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestTaskReport_FormatNotString: a format that is not a string is refused
// rather than read as the default, markdown.
func TestTaskReport_FormatNotString(t *testing.T) {
	p := &Provider{}
	defs := p.RegisterTools(toolspec.Deps{Cfg: newPreparedConfig(t), Host: HostDeps{Dispatcher: stubDispatcher{}}})
	if _, err := p.projects.Create(stateProject, "State", "", "", "", "none"); err != nil {
		t.Fatal(err)
	}
	for _, def := range defs {
		if def.Name != global.ToolTaskReport {
			continue
		}
		res, err := def.Handler(call(decodeArgs(t, `{"project":"`+stateProject+`","format":5}`)))
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || res.ForLLM != "format must be a string" {
			t.Fatalf("got %q (IsError=%v), want error %q", res.ForLLM, res.IsError, "format must be a string")
		}
		return
	}
	t.Fatal("task_report not registered")
}
