package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStdinQueryPrintsEveryMatch(t *testing.T) {
	// More than the default --batch of 1000.
	const matches = 2500

	dir := t.TempDir()
	input := filepath.Join(dir, "input.log")
	require.NoError(t, os.WriteFile(input, []byte(strings.Repeat("a line\n", matches)), 0o600))
	stdin, err := os.Open(input)
	require.NoError(t, err)
	stdout, err := os.Create(filepath.Join(dir, "output.log"))
	require.NoError(t, err)

	oldArgs, oldStdin, oldStdout := os.Args, os.Stdin, os.Stdout
	t.Cleanup(func() {
		os.Args, os.Stdin, os.Stdout = oldArgs, oldStdin, oldStdout
		_ = stdin.Close()
		_ = stdout.Close()
	})
	os.Args = []string{"logcli", "--stdin", "--quiet", "--output=raw", "query", `|= "line"`}
	os.Stdin, os.Stdout = stdin, stdout
	main()

	printed, err := os.ReadFile(stdout.Name())
	require.NoError(t, err)
	require.Equal(t, matches, strings.Count(string(printed), "a line\n"))
}
