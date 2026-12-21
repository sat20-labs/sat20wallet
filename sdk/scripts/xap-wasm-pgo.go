//go:build ignore

// Generate a deterministic inlining hint, not a sampled CPU profile.
// Go 1.24's wasm target calls math/bits.Mul64 out of line (cost 82,
// budget 80). Give the hot calls in gnark-crypto equal weight. Use the
// module's own source positions so no machine paths or line tables are
// checked in. This does not replace any arithmetic or key validation.
package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/google/pprof/profile"
)

func main() {
	p := &profile.Profile{SampleType: []*profile.ValueType{{Type: "samples", Unit: "count"}}}
	location := func(fn *profile.Function, line int64) *profile.Location {
		loc := &profile.Location{ID: uint64(len(p.Location) + 1), Line: []profile.Line{{Function: fn, Line: line}}}
		p.Location = append(p.Location, loc)
		return loc
	}
	mul := &profile.Function{ID: 1, Name: "math/bits.Mul64"}
	p.Function = append(p.Function, mul)
	leaf := location(mul, 0)
	for _, field := range []string{"fp", "fr"} {
		pkg := "github.com/consensys/gnark-crypto/ecc/bn254/" + field
		dir, err := exec.Command("go", "list", "-mod=readonly", "-f", "{{.Dir}}", pkg).Output()
		if err != nil {
			log.Fatal(err)
		}
		files := token.NewFileSet()
		path := filepath.Join(strings.TrimSpace(string(dir)), "element_purego.go")
		src, err := parser.ParseFile(files, path, nil, 0)
		if err != nil {
			log.Fatal(err)
		}
		line := func(n ast.Node) int64 { return int64(files.Position(n.Pos()).Line) }
		for _, decl := range src.Decls {
			f, ok := decl.(*ast.FuncDecl)
			if !ok || f.Recv == nil || f.Name.Name != "Mul" && f.Name.Name != "Square" {
				continue
			}
			fn := &profile.Function{ID: uint64(len(p.Function) + 1), Name: pkg + ".(*Element)." + f.Name.Name, StartLine: line(f)}
			p.Function = append(p.Function, fn)
			ast.Inspect(f.Body, func(n ast.Node) bool {
				s, ok := n.(*ast.SelectorExpr)
				if !ok || s.Sel.Name != "Mul64" {
					return true
				}
				if id, ok := s.X.(*ast.Ident); ok && id.Name == "bits" {
					p.Sample = append(p.Sample, &profile.Sample{Location: []*profile.Location{leaf, location(fn, line(s))}, Value: []int64{1}})
				}
				return true
			})
		}
	}
	if len(p.Sample) == 0 {
		log.Fatal("no gnark-crypto wasm multiplication sites")
	}
	if err := p.Write(os.Stdout); err != nil {
		log.Fatal(err)
	}
}
