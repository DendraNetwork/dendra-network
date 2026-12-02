package keeper_test

import (
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The fee of a job is written once, by OpenJob, and never again (R114, G9).
//
// Every settlement, refund, slash and unwind reads `job.Fee` to compute what it pays: a handler that
// rewrote it after the open would change the arithmetic of every later path, and the client's escrow
// would no longer be the amount the paths share out. The conservation bench
// (app/fee_conservation_test.go::TestFeeConservationOnEveryTerminalPath) checks the fee on the paths it
// drives; this test checks the source, so that a write on a path nobody drives is refused too.
//
// The check is typed, not textual. The keeper package is type-checked against the export data of its
// dependencies, and a write counts only when the field object written is the `Fee` field of
// `x/jobs/types.Job` (fwJobFeeField). That object is the same through a value or a pointer, through a
// job embedded in another struct (the promoted field), and through a type defined on the job, whose
// underlying struct is the job's own. `HeldFee`, a message's `Fee` and any other struct's `Fee`, a
// struct shaped like a job included, are other objects to the type checker, so they cannot be mistaken
// for it (TestJobFeeGuardSeesOnlyAJobsFee proves both on a fabricated package).
//
// A write is an assignment (plain or compound), an increment or decrement, taking the field's address,
// or a composite literal of the job, an alias of it or a type defined on it that sets the field, keyed
// or positional. Out of reach of a source check, and named so nobody reads more into this test: a
// whole-struct overwrite (`*job = other`, or a conversion back from a defined type), a generated method
// that resets the struct (`Reset`, `Unmarshal`), reflection, and code outside this package.

const fwJobsTypesPath = "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
const fwKeeperPath = "github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"

// fwAllowed is the one function allowed to write a job's fee: msg_server_open_job.go::OpenJob.
const fwAllowed = "msgServer.OpenJob"

type fwWrite struct {
	file string // base name of the file
	line int
	fn   string // enclosing function, "Recv.Name" for a method
	kind string // assign, incdec, address, literal
}

func (w fwWrite) String() string {
	return fmt.Sprintf("%s:%d in %s (%s)", w.file, w.line, w.fn, w.kind)
}

// fwGoList runs the go command of the toolchain that built this test.
func fwGoList(t *testing.T, args ...string) string {
	t.Helper()
	goBin := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(goBin); err != nil {
		goBin, err = exec.LookPath("go")
		require.NoError(t, err, "the go command is needed to read the export data of the keeper's dependencies")
	}
	cmd := exec.Command(goBin, append([]string{"list"}, args...)...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, "go list %v: %s", args, stderr.String())
	return string(out)
}

// fwImporter resolves every import of the keeper package from its compiled export data.
func fwImporter(t *testing.T, fset *token.FileSet) types.Importer {
	t.Helper()
	exports := map[string]string{}
	for _, line := range strings.Split(fwGoList(t, "-export", "-deps", "-f", "{{if .Export}}{{.ImportPath}}={{.Export}}{{end}}", "."), "\n") {
		if path, file, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			exports[path] = file
		}
	}
	require.Contains(t, exports, fwJobsTypesPath, "premise: the export data of x/jobs/types is listed")
	return importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		file, ok := exports[path]
		if !ok {
			return nil, fmt.Errorf("no export data for %q", path)
		}
		return os.Open(file)
	})
}

// fwJobFeeField returns the object of the `Fee` field of x/jobs/types.Job, as the type checker of
// `pkg` imported it.
//
// The guard compares field objects, not names or receivers. A field promoted from an embedded job
// (`struct{ types.Job }`, by value or by pointer) is the job's own field object, and so is the field of
// a defined type (`type x types.Job`, or a type defined on that one), whose underlying struct is the
// job's own. A message's `Fee`, `HeldFee`, or the `Fee` of a struct merely shaped like a job are other
// objects.
func fwJobFeeField(t *testing.T, pkg *types.Package) *types.Var {
	t.Helper()
	var jobs *types.Package
	for _, imp := range pkg.Imports() {
		if imp.Path() == fwJobsTypesPath {
			jobs = imp
		}
	}
	require.NotNil(t, jobs, "premise: the checked package imports x/jobs/types")
	obj := jobs.Scope().Lookup("Job")
	require.NotNil(t, obj, "premise: x/jobs/types declares Job")
	st, ok := obj.Type().Underlying().(*types.Struct)
	require.True(t, ok, "premise: Job is a struct")
	for i := 0; i < st.NumFields(); i++ {
		if st.Field(i).Name() == "Fee" {
			return st.Field(i)
		}
	}
	t.Fatal("premise: Job has a Fee field")
	return nil
}

// fwFeeWrites lists every write of the field `fee` in `files`, type-checked into `info`.
func fwFeeWrites(fset *token.FileSet, files []*ast.File, info *types.Info, fee *types.Var) []fwWrite {
	var writes []fwWrite
	isJobFee := func(e ast.Expr) bool {
		for {
			p, ok := e.(*ast.ParenExpr)
			if !ok {
				break
			}
			e = p.X
		}
		sel, ok := e.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		s, ok := info.Selections[sel]
		return ok && s.Kind() == types.FieldVal && s.Obj() == fee
	}
	for _, f := range files {
		for _, decl := range f.Decls {
			fn := "<package scope>"
			if fd, ok := decl.(*ast.FuncDecl); ok {
				fn = fd.Name.Name
				if fd.Recv != nil && len(fd.Recv.List) == 1 {
					recv := fd.Recv.List[0].Type
					if star, ok := recv.(*ast.StarExpr); ok {
						recv = star.X
					}
					if id, ok := recv.(*ast.Ident); ok {
						fn = id.Name + "." + fn
					}
				}
			}
			add := func(n ast.Node, kind string) {
				p := fset.Position(n.Pos())
				writes = append(writes, fwWrite{file: filepath.Base(p.Filename), line: p.Line, fn: fn, kind: kind})
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.AssignStmt:
					for _, lhs := range n.Lhs {
						if isJobFee(lhs) {
							add(lhs, "assign")
						}
					}
				case *ast.IncDecStmt:
					if isJobFee(n.X) {
						add(n.X, "incdec")
					}
				case *ast.UnaryExpr:
					if n.Op == token.AND && isJobFee(n.X) {
						add(n.X, "address")
					}
				case *ast.CompositeLit:
					// A literal of any type whose underlying struct holds the field: the job, an alias of
					// it, or a type defined on it. A keyed element names the field object it sets (the
					// type checker records it as a use of the key); a positional one sets field i.
					tv, ok := info.Types[n]
					if !ok {
						return true
					}
					st, ok := tv.Type.Underlying().(*types.Struct)
					if !ok {
						return true
					}
					for i, elt := range n.Elts {
						if kv, ok := elt.(*ast.KeyValueExpr); ok {
							if id, ok := kv.Key.(*ast.Ident); ok && info.Uses[id] == fee {
								add(kv, "literal")
							}
						} else if i < st.NumFields() && st.Field(i) == fee {
							add(elt, "literal")
						}
					}
				}
				return true
			})
		}
	}
	sort.Slice(writes, func(i, j int) bool {
		if writes[i].file != writes[j].file {
			return writes[i].file < writes[j].file
		}
		return writes[i].line < writes[j].line
	})
	return writes
}

// fwCheck type-checks `files` as the package `path` and returns what the guard reads: the type
// information and the object of the job's fee field.
func fwCheck(t *testing.T, fset *token.FileSet, path string, files []*ast.File) (*types.Info, *types.Var) {
	t.Helper()
	info := &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
	}
	conf := types.Config{Importer: fwImporter(t, fset)}
	pkg, err := conf.Check(path, fset, files, info)
	require.NoError(t, err, "the source must type-check, or the guard would see nothing")
	return info, fwJobFeeField(t, pkg)
}

// Rule: outside OpenJob, no code of the keeper writes the fee of a job.
func TestJobFeeIsWrittenOnlyByOpenJob(t *testing.T) {
	fset := token.NewFileSet()
	var files []*ast.File
	// The files the compiler builds for this platform, test files excluded.
	for _, name := range strings.Fields(fwGoList(t, "-f", `{{join .GoFiles " "}}`, ".")) {
		f, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err)
		files = append(files, f)
	}
	require.NotEmpty(t, files)
	info, fee := fwCheck(t, fset, fwKeeperPath, files)
	writes := fwFeeWrites(fset, files, info, fee)

	var allowed, refused []string
	for _, w := range writes {
		if w.fn == fwAllowed {
			allowed = append(allowed, w.String())
		} else {
			refused = append(refused, w.String())
		}
	}
	// A guard that saw nothing would pass for the wrong reason: the open's own write must be found.
	require.NotEmpty(t, allowed, "premise: the guard finds the write OpenJob makes when it creates the job")
	require.Empty(t, refused, "a job's fee is written outside OpenJob: every later path shares out a different amount than the escrow")
	t.Logf("job fee writes: allowed %v", allowed)
}

// Rule: the guard sees a job's fee through every form of write, and nothing else named Fee.
func TestJobFeeGuardSeesOnlyAJobsFee(t *testing.T) {
	const src = `package probe

import "` + fwJobsTypesPath + `"

type other struct{ Fee uint64 }

type keeperLike struct{ HeldFee map[string]uint64 }

// Types that carry a field named Fee without being a job: a message under another name, a message
// embedded, another struct embedded, and a struct shaped like a job but declared on its own.
type msgDefined types.MsgOpenJob
type msgEmbed struct{ types.MsgOpenJob }
type otherEmbed struct{ other }
type lookalike struct {
	JobId string
	Fee   uint64
}

func notJobFees(m *types.MsgOpenJob, s *types.MsgSettlePay, k keeperLike, o other) {
	m.Fee = 1
	m.Fee += 1
	k.HeldFee["j"] = 2
	o.Fee = 3
	o.Fee++
	_ = &m.Fee
	_ = types.MsgOpenJob{Fee: 4}
	_ = s
	md := (*msgDefined)(m)
	md.Fee = 5
	var me msgEmbed
	me.Fee++
	var oe otherEmbed
	oe.Fee = 6
	_ = msgDefined{Fee: 7}
	_ = lookalike{JobId: "x", Fee: 8}
	_ = lookalike{"x", 9}
}

func jobFees(j *types.Job, jobs []types.Job, v types.Job) {
	j.Fee = 1
	jobs[0].Fee -= 1
	v.Fee++
	(*j).Fee = 2
	p := &j.Fee
	*p = 3
	_ = types.Job{JobId: "x", Fee: 4}
	_ = []types.Job{{Fee: 5}}
}

// The same field reached through a type built on the job: the field promoted from an embedded job
// (by value or by pointer), and a defined type, or a type defined on that one, whose underlying struct
// is the job's own.
type jobEmbed struct{ types.Job }
type jobEmbedPtr struct{ *types.Job }
type jobDefined types.Job
type jobDefinedTwice jobDefined
type jobAlias = types.Job

func derivedJobFees(w jobEmbed, wp jobEmbedPtr, j types.Job) {
	w.Fee = 6
	wp.Fee++
	d := (*jobDefined)(&j)
	d.Fee = 7
	dd := jobDefinedTwice(j)
	dd.Fee += 8
	_ = &w.Job.Fee
	_ = jobDefined{Fee: 9}
	_ = jobAlias{Fee: 10}
	_ = jobEmbed{Job: types.Job{Fee: 11}}
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "probe.go", src, 0)
	require.NoError(t, err)
	info, fee := fwCheck(t, fset, "probe", []*ast.File{f})
	writes := fwFeeWrites(fset, []*ast.File{f}, info, fee)
	got := map[string][]string{}
	for _, w := range writes {
		require.NotEqual(t, "notJobFees", w.fn, "a write outside jobFees is not a job's fee: %s", w)
		got[w.fn] = append(got[w.fn], w.kind)
	}
	require.Equal(t, []string{"assign", "assign", "incdec", "assign", "address", "literal", "literal"}, got["jobFees"],
		"each write of a job's fee, once, in source order")
	require.Equal(t, []string{"assign", "incdec", "assign", "assign", "address", "literal", "literal", "literal"}, got["derivedJobFees"],
		"each write of a job's fee through an embedded job or a defined type, once, in source order")
}
