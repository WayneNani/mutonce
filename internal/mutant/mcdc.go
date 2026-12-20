package mutant

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"slices"
	"strings"
)

// MC/DC (modified condition/decision coverage) asks for every condition of a
// decision to be shown to affect the outcome on its own: two evaluations in
// which only that condition changes and the outcome changes with it.
//
// A decision is a boolean expression: every expression built with &&, || or
// !, every comparison, the condition of every if and for statement and every
// case of a switch. These are the places gobco counts. Its conditions are the
// operands that contain no &&, || or ! at the top; a case of a switch with a
// tag has the single condition tag == x, a case of a type switch one per
// type. For a single condition, MC/DC means that it was seen true and false.
//
// A decision with several conditions is wrapped in a closure that holds the
// vector of recorded values, and each condition in a probe that records its
// value:
//
//	func() bool { var _mov uint64; return _moD(id, (_moC(&_mov, 0, a) && _moC(&_mov, 1, b)), &_mov) }()
//
// A local vector per evaluation keeps recursion and goroutines apart. Go
// evaluates && and || with short circuit, so a condition that was not
// evaluated matches either value when looking for independence pairs (the
// usual "unique cause with short circuit" rule, as in LLVM and GCC).
//
// A single condition, possibly negated, needs no vector and no closure:
// _moB(id, neg, cond) records its value and returns it. Being a plain call
// in place, it also works for recover() != nil and for named bool types.

// maxConds is the number of conditions a vector can hold.
const maxConds = 32

// Cond is a condition of a decision.
type Cond struct {
	Text string `json:"text"`
	Line int    `json:"line"`
	Col  int    `json:"col"`
}

// Decision is a boolean expression instrumented for MC/DC.
type Decision struct {
	ID      int    `json:"id"`
	Pkg     string `json:"pkg"`
	File    string `json:"file"`
	Line    int    `json:"line"`
	Col     int    `json:"col"`
	EndLine int    `json:"endLine"`
	Func    string `json:"func,omitempty"`
	Expr    string `json:"expr"`
	Conds   []Cond `json:"conditions"`
	// Reason says why a decision is not measured; empty for measured ones.
	Reason string `json:"reason,omitempty"`
	tree   *condNode
}

// Reasons for leaving a decision out of the measurement.
const (
	SkipNamedBool  = "named bool type"
	SkipRecover    = "calls recover"
	SkipManyConds  = "more than 32 conditions"
	SkipTypeErrors = "probe does not compile"
)

// condNode is the logical structure of a decision. Op is token.LAND,
// token.LOR or token.NOT; a leaf (Op == token.ILLEGAL) is condition cond,
// or a constant with value val if cond < 0.
type condNode struct {
	op   token.Token
	cond int
	val  bool
	x, y *condNode
}

// condRef locates a condition: decision ID and position in the vector.
type condRef struct{ dec, k int }

// Vector is one recorded evaluation of a decision: which conditions were
// evaluated, their values and the outcome.
type Vector struct {
	Eval uint32
	Val  uint32
	Out  bool
}

// ParseVector parses the fields that _moRecordVec writes.
func ParseVector(v uint64, out bool) Vector {
	return Vector{Eval: uint32(v), Val: uint32(v >> 32), Out: out}
}

// isLogical reports whether e is a node of a decision's logical structure.
func isLogical(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.BinaryExpr:
		return e.Op == token.LAND || e.Op == token.LOR
	case *ast.UnaryExpr:
		return e.Op == token.NOT
	case *ast.ParenExpr:
		return isLogical(e.X)
	}
	return false
}

// isComparison reports whether e is ==, !=, <, <=, > or >=.
func isComparison(e ast.Expr) bool {
	be, ok := e.(*ast.BinaryExpr)
	return ok && be.Op.Precedence() == token.EQL.Precedence()
}

// singleProbe instruments a decision whose only condition is negated zero or
// more times and has no constant beside it, such as x < y or !ok: the
// condition is wrapped in _moB(id, neg, cond) and needs no vector.
type singleProbe struct {
	id, neg int
	conv    bool   // the condition has a named bool type: pass bool(cond)
	typ     string // the decision has a named bool type: convert back to it
}

// planDecision registers e as a decision if it is the outermost node of a
// logical expression or a comparison, or if control is set: e is the
// condition of an if or for statement or a case of a switch without tag.
// These are the places gobco counts as conditions. Nested logical nodes and
// the conditions are marked, so only the outermost node starts a decision;
// the conditions are visited later and may hold decisions of their own,
// e.g. f(a && b) || c. A decision that cannot be instrumented is registered
// with its reason, so the report can tell that it was not measured.
func (g *fileGen) planDecision(e ast.Expr, control bool) {
	if !g.mcdc || g.inDecision[e] {
		return
	}
	if _, paren := e.(*ast.ParenExpr); !control && (paren || !isLogical(e) && !isComparison(e)) {
		return // a parenthesised expression starts no decision; its content may
	}
	var leaves []ast.Expr
	var build func(e ast.Expr) *condNode
	build = func(e ast.Expr) *condNode {
		g.inDecision[e] = true
		switch n := e.(type) {
		case *ast.ParenExpr:
			return build(n.X)
		case *ast.UnaryExpr:
			if n.Op == token.NOT {
				return &condNode{op: token.NOT, x: build(n.X)}
			}
		case *ast.BinaryExpr:
			if n.Op == token.LAND || n.Op == token.LOR {
				return &condNode{op: n.Op, x: build(n.X), y: build(n.Y)}
			}
		}
		if v := g.info.Types[e].Value; v != nil {
			// A constant condition (a debug flag, say) can never change,
			// so it gets no probe.
			return &condNode{op: token.ILLEGAL, cond: -1, val: constant.BoolVal(v)}
		}
		leaves = append(leaves, e)
		return &condNode{op: token.ILLEGAL, cond: len(leaves) - 1}
	}
	tree := build(e)
	if len(leaves) == 0 {
		return // a constant decision, which cannot change
	}
	tv := g.info.Types[e]
	d := g.newDecision(e, g.snippet(e), tree)
	for _, l := range leaves {
		d.Conds = append(d.Conds, g.cond(l, g.snippet(l)))
	}
	neg, single := tree.negations()
	switch {
	case single:
		p := singleProbe{id: d.ID, neg: neg % 2, conv: !isPlainBool(g.info.TypeOf(leaves[0]))}
		if !isPlainBool(tv.Type) {
			var ok bool
			if p.typ, ok = g.spell(tv.Type); !ok {
				d.Reason = SkipNamedBool
			}
		}
		if d.Reason == "" {
			g.singles[leaves[0]] = p
			if p.typ != "" {
				g.singleRoots[e] = p
			}
		}
	case !isPlainBool(tv.Type):
		d.Reason = SkipNamedBool // the probe closure returns plain bool
	case len(leaves) > maxConds:
		d.Reason = SkipManyConds
	case g.callsRecover(e):
		d.Reason = SkipRecover
	default:
		for k, l := range leaves {
			g.conds[l] = condRef{d.ID, k}
		}
		g.roots[e] = d.ID
	}
	g.decisions = append(g.decisions, *d)
}

// negations reports whether t is a single condition below zero or more
// negations, and how many there are. The decision has a condition, so the
// leaf below the negations is that condition, not a constant.
func (t *condNode) negations() (int, bool) {
	switch t.op {
	case token.NOT:
		n, ok := t.x.negations()
		return n + 1, ok
	case token.ILLEGAL:
		return 0, true
	}
	return 0, false
}

// newDecision starts a decision at node at with the given text. Its ID
// follows the source order of the statements and expressions that start
// decisions, which keeps it stable across rounds.
func (g *fileGen) newDecision(at ast.Node, text string, tree *condNode) *Decision {
	id := *g.nextDec
	*g.nextDec++
	pos, end := g.fset.Position(at.Pos()), g.fset.Position(at.End())
	return &Decision{
		ID: id, Pkg: g.pkg.PkgPath, File: pos.Filename, Line: pos.Line, Col: pos.Column, EndLine: end.Line,
		Func: g.currentFunc(), Expr: text, tree: tree,
	}
}

func (g *fileGen) cond(at ast.Node, text string) Cond {
	p := g.fset.Position(at.Pos())
	return Cond{Text: text, Line: p.Line, Col: p.Column}
}

// planSwitch registers the cases of a switch statement. Without a tag, every
// case expression is a decision of its own. With a tag, every case
// expression x is a decision with the single condition tag == x; the switch
// is rewritten to compare a copy of the tag in each case (see tagSwitch).
func (g *fileGen) planSwitch(s *ast.SwitchStmt) {
	if !g.mcdc {
		return
	}
	if s.Tag == nil {
		for _, c := range s.Body.List {
			for _, e := range c.(*ast.CaseClause).List {
				g.planDecision(e, true)
			}
		}
		return
	}
	tag := g.info.Types[s.Tag]
	for _, c := range s.Body.List {
		for _, e := range c.(*ast.CaseClause).List {
			if tag.Value != nil && g.info.Types[e].Value != nil {
				continue // both constant: the case can never change
			}
			text := short(g.text(s.Tag), 40) + " == " + short(g.text(e), 40)
			d := g.newDecision(e, text, &condNode{op: token.ILLEGAL})
			d.Conds = []Cond{g.cond(e, text)}
			g.cases[e] = caseRef{d.ID, s}
			g.decisions = append(g.decisions, *d)
		}
	}
}

// typeSwitchAssert returns the x.(type) of a type switch.
func typeSwitchAssert(s *ast.TypeSwitchStmt) *ast.TypeAssertExpr {
	if a, ok := s.Assign.(*ast.AssignStmt); ok {
		return a.Rhs[0].(*ast.TypeAssertExpr)
	}
	return s.Assign.(*ast.ExprStmt).X.(*ast.TypeAssertExpr)
}

// caseRef locates the decision of a case of a switch with tag.
type caseRef struct {
	dec int
	sw  *ast.SwitchStmt
}

// planTypeSwitch registers every type of every case of a type switch as a
// decision with the single condition "x.(type) == T". A case clause cannot
// hold a probe, so the clause bodies record which types were tested and
// with which result (see typeSwitchProbes).
func (g *fileGen) planTypeSwitch(s *ast.TypeSwitchStmt) {
	if !g.mcdc {
		return
	}
	x := typeSwitchAssert(s).X
	var ids [][]int
	for _, c := range s.Body.List {
		var clause []int
		for _, typ := range c.(*ast.CaseClause).List {
			text := short(g.text(x), 40) + ".(type) == " + short(g.text(typ), 40)
			d := g.newDecision(typ, text, &condNode{op: token.ILLEGAL})
			d.Conds = []Cond{g.cond(typ, text)}
			clause = append(clause, d.ID)
			g.decisions = append(g.decisions, *d)
		}
		ids = append(ids, clause)
	}
	g.typeCases[s] = ids
}

// callsRecover reports whether e calls recover, which stops working once it
// is no longer called directly by the deferred function.
func (g *fileGen) callsRecover(e ast.Expr) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && g.isBuiltin(call.Fun, "recover") {
			found = true
		}
		return !found
	})
	return found
}

// condProbe wraps a condition: _moC(&_mov, k, cond).
func condProbe(e ast.Expr, k int) ast.Expr {
	return &ast.CallExpr{Fun: ast.NewIdent("_moC"), Args: []ast.Expr{
		&ast.UnaryExpr{Op: token.AND, X: ast.NewIdent("_mov")}, intLit(k), e,
	}}
}

// decisionProbe wraps a decision in a closure holding its vector.
func decisionProbe(e ast.Expr, id int) ast.Expr {
	vec := ast.NewIdent("_mov")
	return &ast.CallExpr{Fun: &ast.FuncLit{
		Type: &ast.FuncType{
			Params:  &ast.FieldList{},
			Results: &ast.FieldList{List: []*ast.Field{{Type: ast.NewIdent("bool")}}},
		},
		Body: &ast.BlockStmt{List: []ast.Stmt{
			&ast.DeclStmt{Decl: &ast.GenDecl{Tok: token.VAR, Specs: []ast.Spec{
				&ast.ValueSpec{Names: []*ast.Ident{vec}, Type: ast.NewIdent("uint64")},
			}}},
			// The vector is passed by pointer: Go does not order reading a
			// plain variable argument against the calls in e.
			&ast.ReturnStmt{Results: []ast.Expr{&ast.CallExpr{Fun: ast.NewIdent("_moD"), Args: []ast.Expr{
				intLit(id), paren(e), &ast.UnaryExpr{Op: token.AND, X: ast.NewIdent("_mov")},
			}}}},
		}},
	}}
}

// singleCall is the probe of a single condition: _moB(id, neg, cond).
func singleCall(id, neg int, cond ast.Expr) ast.Expr {
	return &ast.CallExpr{Fun: ast.NewIdent("_moB"), Args: []ast.Expr{intLit(id), intLit(neg), cond}}
}

func convert(typ string, e ast.Expr) ast.Expr {
	return &ast.CallExpr{Fun: ast.NewIdent(typ), Args: []ast.Expr{e}}
}

// tagSwitch turns `switch init; tag { case x: … }` into
//
//	switch init; { default: switch _mot := tag; { case _moB(id, 0, _mot == (x)): … } }
//
// The tag is still evaluated once and the cases in order; the comparisons are
// those the switch makes (the Go spec defines a case by x == tag). The outer
// switch keeps the scope of init and any label, so break and break L behave
// as before; without init, the inner switch alone suffices. The cases were
// rewritten already.
func tagSwitch(s *ast.SwitchStmt) ast.Stmt {
	def := &ast.AssignStmt{Lhs: []ast.Expr{ast.NewIdent("_mot")}, Tok: token.DEFINE, Rhs: []ast.Expr{s.Tag}}
	s.Tag = nil
	if s.Init == nil {
		s.Init = def
		return s
	}
	inner := &ast.SwitchStmt{Init: def, Body: s.Body}
	s.Body = &ast.BlockStmt{List: []ast.Stmt{&ast.CaseClause{Body: []ast.Stmt{inner}}}}
	return s
}

// typeSwitchProbes records the type tests of a type switch at the start of
// each clause: the types of the clauses before it were tested false; a
// clause with one type tested it true; in a clause with several types, the
// tests are repeated on the value, in order, to find the one that matched.
// A switch without default gets an empty one, so that a value matching no
// case is recorded too. It reports whether it changed anything.
func (g *fileGen) typeSwitchProbes(s *ast.TypeSwitchStmt, dropped map[int]bool) bool {
	ids := g.typeCases[s]
	measured := func(list []int) bool {
		return slices.ContainsFunc(list, func(id int) bool { return !dropped[id] })
	}
	if !measured(slices.Concat(ids...)) {
		return false
	}
	record := func(stmts []ast.Stmt, list []int, val int) []ast.Stmt {
		for _, id := range list {
			if !dropped[id] {
				stmts = append(stmts, &ast.ExprStmt{X: &ast.CallExpr{Fun: ast.NewIdent("_moR"), Args: []ast.Expr{intLit(id), intLit(val)}}})
			}
		}
		return stmts
	}
	// x names the value in the clauses: the variable the switch binds, or
	// _mot, bound only if a clause with several types needs it.
	x := "_mot"
	bound, isBound := s.Assign.(*ast.AssignStmt)
	if isBound {
		x = bound.Lhs[0].(*ast.Ident).Name
	}
	needX := false
	var before []int // the types tested before the current clause
	var def *ast.CaseClause
	for i, c := range s.Body.List {
		cc := c.(*ast.CaseClause)
		if cc.List == nil {
			def = cc
			continue
		}
		probes := record(nil, before, 0)
		switch clause := ids[i]; {
		case len(clause) == 1:
			probes = record(probes, clause, 1)
		case measured(clause):
			needX = true
			var chain ast.Expr
			for j, typ := range cc.List {
				test := g.typeTest(x, typ)
				if !dropped[clause[j]] {
					test = singleCall(clause[j], 0, test)
				}
				if chain == nil {
					chain = test
				} else {
					chain = &ast.BinaryExpr{X: chain, Op: token.LOR, Y: test}
				}
			}
			probes = append(probes, &ast.AssignStmt{Lhs: []ast.Expr{ast.NewIdent("_")}, Tok: token.ASSIGN, Rhs: []ast.Expr{chain}})
		}
		before = append(before, ids[i]...)
		cc.Body = append(probes, cc.Body...)
	}
	if def == nil {
		def = &ast.CaseClause{}
		s.Body.List = append(s.Body.List, def)
	}
	def.Body = append(record(nil, before, 0), def.Body...)
	if needX && !isBound {
		s.Assign = &ast.AssignStmt{Lhs: []ast.Expr{ast.NewIdent(x)}, Tok: token.DEFINE, Rhs: []ast.Expr{typeSwitchAssert(s)}}
	}
	return true
}

// typeTest is x == nil for the nil case and otherwise
// func() bool { _, ok := x.(T); return ok }().
func (g *fileGen) typeTest(x string, typ ast.Expr) ast.Expr {
	if g.info.Types[typ].IsNil() {
		return &ast.BinaryExpr{X: ast.NewIdent(x), Op: token.EQL, Y: ast.NewIdent("nil")}
	}
	ok := ast.NewIdent("_mok")
	return &ast.CallExpr{Fun: &ast.FuncLit{
		Type: &ast.FuncType{
			Params:  &ast.FieldList{},
			Results: &ast.FieldList{List: []*ast.Field{{Type: ast.NewIdent("bool")}}},
		},
		Body: &ast.BlockStmt{List: []ast.Stmt{
			&ast.AssignStmt{
				Lhs: []ast.Expr{ast.NewIdent("_"), ok}, Tok: token.DEFINE,
				Rhs: []ast.Expr{&ast.TypeAssertExpr{X: ast.NewIdent(x), Type: g.copyExpr(typ)}},
			},
			&ast.ReturnStmt{Results: []ast.Expr{ast.NewIdent("_mok")}},
		}},
	}}
}

// CondResult is the MC/DC verdict for one condition.
type CondResult struct {
	Cond
	SeenTrue  bool `json:"seenTrue"`
	SeenFalse bool `json:"seenFalse"`
	// Covered: an independence pair was observed.
	Covered bool `json:"covered"`
	// Suggestion describes the evaluation that would complete a pair.
	Suggestion string `json:"suggestion,omitempty"`
}

// DecisionResult is the MC/DC verdict for one decision.
type DecisionResult struct {
	Decision
	Vectors    int          `json:"vectors"` // distinct evaluations observed
	Covered    int          `json:"covered"` // conditions with an independence pair
	Conditions []CondResult `json:"conditionResults"`
}

// Analyze computes MC/DC for a decision from the vectors of all tests.
func Analyze(d Decision, vectors []Vector) DecisionResult {
	res := DecisionResult{Decision: d, Vectors: len(vectors)}
	n := len(d.Conds)
	var candidates []Vector
	if n <= 12 {
		candidates = feasible(d.tree, n)
	}
	for k := range n {
		bit := uint32(1) << k
		c := CondResult{Cond: d.Conds[k]}
		for _, v := range vectors {
			if v.Eval&bit != 0 {
				c.SeenTrue = c.SeenTrue || v.Val&bit != 0
				c.SeenFalse = c.SeenFalse || v.Val&bit == 0
			}
		}
	pairs:
		for i, a := range vectors {
			for _, b := range vectors[i+1:] {
				if isPair(k, a, b) {
					c.Covered = true
					break pairs
				}
			}
		}
		if c.Covered {
			res.Covered++
		} else {
			c.Suggestion = suggest(d, k, vectors, candidates)
		}
		res.Conditions = append(res.Conditions, c)
	}
	return res
}

// isPair reports whether a and b show condition k's independent effect: k
// was evaluated in both with different values, the outcomes differ, and
// every other condition evaluated in both has the same value.
func isPair(k int, a, b Vector) bool {
	bit := uint32(1) << k
	both := a.Eval & b.Eval
	return a.Out != b.Out && both&bit != 0 && (a.Val^b.Val)&both == bit
}

// feasible lists the distinct vectors that the decision can produce.
func feasible(t *condNode, n int) []Vector {
	seen := map[Vector]bool{}
	var out []Vector
	for assign := range uint32(1) << n {
		var v Vector
		v.Out = eval(t, assign, &v)
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func eval(t *condNode, assign uint32, v *Vector) bool {
	switch t.op {
	case token.LAND:
		return eval(t.x, assign, v) && eval(t.y, assign, v)
	case token.LOR:
		return eval(t.x, assign, v) || eval(t.y, assign, v)
	case token.NOT:
		return !eval(t.x, assign, v)
	}
	if t.cond < 0 {
		return t.val
	}
	bit := uint32(1) << t.cond
	v.Eval |= bit
	v.Val |= assign & bit
	return assign&bit != 0
}

// suggest proposes the missing evaluation: preferably one that forms a pair
// with an observed vector, otherwise a complete pair.
func suggest(d Decision, k int, observed, candidates []Vector) string {
	for _, o := range observed {
		for _, c := range candidates {
			if isPair(k, o, c) {
				return formatVector(d, c)
			}
		}
	}
	for i, a := range candidates {
		for _, b := range candidates[i+1:] {
			if isPair(k, a, b) {
				return formatVector(d, a) + " and " + formatVector(d, b)
			}
		}
	}
	return ""
}

func formatVector(d Decision, v Vector) string {
	var parts []string
	for k, c := range d.Conds {
		bit := uint32(1) << k
		if v.Eval&bit != 0 {
			parts = append(parts, fmt.Sprintf("%s = %t", short(c.Text, 40), v.Val&bit != 0))
		}
	}
	return strings.Join(parts, ", ") + fmt.Sprintf(" → %t", v.Out)
}

func short(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return string(r[:max-1]) + "…"
	}
	return s
}
