package corpus

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// fakeTB records failures instead of failing the real test.
type fakeTB struct {
	testing.TB
	name   string
	errors []string
}

func (f *fakeTB) Helper()      {}
func (f *fakeTB) Name() string { return f.name }
func (f *fakeTB) Errorf(format string, args ...any) {
	f.errors = append(f.errors, fmt.Sprintf(format, args...))
}

func (f *fakeTB) failed() bool { return len(f.errors) > 0 }

func newFake() *fakeTB { return &fakeTB{TB: &testing.T{}, name: "TestThing/sub"} }

func setUpdate(t *testing.T, v bool) {
	t.Helper()
	old := *updateCorpus
	*updateCorpus = v
	t.Cleanup(func() { *updateCorpus = old })
}

func writeGolden(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "g.golden")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func TestCheckGolden_FailsOnMissingFile(t *testing.T) {
	fake := newFake()
	CheckGolden(fake, filepath.Join(t.TempDir(), "missing.golden"), []Section{{Name: "a", Body: "x"}})
	require.True(t, fake.failed())
	require.Contains(t, fake.errors[0], "run: go test ./pkg/logql/syntax -run TestThing -update-corpus")
}

func TestCheckGolden_FailsOnStaleSection(t *testing.T) {
	fake := newFake()
	path := writeGolden(t, "== a ==\nx\n== old ==\ny\n")
	CheckGolden(fake, path, []Section{{Name: "a", Body: "x"}})
	require.True(t, fake.failed())
	require.Contains(t, fake.errors[0], `section "old"`)
	require.Contains(t, fake.errors[0], "-update-corpus")
}

func TestCheckGolden_FailsOnMissingSection(t *testing.T) {
	fake := newFake()
	path := writeGolden(t, "== a ==\nx\n")
	CheckGolden(fake, path, []Section{{Name: "a", Body: "x"}, {Name: "new", Body: "z"}})
	require.True(t, fake.failed())
	require.Contains(t, fake.errors[0], `section "new"`)
}

func TestCheckGolden_FailsOnDifferentBody(t *testing.T) {
	fake := newFake()
	path := writeGolden(t, "== a ==\nx\n")
	CheckGolden(fake, path, []Section{{Name: "a", Body: "y"}})
	require.True(t, fake.failed())
	require.Contains(t, fake.errors[0], `section "a" differs`)
	require.Contains(t, fake.errors[0], "-update-corpus")
}

func TestCheckGolden_PassesOnMatch(t *testing.T) {
	fake := newFake()
	path := writeGolden(t, "== a ==\nx\ny\n== b ==\n\n")
	CheckGolden(fake, path, []Section{{Name: "a", Body: "x\ny"}, {Name: "b", Body: ""}})
	require.False(t, fake.failed(), "%v", fake.errors)
}

func TestCheckGolden_UpdateRewritesAndDropsOrphans(t *testing.T) {
	setUpdate(t, true)
	fake := newFake()
	path := writeGolden(t, "== a ==\nold\n== orphan ==\nz\n")
	CheckGolden(fake, path, []Section{{Name: "a", Body: "new"}, {Name: "b", Body: "q"}})
	require.False(t, fake.failed(), "%v", fake.errors)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "== a ==\nnew\n== b ==\nq\n", string(data))
}

func TestCheckGolden_UpdateCreatesMissingFile(t *testing.T) {
	setUpdate(t, true)
	fake := newFake()
	path := filepath.Join(t.TempDir(), "sub", "g.golden")
	CheckGolden(fake, path, []Section{{Name: "a", Body: "x"}})
	require.False(t, fake.failed(), "%v", fake.errors)
	require.FileExists(t, path)
}

func TestCheckGolden_RoundTripsBodyLookingLikeASectionHeader(t *testing.T) {
	sections := []Section{
		{Name: "a", Body: "== x ==\n == x ==\n  == x ==\nplain\n"},
		{Name: "b", Body: ""},
		{Name: "c", Body: "== b =="},
		{Name: "d", Body: "\n\n"},
	}
	path := filepath.Join(t.TempDir(), "g.golden")

	setUpdate(t, true)
	fake := newFake()
	CheckGolden(fake, path, sections)
	require.False(t, fake.failed(), "%v", fake.errors)

	*updateCorpus = false
	fake = newFake()
	CheckGolden(fake, path, sections)
	require.False(t, fake.failed(), "%v", fake.errors)
}

func TestCheckGolden_FailsOnReorderedSections(t *testing.T) {
	fake := newFake()
	path := writeGolden(t, "== b ==\ny\n== a ==\nx\n")
	CheckGolden(fake, path, []Section{{Name: "a", Body: "x"}, {Name: "b", Body: "y"}})
	require.True(t, fake.failed())
	require.Contains(t, fake.errors[0], `section "b"`)
	require.Contains(t, fake.errors[0], "order")
	require.Contains(t, fake.errors[0], "-update-corpus")
}

func TestCheckGolden_FailsOnNonCanonicalWhitespace(t *testing.T) {
	cases := map[string]string{
		"trailing blank line": "== a ==\nx\n\n",
		"leading blank line":  "\n== a ==\nx\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			fake := newFake()
			CheckGolden(fake, writeGolden(t, content), []Section{{Name: "a", Body: "x"}})
			require.True(t, fake.failed())
			require.Contains(t, fake.errors[0], "-update-corpus")
		})
	}
}

func TestCheckGolden_RejectsDuplicateNames(t *testing.T) {
	for _, update := range []bool{false, true} {
		t.Run(fmt.Sprintf("update=%v", update), func(t *testing.T) {
			setUpdate(t, update)
			fake := newFake()
			path := writeGolden(t, "== a ==\nx\n== a ==\ny\n")
			CheckGolden(fake, path, []Section{{Name: "a", Body: "x"}, {Name: "a", Body: "y"}})
			require.True(t, fake.failed())
			require.Contains(t, fake.errors[0], `duplicate section "a"`)
		})
	}
}
