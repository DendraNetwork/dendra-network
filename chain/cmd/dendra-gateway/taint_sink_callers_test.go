package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The gosec taint findings on runStdin (G702) and runCommand (G702) are accepted in .gosec-accepted with
// reasons about their callers ("each caller builds an argv whose first element is the literal dendrad").
// An acceptance is pinned to the hash of the function where gosec reports, the sink, not to its callers: a
// new caller that hands it a request value would raise findings with the same identity, already accepted.
// This test pins the callers instead. A new, moved or removed reference fails it, named, so the reasons are
// read again before the list here is updated.

// sinkReferences counts, per "file::function", the references to the package-level function sink in the
// non-test Go files of dir, every target operating system and build tag included. A reference outside any function is counted
// under "<package>"; a method is named Receiver.Method.
func sinkReferences(t *testing.T, dir, sink string) map[string]int {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	refs := map[string]int{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		base := filepath.Base(name)
		count := func(scope string, n ast.Node) {
			ast.Inspect(n, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok {
					ast.Inspect(sel.X, func(m ast.Node) bool {
						if id, ok := m.(*ast.Ident); ok && id.Name == sink {
							refs[base+"::"+scope]++
						}
						return true
					})
					return false // sel.Sel names a field or method, never the package-level function
				}
				if id, ok := n.(*ast.Ident); ok && id.Name == sink {
					refs[base+"::"+scope]++
				}
				return true
			})
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok {
				count("<package>", d)
				continue
			}
			if fd.Recv == nil && fd.Name.Name == sink {
				// The declaration itself: it must stay in the file the acceptance points to.
				refs[base+"::"+sink+" (declaration)"]++
				if fd.Body != nil {
					count(sink, fd.Body)
				}
				continue
			}
			scope := fd.Name.Name
			if fd.Recv != nil && len(fd.Recv.List) > 0 {
				recv := fd.Recv.List[0].Type
				if star, ok := recv.(*ast.StarExpr); ok {
					recv = star.X
				}
				if id, ok := recv.(*ast.Ident); ok {
					scope = id.Name + "." + scope
				}
			}
			count(scope, fd.Type)
			if fd.Body != nil {
				count(scope, fd.Body)
			}
		}
	}
	return refs
}

func checkSinkCallers(t *testing.T, dir, sink string, want map[string]int) {
	t.Helper()
	got := sinkReferences(t, dir, sink)
	var diff []string
	for k, n := range got {
		if want[k] != n {
			diff = append(diff, fmt.Sprintf("%s: %d reference(s), the list expects %d", k, n, want[k]))
		}
	}
	for k, n := range want {
		if _, ok := got[k]; !ok {
			diff = append(diff, fmt.Sprintf("%s: no reference left, the list expects %d", k, n))
		}
	}
	sort.Strings(diff)
	if len(diff) > 0 {
		t.Fatalf("the callers of %s changed; read the .gosec-accepted reasons on %s again, then update this list:\n%s",
			sink, sink, strings.Join(diff, "\n"))
	}
}

func TestTaintSinkCallersRunStdin(t *testing.T) {
	checkSinkCallers(t, ".", "runStdin", map[string]int{
		"signing.go::runStdin (declaration)": 1,
		"signing.go::relaySigner.runOutput":  1,
	})
}

func TestTaintSinkCallersRunCommand(t *testing.T) {
	checkSinkCallers(t, ".", "runCommand", map[string]int{
		"tx.go::runCommand (declaration)":             1,
		"chainread.go::chainClient.anchoredEncPubkey": 1,
		"chainread.go::chainClient.jobsParams":        1,
		"chainread.go::chainClient.listMinersPages":   1,
		"model_id.go::chainClient.registryQuery":      1,
		"chainread.go::chainClient.balanceUdndr":      1,
		"chainread.go::keyAddress":                    1,
		"tx.go::chainClient.assignedCommittee":        1,
		"tx.go::chainClient.commitOf":                 1,
		"tx.go::chainClient.getBeacon":                1,
		"tx.go::chainClient.readJob":                  1,
		"tx.go::chainClient.txFrom":                   1,
		"tx.go::chainClient.simulateJob":              1,
		"tx.go::chainClient.txVerdict":                1,
		"tx.go::statusField":                          1,
	})
}
