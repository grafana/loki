package corpus

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var updateCorpus = flag.Bool("update-corpus", false, "rewrite LogQL corpus golden files from the current output")

// Section is a named block of text in a golden file.
type Section struct {
	// Name identifies the section within the file.
	Name string
	// Body is the section text. It may be empty and may end in a newline.
	Body string
}

var (
	// goldenHeader matches a section header line in a golden file.
	goldenHeader = regexp.MustCompile(`(?m)^== (.*) ==$`)
	// escapeLine matches body lines that would read as a header, with or
	// without leading spaces.
	escapeLine = regexp.MustCompile(`(?m)^( *== .* ==)$`)
	// unescapeLine matches body lines escaped by escapeLine.
	unescapeLine = regexp.MustCompile(`(?m)^ ( *== .* ==)$`)
)

// CheckGolden compares got with the golden file at path and fails t on any
// difference: a missing file, a section missing from the file, a section in
// the file that is not in got, or a differing body.
//
// A golden file holds, for each section, a line "== NAME ==", the body and a
// newline. A body line that looks like a header is indented by one space on
// write and de-indented on read.
//
// With -update-corpus, CheckGolden rewrites the file from got, dropping any
// sections not in got, and does not fail.
func CheckGolden(t testing.TB, path string, got []Section) {
	t.Helper()

	hint := "run: go test ./pkg/logql/syntax -run " + topLevelName(t.Name()) + " -update-corpus"

	seen := make(map[string]struct{}, len(got))
	for _, s := range got {
		if _, dup := seen[s.Name]; dup {
			t.Errorf("duplicate section %q in the generated output", s.Name)
			return
		}
		seen[s.Name] = struct{}{}
	}

	if *updateCorpus {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Errorf("create directory for %s: %v", path, err)
			return
		}
		if err := os.WriteFile(path, []byte(formatGolden(got)), 0o644); err != nil {
			t.Errorf("write %s: %v", path, err)
		}
		return
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			t.Errorf("golden file %s does not exist; %s", path, hint)
		} else {
			t.Errorf("read %s: %v", path, err)
		}
		return
	}
	want, err := parseGolden(string(data))
	if err != nil {
		t.Errorf("parse %s: %v; %s", path, err, hint)
		return
	}

	wantBy := make(map[string]string, len(want))
	for _, s := range want {
		wantBy[s.Name] = s.Body
	}
	gotBy := make(map[string]struct{}, len(got))

	var problems []string
	for _, s := range got {
		gotBy[s.Name] = struct{}{}
		body, ok := wantBy[s.Name]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("section %q is missing from %s", s.Name, path))
		case body != s.Body:
			problems = append(problems, fmt.Sprintf("section %q differs in %s\n--- golden\n%s\n--- got\n%s", s.Name, path, body, s.Body))
		}
	}
	for _, s := range want {
		if _, ok := gotBy[s.Name]; !ok {
			problems = append(problems, fmt.Sprintf("section %q in %s is stale", s.Name, path))
		}
	}
	if len(problems) == 0 && formatGolden(got) != string(data) {
		problems = append(problems, orderProblem(path, want, got))
	}
	if len(problems) > 0 {
		t.Errorf("%s\n%s", strings.Join(problems, "\n"), hint)
	}
}

// orderProblem describes why a golden file with the right sections still
// differs from the canonical output.
func orderProblem(path string, want, got []Section) string {
	for i := range got {
		if want[i].Name != got[i].Name {
			return fmt.Sprintf("section %q in %s is out of order: expected %q at position %d", want[i].Name, path, got[i].Name, i+1)
		}
	}
	return fmt.Sprintf("%s is not in canonical form (check blank lines)", path)
}

func topLevelName(name string) string {
	top, _, _ := strings.Cut(name, "/")
	return top
}

func formatGolden(sections []Section) string {
	var b strings.Builder
	for _, s := range sections {
		b.WriteString("== " + s.Name + " ==\n")
		b.WriteString(escapeLine.ReplaceAllString(s.Body, " $1"))
		b.WriteString("\n")
	}
	return b.String()
}

func parseGolden(text string) ([]Section, error) {
	locs := goldenHeader.FindAllStringSubmatchIndex(text, -1)
	if len(locs) == 0 {
		if strings.TrimSpace(text) != "" {
			return nil, errors.New("no section headers found")
		}
		return nil, nil
	}
	if strings.TrimSpace(text[:locs[0][0]]) != "" {
		return nil, errors.New("content before the first section header")
	}
	sections := make([]Section, 0, len(locs))
	for i, loc := range locs {
		start := loc[1] + 1 // skip the newline after the header
		end := len(text)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		if start > end {
			start = end
		}
		raw := text[start:end]
		body, ok := strings.CutSuffix(raw, "\n")
		if !ok {
			return nil, fmt.Errorf("section %q does not end in a newline", text[loc[2]:loc[3]])
		}
		sections = append(sections, Section{
			Name: text[loc[2]:loc[3]],
			Body: unescapeLine.ReplaceAllString(body, "$1"),
		})
	}
	return sections, nil
}
