// Maestro
// License: MIT

package maestro

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"go.bison9.com/agent/toolspec"
)

// withArgTypeChecks returns defs with every handler refusing a call that
// gives a declared string, number, or boolean argument a value of another
// type, naming the argument and the type, before the tool runs. Without it
// the tools' argument readers (parseString, parseFloat64, parseBool) would
// quietly use the argument's default. Arrays and objects are checked by the
// tools that take them, which name the element that is wrong.
func withArgTypeChecks(defs []toolspec.ToolDefinition) []toolspec.ToolDefinition {
	for i := range defs {
		params := defs[i].Parameters
		handler := defs[i].Handler
		if handler == nil || len(params) == 0 {
			continue
		}
		defs[i].Handler = func(call *toolspec.ToolCall) (*toolspec.Result, error) {
			if msg := checkArgTypes(params, call.Args); msg != "" {
				return &toolspec.Result{ForLLM: msg, IsError: true}, nil
			}
			return handler(call)
		}
	}
	return defs
}

// checkArgTypes returns the error for the first argument, in declared order,
// whose value cannot be read as its declared type, or "" when all can. An
// absent or null argument is not checked, nor is an empty text given for a
// number or a boolean: it means the argument was left out. A value passes in
// each form the argument readers accept: a number may be given as text that
// parses as one, and a boolean as the text true or false in any case.
func checkArgTypes(params []toolspec.Parameter, args map[string]any) string {
	for _, prm := range params {
		v, ok := args[prm.Name]
		if !ok || v == nil || (v == "" && prm.Type != "string") {
			continue
		}
		switch prm.Type {
		case "string":
			if _, ok := v.(string); !ok {
				return fmt.Sprintf("%s must be a string", prm.Name)
			}
		case "number":
			if _, ok := toFloat64(v); !ok {
				return fmt.Sprintf("%s must be a number", prm.Name)
			}
		case "boolean":
			if _, ok := toBool(v); !ok {
				return fmt.Sprintf("%s must be true or false", prm.Name)
			}
		}
	}
	return ""
}

// toFloat64 reads v as a number: a Go number, a json.Number, or text that
// parses as one.
func toFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(n, 64)
		return f, err == nil
	}
	return 0, false
}

// toBool reads v as a boolean: a bool, or the text true or false in any case.
func toBool(v any) (bool, bool) {
	switch b := v.(type) {
	case bool:
		return b, true
	case string:
		switch strings.ToLower(b) {
		case "true":
			return true, true
		case "false":
			return false, true
		}
	}
	return false, false
}
