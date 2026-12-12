package safego

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// guardedTrees are the directories, relative to the repository root, in which every goroutine is
// started with safego.Go (connectivity v2, 3.5.1, SR-14). A tree that does not exist yet
// (internal/hubpool and internal/peerlink before D2 and D3) is skipped; once it exists it is held to
// the rule.
var guardedTrees = []string{
	"internal/node",
	"internal/daemon",
	"internal/hubpool",
	"internal/peerlink",
	"module",
}

// TestNoBareGoStatement fails for every go statement in a non-test Go file of the guarded trees,
// whatever its build tags: a goroutine started without safego takes the whole node down with a
// panic, every identity with it.
func TestNoBareGoStatement(t *testing.T) {
	root := repoRoot(t)
	checked := 0
	for _, tree := range guardedTrees {
		dir := filepath.Join(root, filepath.FromSlash(tree))
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		bad, n := bareGoStatements(t, dir)
		checked += n
		for _, b := range bad {
			rel, _ := filepath.Rel(root, b)
			t.Errorf("%s: bare go statement; start the goroutine with safego.Go so that a panic stops only its identity", filepath.ToSlash(rel))
		}
	}
	if checked < 50 {
		t.Fatalf("checked only %d files; the guarded trees were not found under %s", checked, root)
	}
}

// The checker itself finds a go statement in every form, and none in a file without one.
func TestBareGoCheckerFindsEveryForm(t *testing.T) {
	dir := t.TempDir()
	write := func(name, src string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("a.go", "package p\nfunc f() { go func() {}() }\n")
	write("b.go", "//go:build windows\n\npackage p\nfunc g(h func()) { if true { go h() } }\n")
	write("c.go", "package p\nfunc k() { var gone = 1; _ = gone }\n")
	write("d_test.go", "package p\nfunc t() { go func() {}() }\n")
	bad, n := bareGoStatements(t, dir)
	if n != 3 || len(bad) != 2 {
		t.Fatalf("checked %d files, found %v; want 3 files and a.go, b.go", n, bad)
	}
}

func bareGoStatements(t *testing.T, dir string) (bad []string, files int) {
	t.Helper()
	fset := token.NewFileSet()
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == "testdata" || (strings.HasPrefix(n, ".") && p != dir) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files++
		ast.Inspect(f, func(n ast.Node) bool {
			if g, ok := n.(*ast.GoStmt); ok {
				bad = append(bad, p+":"+itoa(fset.Position(g.Pos()).Line))
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return bad, files
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

// repoRoot is the directory holding go.mod, found upward from this package.
func repoRoot(t *testing.T) string {
	t.Helper()
	d, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d
		}
		parent := filepath.Dir(d)
		if parent == d {
			t.Fatal("go.mod not found above the test's directory")
		}
		d = parent
	}
}
