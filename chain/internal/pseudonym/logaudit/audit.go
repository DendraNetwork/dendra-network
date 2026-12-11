// Package logaudit is the static half of the "no journal of addresses or content" guarantee: it
// reads the Go sources of a service and reports every logging call that is handed a value named
// like a client address or like request or answer content.
//
// It is a ratchet, not a proof: a leak under another name passes. The dynamic benches of the
// gateway and of the relay (they send a canary address and a canary prompt through the real
// handlers and read every journal back) are the other half.
package logaudit

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Forbidden are the names that must never reach a logging call: they carry a peer address or the
// words of a request or of an answer. Matching is on the whole identifier or selector name, in
// lower case.
var Forbidden = map[string]bool{
	"remoteaddr": true, "clientip": true, "realip": true, "xff": true, "peer": true,
	"prompt": true, "msgs": true, "messages": true, "flat": true, "content": true,
	"answer": true, "completion": true, "plaintext": true, "body": true,
}

// loggers are the call shapes that write to a journal: the name of the function or method.
var loggers = map[string]bool{
	"logf": true, "Printf": true, "Println": true, "Print": true,
	"Fprintf": true, "Fprintln": true, "Fprint": true,
	"Fatalf": true, "Fatal": true, "Panicf": true,
	"Infof": true, "Warnf": true, "Debugf": true,
}

// Finding is one logging call that carries a forbidden name.
type Finding struct {
	File string
	Line int
	Name string // the forbidden name found among the arguments
	Call string // the logging function
}

func (f Finding) String() string {
	return fmt.Sprintf("%s:%d: %s(...) is handed %q", f.File, f.Line, f.Call, f.Name)
}

// Audit reads the non-test Go files of one directory (not its subdirectories) and returns the
// findings, in file and line order.
func Audit(dir string) ([]Finding, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []Finding
	fset := token.NewFileSet()
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, n), nil, 0)
		if err != nil {
			return nil, err
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			name := calleeName(call.Fun)
			if !loggers[name] {
				return true
			}
			args := call.Args
			if strings.HasPrefix(name, "Fprint") {
				// Only a write to a standard stream is a journal line; a write to a response or a
				// file is the program's output.
				if len(args) == 0 || !isStdStream(args[0]) {
					return true
				}
				args = args[1:]
			}
			for _, arg := range args {
				for _, bad := range forbiddenIn(arg) {
					out = append(out, Finding{File: n, Line: fset.Position(call.Pos()).Line, Name: bad, Call: name})
				}
			}
			return true
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		return out[i].Line < out[j].Line
	})
	return out, nil
}

func isStdStream(e ast.Expr) bool {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name == "stdout" || v.Name == "stderr"
	case *ast.SelectorExpr:
		return v.Sel.Name == "Stdout" || v.Sel.Name == "Stderr"
	}
	return false
}

func calleeName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

// forbiddenIn lists the forbidden names used in one argument, not looking into function literals
// (their own logging calls are audited on their own).
func forbiddenIn(arg ast.Expr) []string {
	var found []string
	ast.Inspect(arg, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.Ident:
			if Forbidden[strings.ToLower(v.Name)] {
				found = append(found, v.Name)
			}
		case *ast.SelectorExpr:
			if Forbidden[strings.ToLower(v.Sel.Name)] {
				found = append(found, v.Sel.Name)
			}
		}
		return true
	})
	return found
}

// BareServers returns every http.Server literal of the non-test Go files of one directory that
// leaves ErrorLog unset or not set by ServerErrorLog: such a server writes "http: TLS handshake error from <peer>" and the peer
// of a panic to the standard error stream. A server built from a variable is not seen; the
// services build theirs inline.
func BareServers(dir string) ([]Finding, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []Finding
	fset := token.NewFileSet()
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, n), nil, 0)
		if err != nil {
			return nil, err
		}
		ast.Inspect(file, func(node ast.Node) bool {
			lit, ok := node.(*ast.CompositeLit)
			if !ok {
				return true
			}
			sel, ok := lit.Type.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Server" {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "http" {
				return true
			}
			for _, el := range lit.Elts {
				if kv, ok := el.(*ast.KeyValueExpr); ok {
					if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "ErrorLog" {
						// Set to the scrubbed logger, not to nil or to the standard one.
						if call, ok := kv.Value.(*ast.CallExpr); ok && calleeName(call.Fun) == "ServerErrorLog" {
							return true
						}
					}
				}
			}
			out = append(out, Finding{File: n, Line: fset.Position(lit.Pos()).Line, Name: "ErrorLog not set by ServerErrorLog", Call: "http.Server"})
			return true
		})
	}
	return out, nil
}
