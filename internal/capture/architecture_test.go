package capture

// Architecture ratchet.
//
// This test counts global config reads in capture, capture files that upload to
// the server, and os.Chdir calls, and fails when any count rises above its
// checked-in budget. It never fails because a count dropped; when you remove
// occurrences, lower the matching budget in the same change so the progress
// cannot be lost.

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const (
	// Non-comment lines reading config.GlobalConfig in internal/capture/*.go (non-test files).
	budgetCaptureConfigReads = 46
	// Files in internal/capture/ (non-test, excluding post.go) that call an upload helper.
	budgetCaptureUploadFiles = 31
	// os.Chdir references in non-test Go files under internal/ and cmd/.
	budgetChdirCalls = 4
)

const (
	configImportPath = "yc-agent/internal/config"
	uploadHelperFile = "post.go"
)

// violation is one offending source location.
type violation struct {
	pos  string // repo-relative file:line
	text string // trimmed source line
}

func TestArchitectureRatchet(t *testing.T) {
	captureDir := captureSourceDir(t)
	repoRoot := filepath.Join(captureDir, "..", "..")

	captureFiles := goFiles(t, captureDir, false)

	t.Run("config.GlobalConfig reads in internal/capture", func(t *testing.T) {
		var found []violation
		for _, path := range captureFiles {
			found = append(found, configReads(t, repoRoot, path)...)
		}
		checkBudget(t, "config.GlobalConfig reads in internal/capture", found, budgetCaptureConfigReads)
	})

	t.Run("upload helper callers in internal/capture", func(t *testing.T) {
		helpers := uploadHelpers(t, filepath.Join(captureDir, uploadHelperFile))
		if len(helpers) == 0 {
			t.Fatalf("found no upload helpers in %s; the ratchet's helper detection is broken", uploadHelperFile)
		}
		var found []violation
		for _, path := range captureFiles {
			if filepath.Base(path) == uploadHelperFile {
				continue
			}
			calls := uploadCalls(t, repoRoot, path, helpers)
			if len(calls) == 0 {
				continue
			}
			// One violation per file; show its first call site.
			v := calls[0]
			v.text = fmt.Sprintf("%d call(s), first: %s", len(calls), v.text)
			found = append(found, v)
		}
		checkBudget(t, "files in internal/capture calling upload helpers", found, budgetCaptureUploadFiles)
	})

	t.Run("os.Chdir in internal and cmd", func(t *testing.T) {
		var found []violation
		for _, dir := range []string{"internal", "cmd"} {
			for _, path := range goFiles(t, filepath.Join(repoRoot, dir), true) {
				found = append(found, chdirCalls(t, repoRoot, path)...)
			}
		}
		checkBudget(t, "non-test os.Chdir calls in internal/ and cmd/", found, budgetChdirCalls)
	})
}

// checkBudget fails when the count exceeds the budget and lists every offender.
func checkBudget(t *testing.T, what string, found []violation, budget int) {
	t.Helper()
	sort.Slice(found, func(i, j int) bool { return found[i].pos < found[j].pos })
	switch {
	case len(found) > budget:
		var b strings.Builder
		for _, v := range found {
			fmt.Fprintf(&b, "\n\t%s: %s", v.pos, v.text)
		}
		t.Errorf("%s: %d, budget %d. Don't add more; "+
			"pass the dependency in through the task struct or move the code to the Agent instead. "+
			"All occurrences:%s", what, len(found), budget, b.String())
	case len(found) < budget:
		t.Logf("%s: %d, budget %d. Lower the budget in architecture_test.go to %d to lock in the progress.",
			what, len(found), budget, len(found))
	}
}

// captureSourceDir returns the directory of this source file. The capture test
// binary chdirs into testdata/ (heap_test.go init), so the cwd can't be used.
func captureSourceDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Dir(file)
}

// goFiles lists non-test .go files in dir; with recursive it walks subdirectories,
// skipping testdata and hidden directories.
func goFiles(t *testing.T, dir string, recursive bool) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == dir {
				return nil
			}
			name := d.Name()
			if !recursive || name == "testdata" || strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking %s: %v", dir, err)
	}
	if len(files) == 0 {
		t.Fatalf("no Go files found under %s; the ratchet's path resolution is broken", dir)
	}
	return files
}

type parsedFile struct {
	fset  *token.FileSet
	file  *ast.File
	lines []string
	rel   string
}

func parseFile(t *testing.T, repoRoot, path string) parsedFile {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return parseSource(t, repoRoot, path, src)
}

func parseSource(t *testing.T, repoRoot, path string, src []byte) parsedFile {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parsing %s: %v", path, err)
	}
	rel, err := filepath.Rel(repoRoot, path)
	if err != nil {
		rel = path
	}
	return parsedFile{fset: fset, file: f, lines: strings.Split(string(src), "\n"), rel: filepath.ToSlash(rel)}
}

func (p parsedFile) violationAt(pos token.Pos) violation {
	line := p.fset.Position(pos).Line
	text := ""
	if line-1 < len(p.lines) {
		text = strings.TrimSpace(p.lines[line-1])
	}
	return violation{pos: fmt.Sprintf("%s:%d", p.rel, line), text: text}
}

// importName returns the local name under which the file imports importPath,
// or "" if it doesn't import it (or only imports it as _ or .).
func (p parsedFile) importName(importPath string) string {
	for _, imp := range p.file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil || path != importPath {
			continue
		}
		if imp.Name != nil {
			if imp.Name.Name == "_" || imp.Name.Name == "." {
				return ""
			}
			return imp.Name.Name
		}
		return importPath[strings.LastIndex(importPath, "/")+1:]
	}
	return ""
}

// selectorLines returns one violation per source line that references pkg.name.
func (p parsedFile) selectorLines(pkg, name string) []violation {
	if pkg == "" {
		return nil
	}
	seen := map[int]bool{}
	var out []violation
	ast.Inspect(p.file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != name {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok && id.Name == pkg {
			line := p.fset.Position(sel.Pos()).Line
			if !seen[line] {
				seen[line] = true
				out = append(out, p.violationAt(sel.Pos()))
			}
		}
		return true
	})
	return out
}

func configReads(t *testing.T, repoRoot, path string) []violation {
	p := parseFile(t, repoRoot, path)
	return p.selectorLines(p.importName(configImportPath), "GlobalConfig")
}

func chdirCalls(t *testing.T, repoRoot, path string) []violation {
	p := parseFile(t, repoRoot, path)
	return p.selectorLines(p.importName("os"), "Chdir")
}

// uploadHelpers returns the names of the top-level upload functions defined in
// post.go: everything named Post*/post* plus GetData.
func uploadHelpers(t *testing.T, postFile string) map[string]bool {
	t.Helper()
	p := parseFile(t, filepath.Dir(postFile), postFile)
	helpers := map[string]bool{}
	for _, decl := range p.file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil {
			continue
		}
		name := fn.Name.Name
		if strings.HasPrefix(strings.ToLower(name), "post") || name == "GetData" {
			helpers[name] = true
		}
	}
	return helpers
}

// uploadCalls returns every call (or function-value reference) to an upload helper
// from a file in package capture, where the helpers are referenced unqualified.
func uploadCalls(t *testing.T, repoRoot, path string, helpers map[string]bool) []violation {
	p := parseFile(t, repoRoot, path)
	var out []violation
	ast.Inspect(p.file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncDecl:
			// Don't count a declaration's own name as a reference.
			if x.Body != nil {
				ast.Inspect(x.Body, func(n ast.Node) bool {
					if id, ok := n.(*ast.Ident); ok && helpers[id.Name] {
						out = append(out, p.violationAt(id.Pos()))
					}
					return true
				})
			}
			return false
		case *ast.Ident:
			if helpers[x.Name] {
				out = append(out, p.violationAt(x.Pos()))
			}
		}
		return true
	})
	return out
}

// TestArchitectureRatchetDetection checks the counters themselves, so a refactor
// of this file can't silently turn the ratchet into a no-op.
func TestArchitectureRatchetDetection(t *testing.T) {
	const src = `package capture

import (
	cfg "yc-agent/internal/config"
	"os"
)

// cfg.GlobalConfig in a comment is ignored, and so is os.Chdir.
var s = "cfg.GlobalConfig os.Chdir PostData("

func f() {
	a := cfg.GlobalConfig.ApiKey; b := cfg.GlobalConfig.Server
	_ = cfg.GlobalConfig.OnlyCapture
	os.Chdir("x")
	defer os.Chdir("y")
	PostData("", "dt", nil)
	g := GetData
	_, _, _ = a, b, g
}
`
	root := t.TempDir()
	path := filepath.Join(root, "fixture.go")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := len(configReads(t, root, path)); got != 2 {
		t.Errorf("configReads = %d, want 2 (two lines, comments and strings ignored)", got)
	}
	if got := len(chdirCalls(t, root, path)); got != 2 {
		t.Errorf("chdirCalls = %d, want 2", got)
	}
	helpers := map[string]bool{"PostData": true, "GetData": true}
	if got := len(uploadCalls(t, root, path, helpers)); got != 2 {
		t.Errorf("uploadCalls = %d, want 2 (a call and a function value)", got)
	}

	realHelpers := uploadHelpers(t, filepath.Join(captureSourceDir(t), uploadHelperFile))
	for _, name := range []string{"PostData", "PostCustomData", "PostReaderWithTimeout", "GetData"} {
		if !realHelpers[name] {
			t.Errorf("uploadHelpers missing %s", name)
		}
	}
	if realHelpers["GetOutboundIP"] || realHelpers["PositionZero"] {
		t.Errorf("uploadHelpers includes non-upload helpers: %v", realHelpers)
	}
}
