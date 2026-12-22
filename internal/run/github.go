package run

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// PrintGitHub writes a workflow command per line of code with undetected
// mutants, which GitHub Actions shows as an annotation in the pull request.
// With a baseline, only the new ones are annotated.
func (rep *Report) PrintGitHub(w io.Writer) {
	outcomes := rep.undetected()
	if rep.Baseline != nil {
		outcomes = rep.Baseline.New
	}
	type line struct {
		file string
		line int
	}
	var order []line
	messages := map[line][]string{}
	for _, o := range outcomes {
		l := line{o.File, o.Line}
		if messages[l] == nil {
			order = append(order, l)
		}
		what := "survived"
		switch o.Status {
		case NotCovered:
			what = "not covered"
		case Error:
			what = "not run"
		}
		messages[l] = append(messages[l], fmt.Sprintf("%s %s: %s", o.Op, what, change(o)))
	}
	for _, l := range order {
		fmt.Fprintf(w, "::warning file=%s,line=%d,title=%s::%s\n", githubProperty.Replace(rep.repoPath(l.file)), l.line,
			"mutonce%3A no test detects this change", githubData.Replace(strings.Join(messages[l], "\n")))
	}
}

var (
	githubData     = strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")
	githubProperty = strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A", ":", "%3A", ",", "%2C")
)

// repoPath is the path relative to the checkout, as annotations need it: the
// module may lie in a subdirectory of the repository.
func (rep *Report) repoPath(file string) string {
	root := os.Getenv("GITHUB_WORKSPACE")
	if root == "" {
		root = rep.Dir
	}
	resolve := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return p
	}
	if rel, err := filepath.Rel(resolve(root), resolve(file)); err == nil {
		file = rel
	}
	return filepath.ToSlash(file)
}
