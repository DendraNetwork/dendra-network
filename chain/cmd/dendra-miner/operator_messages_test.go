package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestMinerStringsUseMainnetWording(t *testing.T) {
	files := token.NewFileSet()
	check := func(location, value string) {
		lower := strings.ToLower(value)
		if strings.Contains(lower, "season") || strings.Contains(lower, "testnet-miner") {
			t.Errorf("%s: obsolete operator wording", location)
		}
	}
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if strings.HasPrefix(filepath.ToSlash(path), "internal/minerapp/ui/") {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			check(path, string(raw))
			return nil
		}
		if filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(files, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(node ast.Node) bool {
			literal, ok := node.(*ast.BasicLit)
			if ok && literal.Kind == token.STRING {
				value, err := strconv.Unquote(literal.Value)
				if err != nil {
					t.Fatal(err)
				}
				check(files.Position(literal.Pos()).String(), value)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
