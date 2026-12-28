package hintprovider

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logline"
	"github.com/grafana/loki/v3/pkg/logline/needle"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
)

func TestSupportedQuery(t *testing.T) {
	tests := []struct {
		name        string
		query       string
		ngramLength int
		expected    []string
	}{
		{
			name:        "supports single exact line filter",
			query:       `{app="foo"} |= "database timeout"`,
			ngramLength: 6,
			expected:    []string{"DATABASE TIMEOUT"},
		},
		{
			name:        "supports exact line filter before logfmt parser",
			query:       `{label="value"} |= "matching text" | logfmt`,
			ngramLength: 6,
			expected:    []string{"MATCHING TEXT"},
		},
		{
			name:        "supports exact line filter before logfmt parser and negative label filter",
			query:       `{label="value"} |= "matching text" | logfmt | parsed_label != "excluded text"`,
			ngramLength: 6,
			expected:    []string{"MATCHING TEXT"},
		},
		{
			name:        "supports multiple exact filters",
			query:       `{app="foo"} |= "database timeout" |= "request id"`,
			ngramLength: 6,
			expected:    []string{"DATABASE TIMEOUT", "REQUEST ID"},
		},
		{
			name:        "supports exact filter literal when followed by unsupported regex",
			query:       `{app="foo"} |= "database timeout" |~ "error|warning|panic"`,
			ngramLength: 6,
			expected:    []string{"DATABASE TIMEOUT"},
		},
		{
			name:        "supports exact filter literal when followed by negative filter",
			query:       `{app="foo"} |= "database timeout" != "debug noise"`,
			ngramLength: 6,
			expected:    []string{"DATABASE TIMEOUT"},
		},
		{
			name:        "supports unsupported regex followed by exact filter literal",
			query:       `{app="foo"} |~ "error|warning|panic" |= "database timeout"`,
			ngramLength: 6,
			expected:    []string{"DATABASE TIMEOUT"},
		},
		{
			name:        "rejects too short exact filter",
			query:       `{app="foo"} |= "db"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "uses remaining filter literal when one is too short",
			query:       `{app="foo"} |= "db" |= "database timeout"`,
			ngramLength: 6,
			expected:    []string{"DATABASE TIMEOUT"},
		},
		{
			name:        "rejects regex filter with no mandatory filter literal",
			query:       `{app="foo"} |~ "error.*"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "supports case-insensitive literal regex filter",
			query:       `{app="foo"} |~ "(?i)error timeout"`,
			ngramLength: 6,
			expected:    []string{"ERROR TIMEOUT"},
		},
		{
			name:        "keeps case-insensitive literal regex filter whole",
			query:       `{app="foo"} |~ "(?i)database timeout"`,
			ngramLength: 6,
			expected:    []string{"DATABASE TIMEOUT"},
		},
		{
			name:        "supports multiple literal regex filters",
			query:       `{app="foo"} |~ "(?i)database timeout" |~ "request id"`,
			ngramLength: 6,
			expected:    []string{"DATABASE TIMEOUT", "REQUEST ID"},
		},
		{
			name:        "rejects too short case-insensitive literal regex filter",
			query:       `{app="foo"} |~ "(?i)short"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects case-insensitive regex filter with metacharacters",
			query:       `{app="foo"} |~ "(?i)error.*"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects case-insensitive regex filter with character class",
			query:       `{app="foo"} |~ "(?i)hello[world]"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects empty case-insensitive regex filter",
			query:       `{app="foo"} |~ "(?i)"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "supports mid-pattern case-insensitive flag",
			query:       `{app="foo"} |~ "foo(?i)bar"`,
			ngramLength: 6,
			expected:    []string{"FOOBAR"},
		},
		{
			name:        "supports nested capture groups with mixed case flags",
			query:       `{app="foo"} |~ "abc((def(?i)jhl)(?i)mnop)"`,
			ngramLength: 6,
			expected:    []string{"ABCDEFJHLMNOP"},
		},
		{
			name:        "supports case-sensitive literal regex filter",
			query:       `{app="foo"} |~ "database timeout"`,
			ngramLength: 6,
			expected:    []string{"DATABASE TIMEOUT"},
		},
		{
			name:        "supports case-insensitive regex with anchors",
			query:       `{app="foo"} |~ "(?i)^timeout$"`,
			ngramLength: 6,
			expected:    []string{"TIMEOUT"},
		},
		{
			name:        "supports wildcard-wrapped regex filter",
			query:       `{app="foo"} |~ ".*2254266819291842746.*"`,
			ngramLength: 6,
			expected:    []string{"2254266819291842746"},
		},
		{
			name:        "supports multiple literal runs in one regex filter",
			query:       `{app="foo"} |~ "request_id=[0-9a-f]+ status=timeout"`,
			ngramLength: 6,
			expected:    []string{"REQUEST_ID=", " STATUS=TIMEOUT"},
		},
		{
			name:        "drops literal runs shorter than the ngram length",
			query:       `{app="foo"} |~ "abcde.*abcdef.*fghij"`,
			ngramLength: 6,
			expected:    []string{"ABCDEF"},
		},
		{
			name:        "keeps the literal outside an alternation",
			query:       `{app="foo"} |~ "(error|warning) code=500123456"`,
			ngramLength: 6,
			expected:    []string{" CODE=500123456"},
		},
		{
			name:        "rejects numeric literal shorter than 9 digits",
			query:       `{app="foo"} |= "238921"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects literal split by separators into tokens with no n-grams",
			query:       `{app="foo"} |~ "(error|warning) code=500123"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects post-parser numeric value shorter than 9 digits",
			query:       `{app="foo"} | json | rule_id="238921"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "ignores the literal inside an optional group",
			query:       `{app="foo"} |~ "abcdef(ghijkl)?"`,
			ngramLength: 6,
			expected:    []string{"ABCDEF"},
		},
		{
			name:        "rejects regex filter whose literals are all optional",
			query:       `{app="foo"} |~ "(abcdefgh)?(ijklmnop)*"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects negative regex filter",
			query:       `{app="foo"} !~ ".*abcdefgh.*"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects case-insensitive regex with alternation",
			query:       `{app="foo"} |~ "(?i)timeout|error"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects case-insensitive regex with dot wildcard",
			query:       `{app="foo"} |~ "(?i)data.ase"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects positive OR line filter with no mandatory filter literal",
			query:       `{app="foo"} |= "database timeout" or "request id"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "supports mandatory filter literal before positive OR branch",
			query:       `{app="foo"} |= "seed text" |= "option_a" or "option_b"`,
			ngramLength: 6,
			expected:    []string{"SEED TEXT"},
		},
		{
			name:        "rejects not-equal filter",
			query:       `{app="foo"} != "error"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects query with no line filter",
			query:       `{app="foo"}`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "deduplicates repeated exact filter literals",
			query:       `{app="foo"} |= "database timeout" |= "database timeout"`,
			ngramLength: 6,
			expected:    []string{"DATABASE TIMEOUT"},
		},
		{
			name:        "supports pre-parser exact label filter",
			query:       `{app="foo"} | trace_id="abc123def456"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "supports pre-parser case-insensitive regex label filter",
			query:       `{app="foo"} | trace_id=~"(?i)abc123def456"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "supports line and pre-parser label filters",
			query:       `{app="foo"} |= "database timeout" | trace_id="abc123def456"`,
			ngramLength: 6,
			expected:    []string{"DATABASE TIMEOUT", "ABC123DEF456"},
		},
		{
			name:        "supports and-ed pre-parser label filters",
			query:       `{app="foo"} | foo="abcdef", bar="ghijkl"`,
			ngramLength: 6,
			expected:    []string{"ABCDEF", "GHIJKL"},
		},
		{
			name:        "keeps eligible label filter when and-ed with unsupported regex",
			query:       `{app="foo"} | foo="abcdef", bar=~"error.*"`,
			ngramLength: 6,
			expected:    []string{"ABCDEF"},
		},
		{
			name:        "supports pre-parser and post-logfmt label filters",
			query:       `{app="foo"} | trace_id="abc123def456" | logfmt | level="errorrr"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456", "ERRORRR"},
		},
		{
			name:        "supports label filter after logfmt parser",
			query:       `{app="foo"} | logfmt | trace_id="abc123def456"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "supports label filter after json parser using the full value",
			query:       `{app="foo"} | json | dashboardUID="grafana_slo_app-klu4xpj1w5lmbmvi8u6ec"`,
			ngramLength: 6,
			expected:    []string{"GRAFANA_SLO_APP-KLU4XPJ1W5LMBMVI8U6EC"},
		},
		{
			name:        "supports line filter and post-parser json label filter",
			query:       `{app="foo"} |= "database timeout" | json | level="errorrr"`,
			ngramLength: 6,
			expected:    []string{"DATABASE TIMEOUT", "ERRORRR"},
		},
		{
			name:        "rejects or-ed label filters",
			query:       `{app="foo"} | status="success" or status="goodenough"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "keeps line filter when label filter or is present",
			query:       `{app="foo"} |= "seed text" | status="success" or status="goodenough"`,
			ngramLength: 6,
			expected:    []string{"SEED TEXT"},
		},
		{
			name:        "rejects not-equal label filter",
			query:       `{app="foo"} | status!="errorrr"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects regex label filter with a too short literal",
			query:       `{app="foo"} | msg=~"error.*"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "supports pre-parser wildcard regex label filter",
			query:       "{project_name=~\".+\"} |= `` | search_lyft_id =~ `.* 2254266819291842746.*`",
			ngramLength: 6,
			expected:    []string{" 2254266819291842746"},
		},
		{
			name:        "supports pre-parser regex label filter with multiple literal runs",
			query:       `{app="foo"} | trace_id=~"tenant-[0-9]+/abc123def456.*"`,
			ngramLength: 6,
			expected:    []string{"TENANT-", "/ABC123DEF456"},
		},
		{
			name:        "rejects too short label filter",
			query:       `{app="foo"} | id="short"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects stream selector without pipeline filters",
			query:       `{app="foo", trace_id="abc123def456"}`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "deduplicates repeated label filter literals",
			query:       `{app="foo"} | trace_id="abc123def456" | request_id="abc123def456"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "deduplicates same literal from line and label filters",
			query:       `{app="foo"} |= "abc123def456" | trace_id="abc123def456"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "rejects numeric label filter",
			query:       `{app="foo"} | status_code > 200`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects bytes label filter",
			query:       `{app="foo"} | bytes > 1KB`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "supports label filter after regexp parser on the capture",
			query:       `{app="foo"} | regexp "(?P<foo>[a-z0-9]+)" | foo="abc123def456"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "supports label filter after pattern parser on the capture",
			query:       `{app="foo"} | pattern "<_> <foo>" | foo="abc123def456"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "supports label filter after json expression parser",
			query:       `{app="foo"} | json dashboardUID="dashboardUID" | dashboardUID="grafana_slo_app-klu4xpj1w5lmbmvi8u6ec"`,
			ngramLength: 6,
			expected:    []string{"GRAFANA_SLO_APP-KLU4XPJ1W5LMBMVI8U6EC"},
		},
		{
			name:        "supports label filter after json expression parser with a renamed field",
			query:       `{app="foo"} | json uid="dashboardUID" | uid="grafana_slo_app-klu4xpj1w5lmbmvi8u6ec"`,
			ngramLength: 6,
			expected:    []string{"GRAFANA_SLO_APP-KLU4XPJ1W5LMBMVI8U6EC"},
		},
		{
			name:        "supports label filter after logfmt expression parser",
			query:       `{app="foo"} | logfmt trace_id="trace_id" | trace_id="abc123def456"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "supports label filter after logfmt expression parser with a renamed field",
			query:       `{app="foo"} | logfmt tid="trace_id" | tid="abc123def456"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "supports post-parser case-insensitive regex label filter",
			query:       `{app="foo"} | json | dashboardUID=~"(?i)grafana_slo_app-klu4xpj1w5lmbmvi8u6ec"`,
			ngramLength: 6,
			expected:    []string{"GRAFANA_SLO_APP-KLU4XPJ1W5LMBMVI8U6EC"},
		},
		{
			name:        "supports and-ed post-parser label filters",
			query:       `{app="foo"} | json | foo="abcdef", bar="ghijkl"`,
			ngramLength: 6,
			expected:    []string{"ABCDEF", "GHIJKL"},
		},
		{
			name:        "supports post-parser filters from sequential extractors",
			query:       `{app="foo"} | json | foo="abcdef" | logfmt | bar="ghijkl"`,
			ngramLength: 6,
			expected:    []string{"ABCDEF", "GHIJKL"},
		},
		{
			name:        "supports post-parser filter before label_format; ignores filter after",
			query:       `{app="foo"} | json | foo="abc123def456" | label_format x="y" | bar="xyzxyzxyzxyz"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "supports post-parser filter before keep; ignores filter after",
			query:       `{app="foo"} | json | foo="abc123def456" | keep foo | bar="xyzxyzxyzxyz"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "supports post-parser filter before drop; ignores filter after",
			query:       `{app="foo"} | json | foo="abc123def456" | drop level | bar="xyzxyzxyzxyz"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "supports post-parser filter before unpack; ignores filter after",
			query:       `{app="foo"} | json | foo="abc123def456" | unpack | bar="xyzxyzxyzxyz"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "supports post-parser json filter inside a metric query",
			query:       `count_over_time({app="foo"} | json | dashboardUID="grafana_slo_app-klu4xpj1w5lmbmvi8u6ec" [1m])`,
			ngramLength: 6,
			expected:    []string{"GRAFANA_SLO_APP-KLU4XPJ1W5LMBMVI8U6EC"},
		},
		{
			name:        "supports pre-parser label filter and post-parser json label filter",
			query:       `{app="foo"} | trace_id="abc123def456" | json | dashboardUID="grafana_slo_app-klu4xpj1w5lmbmvi8u6ec"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456", "GRAFANA_SLO_APP-KLU4XPJ1W5LMBMVI8U6EC"},
		},
		{
			name:        "supports nested json expression parser then filter on the extracted label",
			query:       `{app="foo"} | json uid="nested.uid" | uid="abc123def456"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "supports post-parser literal regex label filter",
			query:       `{app="foo"} | json | foo=~"abc123def456"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "supports post-parser json filter before decolorize; decolorize does not rewrite labels",
			query:       `{app="foo"} | json | decolorize | foo="abc123def456"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "supports post-parser json filter before line_format; line_format does not rewrite labels",
			query:       `{app="foo"} | json | line_format "{{.msg}}" | foo="abc123def456"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "rejects label filter after line_format then json",
			query:       `{app="foo"} | line_format "{{.msg}}" | json | foo="abc123def456"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "supports post-parser filter before a second json after line_format; ignores filter after",
			query:       `{app="foo"} | json | foo="abc123def456" | line_format "{{.msg}}" | json | bar="xyzxyzxyzxyz"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "supports post-parser filter before label_format ToUpper",
			query:       `{app="foo"} | json | foo="abc123def456" | label_format foo="{{.foo | ToUpper}}"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "keeps line filter when post-parser filters are or-ed",
			query:       `{app="foo"} |= "database timeout" | json | foo="abc123def456" or bar="ghijkl"`,
			ngramLength: 6,
			expected:    []string{"DATABASE TIMEOUT"},
		},
		{
			name:        "keeps long post-parser filter when a sibling is too short",
			query:       `{app="foo"} | json | foo="abc123def456" | id="short"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "keeps line filter when post-parser value is not a verbatim line literal",
			query:       `{app="foo"} |= "database timeout" | json | path="hello\\worldxx"`,
			ngramLength: 6,
			expected:    []string{"DATABASE TIMEOUT"},
		},
		{
			name:        "rejects or-ed post-parser label filters",
			query:       `{app="foo"} | json | foo="abcdef" or bar="ghijkl"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects too short post-parser label filter",
			query:       `{app="foo"} | json | id="short"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects numeric post-parser label filter",
			query:       `{app="foo"} | json | status_code > 200`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects post-parser filter on internal label",
			query:       `{app="foo"} | json | __error__="JSONParserErr"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects post-parser value containing a backslash",
			query:       `{app="foo"} | json | path="hello\\worldxx"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects post-parser value containing a quote",
			query:       `{app="foo"} | json | msg="hello\"there"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "splits post-parser value at slashes",
			query:       `{app="foo"} | json | path="/api/v1/accounts"`,
			ngramLength: 6,
			expected:    []string{"ACCOUNTS"},
		},
		{
			name:        "splits post-parser value at spaces",
			query:       `{app="foo"} | logfmt | msg="connection refused"`,
			ngramLength: 6,
			expected:    []string{"CONNECTION", "REFUSED"},
		},
		{
			name:        "rejects label filter after unpack parser",
			query:       `{app="foo"} | unpack | trace_id="abc123def456"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects not-equal post-parser label filter",
			query:       `{app="foo"} | json | foo!="abc123def456"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "supports post-parser regex label filter with wildcards",
			query:       `{app="foo"} | json | foo=~"abc.*def456"`,
			ngramLength: 6,
			expected:    []string{"DEF456"},
		},
		{
			name:        "supports post-parser wildcard-wrapped regex label filter",
			query:       `{app="foo"} | logfmt | foo=~".*2254266819291842746.*"`,
			ngramLength: 6,
			expected:    []string{"2254266819291842746"},
		},
		{
			name:        "supports post-parser json wildcard-wrapped regex label filter",
			query:       `{app="foo"} | json | foo=~".*barbazqux.*"`,
			ngramLength: 6,
			expected:    []string{"BARBAZQUX"},
		},
		{
			name:        "supports post-parser regex label filter with multiple literal runs",
			query:       `{app="foo"} | json | msg=~".*user=abcdefgh.*id=[0-9]+ took=.*"`,
			ngramLength: 6,
			expected:    []string{"USER=ABCDEFGH"},
		},
		{
			name:        "supports post-parser regex label filter after json expression parser",
			query:       `{app="foo"} | json uid="dashboardUID" | uid=~".*klu4xpj1w5lmbmvi8u6ec"`,
			ngramLength: 6,
			expected:    []string{"KLU4XPJ1W5LMBMVI8U6EC"},
		},
		{
			name:        "supports post-parser regex label filter after regexp parser",
			query:       `{app="foo"} | regexp "id=(?P<id>[a-z0-9]+)" | id=~"tenant.*abc123def456"`,
			ngramLength: 6,
			expected:    []string{"TENANT", "ABC123DEF456"},
		},
		{
			name:        "supports post-parser regex label filter after pattern parser",
			query:       `{app="foo"} | pattern "<_> <id>" | id=~".*abc123def456.*"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "supports and-ed post-parser regex and equality label filters",
			query:       `{app="foo"} | json | foo=~".*barbazqux.*", bar="ghijkl"`,
			ngramLength: 6,
			expected:    []string{"BARBAZQUX", "GHIJKL"},
		},
		{
			name:        "prunes post-parser regex literal contained in a line filter literal",
			query:       `{app="foo"} |= "xbarbazquxy" | json | foo=~".*barbazqux.*"`,
			ngramLength: 6,
			expected:    []string{"XBARBAZQUXY"},
		},
		{
			name:        "rejects post-parser regex label filter with only short literals",
			query:       `{app="foo"} | json | foo=~".*bar.*"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects post-parser regex label filter inside an alternation",
			query:       `{app="foo"} | json | foo=~".*(barbazqux|quxquuxcorge).*"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects negative post-parser regex label filter",
			query:       `{app="foo"} | json | foo!~".*barbazqux.*"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects or-ed post-parser regex label filters",
			query:       `{app="foo"} | json | foo=~".*barbazqux.*" or bar=~".*quxquuxcorge.*"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects post-parser regex label filter after label_format",
			query:       `{app="foo"} | json | label_format foo="{{.bar}}" | foo=~".*barbazqux.*"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects post-parser regex label filter after line_format then json",
			query:       `{app="foo"} | line_format "{{.msg}}" | json | foo=~".*barbazqux.*"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects post-parser regex label filter after unpack",
			query:       `{app="foo"} | unpack | foo=~".*barbazqux.*"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "drops only the non-verbatim literal of a post-parser regex",
			query:       "{app=\"foo\"} | json | msg=~`say \"hello\".*request_id=abcdef`",
			ngramLength: 6,
			expected:    []string{"REQUEST_ID=ABCDEF"},
		},
		{
			name:        "rejects wildcard post-parser regex label filter",
			query:       `{app="foo"} | json | foo=~".+"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects duration post-parser label filter",
			query:       `{app="foo"} | json | latency > 1s`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects bytes post-parser label filter",
			query:       `{app="foo"} | json | size > 1KB`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects post-parser value containing a newline escape",
			query:       `{app="foo"} | json | msg="hello\nworldxx"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects label filter after decolorize then json",
			query:       `{app="foo"} | decolorize | json | foo="abc123def456"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects label filter after json, decolorize, then a second json",
			query:       `{app="foo"} | json | decolorize | json | foo="abc123def456"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects label filter after json, line_format, then a second json",
			query:       `{app="foo"} | json | line_format "{{.msg}}" | json | foo="abc123def456"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects label filter after label_format then json (fail closed even when the line is unchanged)",
			query:       `{app="foo"} | label_format x="derivedvalue" | json | foo="abc123def456"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects label filter that can match a label_format invented value after json",
			query:       `{app="foo"} | label_format foo="derivedvaluexx" | json | foo="derivedvaluexx"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects post-parser filter on a label_format ToUpper value",
			query:       `{app="foo"} | json | label_format foo="{{.foo | ToUpper}}" | foo="ABC123DEF456"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects post-parser filter on a label_format composite value",
			query:       `{app="foo"} | json | label_format foo="{{.a}}{{.b}}" | foo="abc123def456"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects post-parser filter on a label_format default value",
			query:       `{app="foo"} | json | label_format foo=` + "`{{.foo | default \"fallbackvaluexx\"}}`" + ` | foo="fallbackvaluexx"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects post-parser filter on a label_format __timestamp__ value",
			query:       `{app="foo"} | json | label_format ts="{{__timestamp__}}" | ts="abc123def456"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects label filter after label_format",
			query:       `{app="foo"} | label_format foo="barrrr" | trace_id="abc123def456"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects post-parser filter after keep even when the field was already extracted",
			query:       `{app="foo"} | json | keep foo | foo="abc123def456"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects label filter after drop",
			query:       `{app="foo"} | drop level | trace_id="abc123def456"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "supports pre-parser label filter before label_format",
			query:       `{app="foo"} | trace_id="abc123def456" | label_format foo="barrrr"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "rejects line filter after line_format",
			query:       `{app="foo"} | json | line_format "{{.level}} {{.msg}}" |= "info hello"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "keeps line filter before line_format; ignores filter after",
			query:       `{app="foo"} |= "database timeout" | line_format "{{.msg}}" |= "info hello"`,
			ngramLength: 6,
			expected:    []string{"DATABASE TIMEOUT"},
		},
		{
			name:        "supports line filter after json parser; json does not rewrite the line",
			query:       `{app="foo"} | json |= "database timeout"`,
			ngramLength: 6,
			expected:    []string{"DATABASE TIMEOUT"},
		},
		{
			name:        "supports line filter after json before line_format",
			query:       `{app="foo"} | json |= "database timeout" | line_format "{{.msg}}"`,
			ngramLength: 6,
			expected:    []string{"DATABASE TIMEOUT"},
		},
		{
			name:        "rejects line filter after unpack",
			query:       `{app="foo"} | unpack |= "info hello"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "rejects line filter after decolorize",
			query:       `{app="foo"} | decolorize |= "info hello"`,
			ngramLength: 6,
			expected:    nil,
		},
		{
			name:        "keeps post-parser label filter; ignores line filter after line_format",
			query:       `{app="foo"} | json | foo="abc123def456" | line_format "{{.msg}}" |= "info hello"`,
			ngramLength: 6,
			expected:    []string{"ABC123DEF456"},
		},
		{
			name:        "supports line filter after keep; keep does not rewrite the line",
			query:       `{app="foo"} | keep foo |= "database timeout"`,
			ngramLength: 6,
			expected:    []string{"DATABASE TIMEOUT"},
		},
		{
			name:        "supports line filter after label_format; label_format does not rewrite the line",
			query:       `{app="foo"} | label_format x="y" |= "database timeout"`,
			ngramLength: 6,
			expected:    []string{"DATABASE TIMEOUT"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			expr, err := syntax.ParseExpr(tc.query)
			require.NoError(t, err)

			got := literals(t, SupportedQuery(expr, tc.ngramLength, 1))
			if tc.expected == nil {
				require.Nil(t, got)
				return
			}
			require.ElementsMatch(t, tc.expected, got)
		})
	}
}

func TestCollectLineFilters(t *testing.T) {
	t.Run("returns each stage with its chain when the line is unchanged", func(t *testing.T) {
		expr, err := syntax.ParseExpr(`{app="foo"} |= "alpha" |~ "beta" != "gamma" |= "delta"`)
		require.NoError(t, err)

		got := collectLineFilters(expr)
		require.Len(t, got, 1)

		var matches []string
		for f := got[0]; f != nil; f = f.Left {
			matches = append(matches, f.Match)
		}
		require.ElementsMatch(t, []string{"alpha", "beta", "gamma", "delta"}, matches)
	})

	t.Run("stops at line_format", func(t *testing.T) {
		expr, err := syntax.ParseExpr(`{app="foo"} |= "alpha" | line_format "{{.msg}}" |= "beta"`)
		require.NoError(t, err)

		got := collectLineFilters(expr)
		require.Len(t, got, 1)
		require.Equal(t, "alpha", got[0].Match)
	})

	t.Run("stops at decolorize", func(t *testing.T) {
		expr, err := syntax.ParseExpr(`{app="foo"} |= "alpha" | decolorize |= "beta"`)
		require.NoError(t, err)

		got := collectLineFilters(expr)
		require.Len(t, got, 1)
		require.Equal(t, "alpha", got[0].Match)
	})

	t.Run("stops at unpack", func(t *testing.T) {
		expr, err := syntax.ParseExpr(`{app="foo"} |= "alpha" | unpack |= "beta"`)
		require.NoError(t, err)

		got := collectLineFilters(expr)
		require.Len(t, got, 1)
		require.Equal(t, "alpha", got[0].Match)
	})

	t.Run("keeps filters after json", func(t *testing.T) {
		expr, err := syntax.ParseExpr(`{app="foo"} | json |= "alpha"`)
		require.NoError(t, err)

		got := collectLineFilters(expr)
		require.Len(t, got, 1)
		require.Equal(t, "alpha", got[0].Match)
	})
}

func TestExtractQueryNgrams(t *testing.T) {
	t.Run("returns nil for too-short query", func(t *testing.T) {
		got, err := ExtractQueryNgrams("abc", 6, "v3")
		require.NoError(t, err)
		require.Nil(t, got)
	})

	t.Run("returns sorted uppercase unique terms", func(t *testing.T) {
		got, err := ExtractQueryNgrams("abcdefg", 6, "v3")
		require.NoError(t, err)
		require.Equal(t, []string{"ABCDEF", "BCDEFG"}, got)
	})

	t.Run("de-duplicates repeated ngrams", func(t *testing.T) {
		got, err := ExtractQueryNgrams("aaaaaaa", 3, "v3")
		require.NoError(t, err)
		require.Equal(t, []string{"AAA"}, got)
	})
}

func TestUpperASCII(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		{"lowercase", "database timeout", "DATABASE TIMEOUT"},
		{"already uppercase", "ABC123_DEF", "ABC123_DEF"},
		{"mixed", "abcDEFghi", "ABCDEFGHI"},
		{"digits and punctuation", "id=1234-5678/x", "ID=1234-5678/X"},
		{"empty", "", ""},
		// Non-ASCII stays as it is, even where unicode.ToUpper would give ASCII.
		{"dotless i", "x\u0131y", "X\u0131Y"},
		{"long s", "\u017Ftreet", "\u017FTREET"},
		{"kelvin sign", "\u212Aelvin", "\u212AELVIN"},
		{"accented", "café", "CAFé"},
		// Invalid UTF-8 keeps its bytes and length.
		{"invalid utf8", "ab\xffcd", "AB\xffCD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := upperASCII(tc.in)
			require.Equal(t, tc.want, got)
			require.Len(t, got, len(tc.in))
		})
	}
}

// Uppercasing must not change what a needle looks up. Every index version
// already uppercases ASCII in its extractor, so the terms must be identical.
func TestUpperASCII_SameTerms(t *testing.T) {
	for _, needle := range []string{
		"database timeout",
		"Kubelet_Restarted",
		"x\u0131stanbul_\u017Ftreet",
		"\u212Aelvin scale",
		"caféé crème",
		"ab\xffcdefgh",
		"trace_id=2254266819291842746",
	} {
		for _, version := range logline.AllVersions() {
			for n := 1; n <= 6; n++ {
				want, err := ExtractQueryNgrams(needle, n, version)
				require.NoError(t, err)
				got, err := ExtractQueryNgrams(upperASCII(needle), n, version)
				require.NoError(t, err)
				require.Equal(t, want, got, "needle=%q version=%s n=%d", needle, version, n)
			}
		}
	}
}

func TestSupportedQuery_UppercaseDedupe(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{`{app="foo"} |= "Database Timeout" |= "database timeout"`, []string{"DATABASE TIMEOUT"}},
		{`{app="foo"} |= "database timeout" |~ "(?i)database timeout"`, []string{"DATABASE TIMEOUT"}},
		{`{app="foo"} |= "abc123def456" | trace_id="ABC123DEF456"`, []string{"ABC123DEF456"}},
		{`{app="foo"} |~ "abc(?i:DEF)ghi"`, []string{"ABCDEFGHI"}},
		// Not folded to ASCII, so these stay different needles.
		{`{app="foo"} |= "\u017Ftreet_name" |= "street_name"`, []string{"\u017FTREET_NAME", "STREET_NAME"}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			expr, err := syntax.ParseExpr(tc.query)
			require.NoError(t, err)
			require.ElementsMatch(t, tc.want, literals(t, SupportedQuery(expr, 6, 1)))
		})
	}
}

// literals returns the one conjunction SupportedQuery builds, or nil when it
// is True.
func literals(t *testing.T, conjs needle.Conjunctions) []string {
	t.Helper()
	require.LessOrEqual(t, len(conjs), 1, "%v", conjs)
	if len(conjs) == 0 {
		return nil
	}
	return conjs[0]
}

func TestSupportedQuery_Or(t *testing.T) {
	for _, tc := range []struct {
		name            string
		query           string
		maxConjunctions int
		want            string
	}{
		// Line filter or.
		{"line filter or", `{app="foo"} |= "abcdef" or "ghijkl"`, 64, `{"ABCDEF"} or {"GHIJKL"}`},
		{
			"or next to a required filter", `{app="foo"} |= "seed text" |= "option_a" or "option_b"`, 64,
			`{"OPTION_A", "SEED TEXT"} or {"OPTION_B", "SEED TEXT"}`,
		},
		{"or chain of three", `{app="foo"} |= "abcdef" or "ghijkl" or "mnopqr"`, 64, `{"ABCDEF"} or {"GHIJKL"} or {"MNOPQR"}`},
		{"or absorbs a longer branch", `{app="foo"} |= "timeout" or "timeouts"`, 64, `{"TIMEOUT"}`},
		{"regex or chain", `{app="foo"} |~ "abcdef" or "ghi.*jkl123"`, 64, `{"ABCDEF"} or {"JKL123"}`},

		// A branch we cannot look up makes the whole or True.
		{"or with a short branch", `{app="foo"} |= "abcdef" or "ab"`, 64, "TRUE"},
		{"or with an empty branch", `{app="foo"} |= "abcdef" or ""`, 64, "TRUE"},
		{"or with an ip branch", `{app="foo"} |= "abcdef" or ip("10.0.0.1")`, 64, "TRUE"},
		{"true or next to a required filter", `{app="foo"} |= "seed text" |= "abcdef" or "ab"`, 64, `{"SEED TEXT"}`},
		// Loki runs an or chain with an empty branch differently depending on
		// where "" sits, so the chain is skipped wherever it is.
		{"empty branch first", `{app="foo"} |= "seed text" |= "" or "abcdef"`, 64, `{"SEED TEXT"}`},
		{"empty branches first", `{app="foo"} |= "seed text" |= "" or "" or "abcdef"`, 64, `{"SEED TEXT"}`},
		{"empty branches last", `{app="foo"} |= "seed text" |= "abcdef" or "" or ""`, 64, `{"SEED TEXT"}`},
		{"empty branch in a regex or chain", `{app="foo"} |= "seed text" |~ "abcdef" or ""`, 64, `{"SEED TEXT"}`},
		{"empty filter without or", `{app="foo"} |= "seed text" |= ""`, 64, `{"SEED TEXT"}`},
		// Loki turns these regexes into a TrueFilter too, and drops that side of
		// the or. They have no required literal, so they plan TRUE and the
		// chain narrows nothing.
		{"match-all regex branch last", `{app="foo"} |= "seed text" |~ "abcdef" or ".*"`, 64, `{"SEED TEXT"}`},
		{"match-all regex branch first", `{app="foo"} |= "seed text" |~ ".*" or "abcdef"`, 64, `{"SEED TEXT"}`},
		{"empty regex branch", `{app="foo"} |= "seed text" |~ "abcdef" or "(?:)"`, 64, `{"SEED TEXT"}`},
		{"negative or is an and of negatives", `{app="foo"} |= "seed text" != "abcdef" or "ghijkl"`, 64, `{"SEED TEXT"}`},

		// Regex alternation.
		{"regex alternation", `{app="foo"} |~ "abcdef|ghijkl"`, 64, `{"ABCDEF"} or {"GHIJKL"}`},
		{"regex alternation joined to text", `{app="foo"} |~ "(GET|POST) /api/users"`, 64, `{"GET /API/USERS"} or {"POST /API/USERS"}`},
		{"regex alternation with a short branch", `{app="foo"} |~ "abcdef|ab"`, 64, "TRUE"},

		// Label filters.
		{"label or", `{app="foo"} | x="abcdef" or y="ghijkl"`, 64, `{"ABCDEF"} or {"GHIJKL"}`},
		{"label and", `{app="foo"} | x="abcdef" and y="ghijkl"`, 64, `{"ABCDEF", "GHIJKL"}`},
		{"label regex alternation", `{app="foo"} | x=~"abcdef|ghijkl"`, 64, `{"ABCDEF"} or {"GHIJKL"}`},
		{"label or with a numeric branch", `{app="foo"} | x="abcdef" or y > 5`, 64, "TRUE"},
		{"label or with a reserved name", `{app="foo"} | x="abcdef" or __error__="ghijkl"`, 64, "TRUE"},

		// Post-parser filters.
		{"post-parser or", `{app="foo"} | json | x="abcdef" or y="ghijkl"`, 64, `{"ABCDEF"} or {"GHIJKL"}`},
		{"post-parser or with a non-verbatim branch", `{app="foo"} | json | x="abcdef" or y="ghi\"jkl"`, 64, "TRUE"},
		{"post-parser slash fragments stay in their or branches", `{app="foo"} | json | x="alphaone/betaone" or y="alphatwo/betatwo"`, 4, `{"ALPHAONE", "BETAONE"} or {"ALPHATWO", "BETATWO"}`},
		{"post-parser regex fragments stay in their or branches", `{app="foo"} | json | x=~"alphaone/betaone|alphatwo/betatwo"`, 4, `{"ALPHAONE", "BETAONE"} or {"ALPHATWO", "BETATWO"}`},
		{"post-parser splitting precedes the cap", `{app="foo"} | json | x="alphalong/betalong" or y="alphalong betalong"`, 1, `{"ALPHALONG", "BETALONG"}`},
		{"post-parser splitting keeps all fragments by default", `{app="foo"} | json | x="alphalong/betalong"`, 0, `{"ALPHALONG", "BETALONG"}`},
		{"post-parser all-short fragments make an or unconstrained", `{app="foo"} | json | x="tiny/a" or y="alphalong/betalong"`, 4, "TRUE"},
		{"post-parser checks the whole literal before splitting", `{app="foo"} | json | x="alphalong/ghi\"jkl"`, 4, "TRUE"},
		{"pre-parser values are not split", `{app="foo"} | x="alphalong/betalong"`, 4, `{"ALPHALONG/BETALONG"}`},

		// maxConjunctions.
		{
			"product of two ors", `{app="foo"} |= "aaaaaa" or "bbbbbb" |= "cccccc" or "dddddd"`, 64,
			`{"AAAAAA", "CCCCCC"} or {"AAAAAA", "DDDDDD"} or {"BBBBBB", "CCCCCC"} or {"BBBBBB", "DDDDDD"}`,
		},
		{
			"product over the limit collapses one or", `{app="foo"} |= "aaaaaa" or "bbbbbb" |= "cccccc" or "dddddd"`, 3,
			`{"CCCCCC"} or {"DDDDDD"}`,
		},
		{
			"collapse keeps the shared literal", `{app="foo"} |~ "(abc|def|ghi)_shared_suffix"`, 2,
			`{"_SHARED_SUFFIX"}`,
		},
		{"one conjunction keeps today's needles", `{app="foo"} |= "seed text" |= "option_a" or "option_b"`, 1, `{"SEED TEXT"}`},
		{"one conjunction without shared needles", `{app="foo"} |= "abcdef" or "ghijkl"`, 1, "TRUE"},
		{"zero means one conjunction", `{app="foo"} |= "abcdef" or "ghijkl"`, 0, "TRUE"},
		{"explicitly enable multiple conjunctions", `{app="foo"} |= "abcdef" or "ghijkl"`, 4, `{"ABCDEF"} or {"GHIJKL"}`},
		{
			"mapping precedes the final cap", `{app="foo"} |= "ABCDEF" or "abcdef"`, 1,
			`{"ABCDEF"}`,
		},
		{"or with a zero-ngram numeric branch", `{app="foo"} |= "abcdef" or "238921"`, 64, "TRUE"},
		{
			"collapsed or leaving only a zero-ngram numeric literal",
			`{namespace="grafana-ruler"} |= "238921" |~ "alpha001|bravo002|charlie3|delta004|echo0005" != "zz_*"`,
			4,
			"TRUE",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expr, err := syntax.ParseExpr(tc.query)
			require.NoError(t, err)
			require.Equal(t, tc.want, SupportedQuery(expr, 6, tc.maxConjunctions).String())
		})
	}
}

func BenchmarkSupportedQuerySharedLiterals(b *testing.B) {
	for _, count := range []int{1000, 4000} {
		b.Run(fmt.Sprintf("literals=%d", count), func(b *testing.B) {
			var pattern strings.Builder
			for i := range count {
				fmt.Fprintf(&pattern, "a%06d.*", i)
			}
			pattern.WriteString("(?:(z000000)|(z000001)|(z000002)|(z000003))")
			expr, err := syntax.ParseExpr(fmt.Sprintf("{app=\"foo\"} |~ %q", pattern.String()))
			require.NoError(b, err)
			require.Len(b, SupportedQuery(expr, 6, 4), 4)
			b.ReportAllocs()
			for b.Loop() {
				SupportedQuery(expr, 6, 4)
			}
		})
	}
}

func BenchmarkSupportedQuery(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	ids := make([]string, 1000)
	for i := range ids {
		ids[i] = fmt.Sprintf("%016x", rng.Uint64())
	}
	var product strings.Builder
	product.WriteString(`{app="foo"}`)
	for i := range 6 {
		fmt.Fprintf(&product, ` |= "clause%d_a" or "clause%d_b"`, i, i)
	}

	for _, bc := range []struct {
		name  string
		query string
	}{
		{"trace_id_alternation_1000", `{app="foo"} |~ "trace_id=(` + strings.Join(ids, "|") + `)"`},
		{"or_product_6_clauses", product.String()},
	} {
		expr, err := syntax.ParseExpr(bc.query)
		require.NoError(b, err)
		b.Run(bc.name, func(b *testing.B) {
			for b.Loop() {
				SupportedQuery(expr, 6, 4)
			}
		})
	}
}
