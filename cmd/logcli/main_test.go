package main

import (
	"flag"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStdinQueryErrors(t *testing.T) {
	const runCLI = "LOKI_TEST_STDIN_QUERY_ERRORS"
	if os.Getenv(runCLI) == "1" {
		os.Args = append(os.Args[:1], flag.Args()...)
		main()
		return
	}

	tests := []struct {
		name  string
		query string
		flags []string
		want  string
	}{
		{name: "implicit selector", query: "|", want: "Range query failed: query failed: parse error at line 1, col 2: syntax error"},
		{name: "explicit selector", query: `{source="logcli"}|`, want: "parse error at line 1, col 19: syntax error"},
		{name: "second line", query: "|=\"café\"\n  |", want: "parse error at line 2, col 4: syntax error"},
		{name: "Unicode on first line", query: `|="café" |`, want: "parse error at line 1, col 11: syntax error"},
		{name: "leading spaces", query: "  |", want: "parse error at line 1, col 4: syntax error"},
		{name: "negative filter", query: "!~", want: "parse error at line 1, col 3: syntax error"},
		{name: "other selector-free syntax", query: "x", want: "parse error at line 1, col 1: syntax error"},
		{name: "no position", query: `| regexp "["`, want: "parse error : invalid regexp parser"},
		{name: "parallel query", query: "|", flags: []string{"--parallel-max-workers=2"}, want: "parse error at line 1, col 2: syntax error"},
		{name: "unsupported tail", query: "|", flags: []string{"--tail"}, want: "Tail failed: LiveTailQuery: not supported"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := []string{"-test.run=^TestStdinQueryErrors$", "--", "query", "--stdin", "--quiet"}
			args = append(args, tt.flags...)
			cmd := exec.CommandContext(t.Context(), os.Args[0], append(args, tt.query)...)
			cmd.Env = append(os.Environ(), runCLI+"=1")
			cmd.Stdin = strings.NewReader("error: café\n")
			out, err := cmd.CombinedOutput()

			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, "%s", out)
			require.Equal(t, 1, exitErr.ExitCode(), "%s", out)
			require.Contains(t, string(out), tt.want)
		})
	}
}
