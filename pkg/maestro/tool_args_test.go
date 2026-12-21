// Maestro
// License: MIT

package maestro

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// argRead is one argument a handler reads, with the JSON types the way it is
// read accepts. A nil types slice means the read does not reveal a type.
type argRead struct {
	types []string
}

// readerTypes maps the argument helpers to the declared types they read.
var readerTypes = map[string][]string{
	"parseString":  {"string"},
	"parseFloat64": {"number", "integer"},
	"parseBool":    {"boolean"},
	"optionalBool": {"boolean"},
}

// assertTypes maps a Go type asserted on a raw argument to the declared types
// that decode to it.
var assertTypes = map[string][]string{
	"string":                 {"string"},
	"bool":                   {"boolean"},
	"float64":                {"number", "integer"},
	"map[string]any":         {"object"},
	"map[string]interface{}": {"object"},
	"[]any":                  {"array"},
	"[]interface{}":          {"array"},
}

// argScanner finds, by reading the package source, every argument each tool
// handler reads, following the package's own helpers the arguments are
// passed to.
type argScanner struct {
	t     *testing.T
	fset  *token.FileSet
	funcs map[string]*ast.FuncDecl // "name" for functions, "Provider.name" for methods
}

func newArgScanner(t *testing.T) *argScanner {
	t.Helper()
	s := &argScanner{t: t, fset: token.NewFileSet(), funcs: map[string]*ast.FuncDecl{}}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(s.fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			s.funcs[funcKey(fd)] = fd
		}
	}
	return s
}

func funcKey(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	typ := fd.Recv.List[0].Type
	if star, ok := typ.(*ast.StarExpr); ok {
		typ = star.X
	}
	if id, ok := typ.(*ast.Ident); ok {
		return id.Name + "." + fd.Name.Name
	}
	return fd.Name.Name
}

// handlerReads returns the arguments read by the handler method name.
func (s *argScanner) handlerReads(name string) map[string]argRead {
	fd := s.funcs["Provider."+name]
	if fd == nil {
		s.t.Fatalf("handler %s not found in the package source", name)
	}
	out := map[string]argRead{}
	s.scan(fd, map[string]bool{}, map[string]bool{}, out, map[string]bool{})
	return out
}

// scan collects the reads in fd, where callNames are the variables holding
// the *toolspec.ToolCall and argNames those holding its argument map. Names
// are tracked per function, which is enough for the short handlers here.
func (s *argScanner) scan(fd *ast.FuncDecl, callNames, argNames map[string]bool, out map[string]argRead, seen map[string]bool) {
	key := funcKey(fd)
	if seen[key] {
		return
	}
	seen[key] = true
	defer delete(seen, key)

	// A handler's own parameter is the tool call.
	for _, field := range fd.Type.Params.List {
		if isToolCallType(field.Type) {
			for _, n := range field.Names {
				callNames[n.Name] = true
			}
		}
	}

	isArgs := func(e ast.Expr) bool {
		switch x := e.(type) {
		case *ast.SelectorExpr:
			id, ok := x.X.(*ast.Ident)
			return ok && x.Sel.Name == "Args" && callNames[id.Name]
		case *ast.Ident:
			return argNames[x.Name]
		}
		return false
	}
	isCall := func(e ast.Expr) bool {
		id, ok := e.(*ast.Ident)
		return ok && callNames[id.Name]
	}
	// argIndex returns the argument name when e reads one from the map.
	argIndex := func(e ast.Expr) (string, bool) {
		ix, ok := e.(*ast.IndexExpr)
		if !ok || !isArgs(ix.X) {
			return "", false
		}
		return s.literal(ix.Index), true
	}
	// scoped holds the assignments read within an if statement, so their
	// variables' uses are looked up in that statement only.
	scoped := map[*ast.AssignStmt]bool{}

	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.IfStmt:
			// if val, ok := args["key"]; ok { ... val.(T) ... }
			if as, ok := x.Init.(*ast.AssignStmt); ok && len(as.Rhs) == 1 {
				if name, ok := argIndex(as.Rhs[0]); ok {
					scoped[as] = true
					var types []string
					if id, ok := as.Lhs[0].(*ast.Ident); ok {
						types = s.rawTypes(x, id.Name)
					}
					s.record(out, name, types)
				}
			}
		case *ast.AssignStmt:
			// args := call.Args
			if len(x.Lhs) == 1 && len(x.Rhs) == 1 && isArgs(x.Rhs[0]) {
				if id, ok := x.Lhs[0].(*ast.Ident); ok {
					argNames[id.Name] = true
				}
			}
			// raw, ok := args["key"], outside an if statement
			if len(x.Rhs) == 1 && !scoped[x] {
				if name, ok := argIndex(x.Rhs[0]); ok {
					var types []string
					if id, ok := x.Lhs[0].(*ast.Ident); ok {
						types = s.rawTypes(fd.Body, id.Name)
					}
					s.record(out, name, types)
				}
			}
		case *ast.CallExpr:
			callee := s.callee(x.Fun)
			if types, ok := readerTypes[callee]; ok {
				if len(x.Args) >= 2 && isArgs(x.Args[0]) {
					s.record(out, s.literal(x.Args[1]), types)
				}
				return true
			}
			target := s.funcs[callee]
			if target == nil {
				return true
			}
			// Follow the call when it passes the tool call or its arguments.
			nextCall := map[string]bool{}
			nextArgs := map[string]bool{}
			passes := false
			pos := 0
			for _, field := range target.Type.Params.List {
				names := field.Names
				if len(names) == 0 {
					pos++
					continue
				}
				for _, nm := range names {
					if pos < len(x.Args) {
						if isArgs(x.Args[pos]) {
							nextArgs[nm.Name] = true
							passes = true
						} else if isCall(x.Args[pos]) {
							nextCall[nm.Name] = true
							passes = true
						}
					}
					pos++
				}
			}
			if passes {
				s.scan(target, nextCall, nextArgs, out, seen)
			}
		}
		return true
	})
}

// callee names the package function or Provider method a call invokes.
func (s *argScanner) callee(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		if id, ok := f.X.(*ast.Ident); ok && id.Name == "p" {
			return "Provider." + f.Sel.Name
		}
	}
	return ""
}

// literal returns the string literal used as an argument name; a name that is
// not a literal cannot be checked, so the test fails on it.
func (s *argScanner) literal(e ast.Expr) string {
	lit, ok := e.(*ast.BasicLit)
	if ok && lit.Kind == token.STRING {
		v, err := strconv.Unquote(lit.Value)
		if err == nil {
			return v
		}
	}
	s.t.Errorf("%s: argument name is not a string literal; the argument check cannot follow it", s.fset.Position(e.Pos()))
	return ""
}

// rawTypes infers the declared types a raw argument value held in variable v
// accepts from how scope uses it: a type assertion, or JSON re-decoding (an
// array or an object).
func (s *argScanner) rawTypes(scope ast.Node, v string) []string {
	var types []string
	ast.Inspect(scope, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.TypeAssertExpr:
			if id, ok := x.X.(*ast.Ident); ok && id.Name == v && x.Type != nil {
				types = append(types, assertTypes[exprString(x.Type)]...)
			}
		case *ast.CallExpr:
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok && exprString(sel) == "json.Marshal" && len(x.Args) == 1 {
				if id, ok := x.Args[0].(*ast.Ident); ok && id.Name == v {
					types = append(types, "array", "object")
				}
			}
		}
		return true
	})
	return types
}

func (s *argScanner) record(out map[string]argRead, name string, types []string) {
	if name == "" {
		return
	}
	prev := out[name]
	prev.types = append(prev.types, types...)
	out[name] = prev
}

func isToolCallType(e ast.Expr) bool {
	return exprString(e) == "*toolspec.ToolCall"
}

func exprString(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return exprString(x.X) + "." + x.Sel.Name
	case *ast.StarExpr:
		return "*" + exprString(x.X)
	case *ast.MapType:
		return "map[" + exprString(x.Key) + "]" + exprString(x.Value)
	case *ast.ArrayType:
		return "[]" + exprString(x.Elt)
	case *ast.InterfaceType:
		return "interface{}"
	}
	return ""
}

// handlerName is the method name behind a tool definition's handler value.
func handlerName(h any) string {
	full := runtime.FuncForPC(reflect.ValueOf(h).Pointer()).Name()
	full = strings.TrimSuffix(full, "-fm")
	return full[strings.LastIndex(full, ".")+1:]
}

// TestToolArgsMatchHandlers: every argument a handler reads is declared on
// its tool with a type the handler's read accepts, and every declared
// argument is read. It reads the handler source, so a new argument that is
// read but not declared, or declared but never read, fails here.
func TestToolArgsMatchHandlers(t *testing.T) {
	s := newArgScanner(t)
	p := &Provider{}
	for _, def := range p.getToolDefinitions() {
		reads := s.handlerReads(handlerName(def.Handler))
		declared := map[string]string{}
		for _, prm := range def.Parameters {
			declared[prm.Name] = prm.Type
		}

		var names []string
		for name := range reads {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			typ, ok := declared[name]
			if !ok {
				t.Errorf("%s reads %q, which the tool does not declare", def.Name, name)
				continue
			}
			if want := reads[name].types; len(want) > 0 && !contains(want, typ) {
				t.Errorf("%s declares %q as %s, but the handler reads it as %s", def.Name, name, typ, strings.Join(uniq(want), " or "))
			}
		}
		for _, prm := range def.Parameters {
			if _, ok := reads[prm.Name]; !ok {
				t.Errorf("%s declares %q, which the handler never reads", def.Name, prm.Name)
			}
		}
	}
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func uniq(list []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range list {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
