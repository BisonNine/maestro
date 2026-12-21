// Maestro
// License: MIT

package maestro

import (
	"testing"

	"go.bison9.com/agent/toolspec"

	"go.bison9.com/maestro/global"
)

// TestTaskSetLimits_Declared: taskset_create and taskset_update offer
// max_worker and max_qa as optional numbers, so a model can discover them.
func TestTaskSetLimits_Declared(t *testing.T) {
	defs := registerProvider(t, nil)
	for _, tool := range []string{global.ToolTaskSetCreate, global.ToolTaskSetUpdate} {
		for _, param := range []string{"max_worker", "max_qa"} {
			var found *toolspec.Parameter
			for i := range defs {
				if defs[i].Name != tool {
					continue
				}
				for j := range defs[i].Parameters {
					if defs[i].Parameters[j].Name == param {
						found = &defs[i].Parameters[j]
					}
				}
			}
			if found == nil {
				t.Errorf("%s does not declare %s", tool, param)
				continue
			}
			if found.Type != "number" || found.Required || found.Description == "" {
				t.Errorf("%s.%s = %+v, want an optional, described number", tool, param, *found)
			}
		}
	}
}

// TestTaskSetLimits_Create: the limits given to taskset_create are stored on
// the task set; omitted ones take the defaults; out-of-range ones are refused.
func TestTaskSetLimits_Create(t *testing.T) {
	p := newKnowledgeProvider(t, false)

	tests := []struct {
		name    string
		args    string
		want    global.Limits
		refused bool
	}{
		{"both set", `"max_worker":4,"max_qa":3`, global.Limits{MaxWorker: 4, MaxQA: 3}, false},
		{"omitted", ``, global.Limits{MaxWorker: global.DefaultMaxWorker, MaxQA: global.DefaultMaxQA}, false},
		{"zero means default", `"max_worker":0,"max_qa":0`, global.Limits{MaxWorker: global.DefaultMaxWorker, MaxQA: global.DefaultMaxQA}, false},
		{"worker above limit", `"max_worker":6`, global.Limits{}, true},
		{"qa above limit", `"max_qa":6`, global.Limits{}, true},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := "limits" + string(rune('a'+i))
			args := `{"project":"kp","path":"` + path + `","title":"L"`
			if tc.args != "" {
				args += "," + tc.args
			}
			res, err := p.handleTaskSetCreate(call(decodeArgs(t, args+"}")))
			if err != nil {
				t.Fatal(err)
			}
			if tc.refused {
				if !res.IsError {
					t.Errorf("accepted %s", tc.args)
				}
				return
			}
			if res.IsError {
				t.Fatalf("refused: %s", res.ForLLM)
			}
			ts, err := p.tasks.GetTaskSet("kp", path)
			if err != nil {
				t.Fatal(err)
			}
			if ts.Limits.MaxWorker != tc.want.MaxWorker || ts.Limits.MaxQA != tc.want.MaxQA {
				t.Errorf("stored limits %+v, want worker=%d qa=%d", ts.Limits, tc.want.MaxWorker, tc.want.MaxQA)
			}
		})
	}
}

// TestTaskSetLimits_Update: taskset_update changes only the limits it is
// given, 0 resets one to its default, and an out-of-range value is refused
// without changing anything.
func TestTaskSetLimits_Update(t *testing.T) {
	p := newKnowledgeProvider(t, false)
	if res, err := p.handleTaskSetCreate(call(decodeArgs(t, `{"project":"kp","path":"lim","title":"L","max_worker":3,"max_qa":4}`))); err != nil || res.IsError {
		t.Fatalf("create: %v %v", err, res)
	}

	steps := []struct {
		args    string
		want    global.Limits
		refused bool
	}{
		{`"max_worker":5`, global.Limits{MaxWorker: 5, MaxQA: 4}, false},
		{`"max_qa":1`, global.Limits{MaxWorker: 5, MaxQA: 1}, false},
		{`"title":"L2"`, global.Limits{MaxWorker: 5, MaxQA: 1}, false},
		{`"max_worker":0`, global.Limits{MaxWorker: global.DefaultMaxWorker, MaxQA: 1}, false},
		{`"max_qa":6`, global.Limits{MaxWorker: global.DefaultMaxWorker, MaxQA: 1}, true},
	}
	for _, s := range steps {
		res, err := p.handleTaskSetUpdate(call(decodeArgs(t, `{"project":"kp","path":"lim",`+s.args+`}`)))
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError != s.refused {
			t.Errorf("%s: IsError=%v, want %v (%s)", s.args, res.IsError, s.refused, res.ForLLM)
		}
		ts, err := p.tasks.GetTaskSet("kp", "lim")
		if err != nil {
			t.Fatal(err)
		}
		if ts.Limits.MaxWorker != s.want.MaxWorker || ts.Limits.MaxQA != s.want.MaxQA {
			t.Errorf("after %s: limits %+v, want worker=%d qa=%d", s.args, ts.Limits, s.want.MaxWorker, s.want.MaxQA)
		}
	}
}
