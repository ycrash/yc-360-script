package ondemand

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

// Steps:
//  1. Parse every non-test Go file under internal/agent.
//  2. Find every place a capture.NodeHeapProfile task is constructed.
//  3. For each one, look at the if statements that enclose it.
//
// Expected output:
//   - The Memory Profile task is constructed exactly once, in ondemand.go
//     (which on-demand, onlyCapture and M3 incident FullCapture all go
//     through) - never in the M3 steady cycle or anywhere else.
//   - That construction sits in the "then" branch of
//     `if config.GlobalConfig.NodejsMemoryProfile`, so the capture - which
//     ends with a full garbage collection in the customer's process - cannot
//     run unless the customer passed -nodejsMemoryProfile.
func TestNodeMemoryProfileIsConstructedOnlyBehindItsFlag(t *testing.T) {
	agentDir := filepath.Join(agentModuleRoot(t), "internal", "agent")

	type site struct {
		file  string
		gated bool
	}
	var sites []site

	walkErr := filepath.WalkDir(agentDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, perr := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if perr != nil {
			return perr
		}

		// ast.Inspect calls the function with nil when it leaves a node, which
		// lets us keep the chain of enclosing nodes.
		var ancestors []ast.Node
		ast.Inspect(file, func(n ast.Node) bool {
			if n == nil {
				ancestors = ancestors[:len(ancestors)-1]
				return true
			}
			if cl, ok := n.(*ast.CompositeLit); ok && isCaptureType(cl.Type, "NodeHeapProfile") {
				sites = append(sites, site{file: filepath.Base(path), gated: inThenBranchOfMemoryProfileFlag(ancestors)})
			}
			ancestors = append(ancestors, n)
			return true
		})
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk %s: %v", agentDir, walkErr)
	}

	if len(sites) != 1 {
		t.Fatalf("capture.NodeHeapProfile is constructed %d time(s) under internal/agent (%v), want exactly 1", len(sites), sites)
	}
	if sites[0].file != "ondemand.go" {
		t.Errorf("capture.NodeHeapProfile is constructed in %s, want ondemand.go", sites[0].file)
	}
	if !sites[0].gated {
		t.Errorf("capture.NodeHeapProfile in %s is not inside `if config.GlobalConfig.NodejsMemoryProfile { ... }`", sites[0].file)
	}
}

func isCaptureType(expr ast.Expr, name string) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "capture"
}

// inThenBranchOfMemoryProfileFlag reports whether the innermost-to-outermost
// chain of enclosing nodes passes through the body (not the else branch) of an
// if statement whose condition is exactly config.GlobalConfig.NodejsMemoryProfile.
func inThenBranchOfMemoryProfileFlag(ancestors []ast.Node) bool {
	for i, node := range ancestors {
		ifStmt, ok := node.(*ast.IfStmt)
		if !ok || !isMemoryProfileFlag(ifStmt.Cond) {
			continue
		}
		if i+1 < len(ancestors) && ancestors[i+1] == ast.Node(ifStmt.Body) {
			return true
		}
	}
	return false
}

func isMemoryProfileFlag(cond ast.Expr) bool {
	field, ok := cond.(*ast.SelectorExpr)
	if !ok || field.Sel.Name != "NodejsMemoryProfile" {
		return false
	}
	global, ok := field.X.(*ast.SelectorExpr)
	if !ok || global.Sel.Name != "GlobalConfig" {
		return false
	}
	pkg, ok := global.X.(*ast.Ident)
	return ok && pkg.Name == "config"
}

func agentModuleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate go.mod above %s", dir)
		}
		dir = parent
	}
}
