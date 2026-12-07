// Package lint holds source checks that keep shipped bugs from growing back.
package lint

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
)

// Hit is one discarded rows.Scan. The error text names the fix: check the
// error and skip the row, and COALESCE nullable text so a NULL does not blank
// every later column. That is the captureAttempts failure fixed in 4bff235.
type Hit struct {
	File string
	Line int
	Col  int
}

func (h Hit) String() string {
	return fmt.Sprintf("%s:%d:%d: discarded rows.Scan error; check the error and skip the row, and COALESCE nullable text columns (captureAttempts, 4bff235)", h.File, h.Line, h.Col)
}

// DiscardedRowScans parses src and reports rows.Scan calls whose error is
// assigned to _ or ignored as a statement. A result passed to a check, or
// compared in an if, is not a hit.
func DiscardedRowScans(filename string, src []byte) ([]Hit, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, err
	}
	var hits []Hit
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			if n.Tok == token.ASSIGN && len(n.Lhs) == 1 && len(n.Rhs) == 1 && isBlank(n.Lhs[0]) && isRowsScan(n.Rhs[0]) {
				hits = append(hits, hitAt(fset, filename, n.Pos()))
			}
		case *ast.ExprStmt:
			if isRowsScan(n.X) {
				hits = append(hits, hitAt(fset, filename, n.Pos()))
			}
		}
		return true
	})
	return hits, nil
}

func hitAt(fset *token.FileSet, filename string, pos token.Pos) Hit {
	p := fset.Position(pos)
	return Hit{File: filename, Line: p.Line, Col: p.Column}
}

func isBlank(expr ast.Expr) bool {
	id, ok := expr.(*ast.Ident)
	return ok && id.Name == "_"
}

func isRowsScan(expr ast.Expr) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Scan" {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == "rows"
}
