//go:build !integration

package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewClientFromConfigCallSitesPassHTTPDebugWriter(t *testing.T) {
	t.Parallel()

	root := filepath.Join("..", "..")
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if entry.Name() == "vendor" || entry.Name() == "testdata" {
					return fs.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}

			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if strings.HasPrefix(rel, "internal/api/") || strings.HasPrefix(rel, "internal/cmdutils/") {
				return nil
			}

			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok || !isNewClientFromConfigCall(call) || passesHTTPDebugWriter(call) {
					return true
				}
				t.Errorf("%s: NewClientFromConfig call outside internal/api and internal/cmdutils must pass WithHTTPDebugWriter", fset.Position(call.Pos()))
				return true
			})
			return nil
		})
		require.NoError(t, err)
	}
}

func isNewClientFromConfigCall(call *ast.CallExpr) bool {
	selector, ok := call.Fun.(*ast.SelectorExpr)
	return ok && selector.Sel.Name == "NewClientFromConfig"
}

func passesHTTPDebugWriter(call *ast.CallExpr) bool {
	for _, arg := range call.Args {
		found := false
		ast.Inspect(arg, func(node ast.Node) bool {
			selector, ok := node.(*ast.SelectorExpr)
			if ok && selector.Sel.Name == "WithHTTPDebugWriter" {
				found = true
				return false
			}
			return true
		})
		if found {
			return true
		}
	}
	return false
}
