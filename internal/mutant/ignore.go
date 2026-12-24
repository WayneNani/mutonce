package mutant

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/token"
)

// Ignored is a mutant left out by a //mutonce:ignore comment.
type Ignored struct {
	Mutant
	Reason string `json:"reason"`
}

// ignores maps the lines of a file on which mutants are left out to the
// reason. A directive at the end of a line applies to the mutants that start
// on this line; on a line of its own, to those of the line after the comment;
// in the doc comment of a function, to the whole function.
func ignores(fset *token.FileSet, file *ast.File, src []byte) (map[int]string, error) {
	docs := map[*ast.CommentGroup]*ast.FuncDecl{}
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Doc != nil {
			docs[fd.Doc] = fd
		}
	}
	line := func(p token.Pos) int { return fset.Position(p).Line }
	lines := map[int]string{}
	for _, g := range file.Comments {
		for _, c := range g.List {
			d, ok := ast.ParseDirective(c.Pos(), c.Text)
			if !ok || d.Tool != "mutonce" || d.Name != "ignore" {
				continue
			}
			if d.Args == "" {
				return nil, fmt.Errorf("%s: //mutonce:ignore needs a reason", fset.Position(c.Pos()))
			}
			from := line(g.End()) + 1
			to := from
			offset := fset.PositionFor(c.Pos(), false).Offset
			start := bytes.LastIndexByte(src[:offset], '\n') + 1
			if fd := docs[g]; fd != nil {
				from, to = line(fd.Pos()), line(fd.End())
			} else if len(bytes.TrimSpace(src[start:offset])) > 0 {
				from = line(c.Pos())
				to = from
			}
			for l := from; l <= to; l++ {
				lines[l] = d.Args
			}
		}
	}
	return lines, nil
}
