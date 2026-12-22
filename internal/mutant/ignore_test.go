package mutant

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// generateSource builds the schema of a module with the single file a.go.
func generateSource(t *testing.T, ops, src string) (*Result, error) {
	t.Helper()
	dir := t.TempDir()
	for name, data := range map[string]string{"go.mod": "module m\n\ngo 1.24\n", "a.go": src} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	set, err := ParseOps(ops)
	if err != nil {
		t.Fatal(err)
	}
	return Generate(dir, []string{"./..."}, Options{Ops: set, MCDC: true}, t.Logf)
}

func TestIgnore(t *testing.T) {
	res, err := generateSource(t, "all", `package m

func Trailing(a, b int) bool {
	if a > 1 { //mutonce:ignore same line
		return b > 2
	}
	return b > 3
}

func Above(a, b int) bool {
	//mutonce:ignore next line
	// with more text
	if a > 4 {
		return b > 5
	}
	return b > 6
}

// Whole is ignored.
//
//mutonce:ignore whole function
func Whole(a int) bool {
	return a > 7
}

//mutonce:ignored is another directive
func Other(a int) bool { return a > 8 }
`)
	if err != nil {
		t.Fatal(err)
	}
	kept, ignored := map[string]bool{}, map[string]string{}
	for _, m := range res.Mutants {
		kept[m.Original] = true
	}
	for _, m := range res.Ignored {
		ignored[m.Original] = m.Reason
	}
	for orig, reason := range map[string]string{
		"a > 1": "same line", "if a > 1 { //mutonce:ignore same line …": "same line", "b > 2": "", "b > 3": "", "func Trailing": "",
		"a > 4": "next line", "b > 5": "", "b > 6": "", "func Above": "",
		"a > 7": "whole function", "func Whole": "whole function",
		"a > 8": "", "func Other": "",
	} {
		if ignored[orig] != reason || kept[orig] != (reason == "") {
			t.Errorf("%s: ignored for %q, kept %t; want %q", orig, ignored[orig], kept[orig], reason)
		}
	}
	// Ignored mutants are not in the code, but MC/DC still measures all.
	if len(res.Decisions) != 8 {
		t.Errorf("%d decisions, want 8", len(res.Decisions))
	}
	guards := string(res.Overlay[res.Runtime["m"]])
	guards = guards[:strings.Index(guards, "// Code below generated")]
	if whole := guards[strings.Index(guards, "func Whole"):strings.Index(guards, "func Other")]; strings.Contains(whole, "_moIs") {
		t.Errorf("ignored mutants in the schema:\n%s", whole)
	}
}

func TestIgnoreNeedsReason(t *testing.T) {
	_, err := generateSource(t, "all", "package m\n\nfunc F(a int) bool {\n\treturn a > 1 //mutonce:ignore\n}\n")
	if err == nil || !strings.Contains(err.Error(), "a.go:4:15: //mutonce:ignore needs a reason") {
		t.Errorf("error %v", err)
	}
}
