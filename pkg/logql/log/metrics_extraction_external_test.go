package log_test

import (
	"math"
	"runtime"
	"strings"
	"testing"
	"weak"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
)

// structuredMetadataRows holds the name and value pairs of one call for each row. The first three
// rows have the same size, so the overwrite of the second row reuses the memory of the first. The
// third row repeats the first, so a result that a stage cached for the first row serves the third.
var structuredMetadataRows = [][]string{
	{"app", "meta-app", "level", "error", "size", "5", "trace_id", "aaaaaaaaaaaaaaaa"},
	{"app", "meta-xyz", "level", "debug", "size", "7", "trace_id", "bbbbbbbbbbbbbbbb"},
	{"app", "meta-app", "level", "error", "size", "5", "trace_id", "aaaaaaaaaaaaaaaa"},
	{"level", "warn", "msg", "from-metadata", "size", "abc"},
	{"__error__", "MetaErr", "__error_details__", "details-DDDD", "level", "warn"},
	{},
}

// TestStreamSampleExtractor_LineRetention checks that no stage of a query keeps a reference to the
// line after Process returns. The caller can reuse the memory of the line, or release it, right
// after. A stage that kept the line would pin that memory, even if it never read it again.
//
// The test covers the stages that the query shapes use. A new stage that reads the line needs a
// shape in the table.
func TestStreamSampleExtractor_LineRetention(t *testing.T) {
	// Each case is a query and the lines that the test runs through it. The lines hold the values
	// and the syntax that make each stage of the query do work.
	tests := []struct {
		query string
		lines []string
	}{
		{
			query: `sum by (msg) (count_over_time({app="foo"} | json [1m]))`,
			lines: []string{`{"msg":"hello world AAAA","a":{"b":"nested BBBB"}}`, `{"msg":"second CCCC \"q\" é"}`},
		},
		{
			query: `sum by (a_b, msg) (count_over_time({app="foo"} | json [1m]))`,
			lines: []string{`{"msg":"hello world AAAA","a":{"b":"nested BBBB"}}`, `{"msg":"second CCCC","a":{"b":"n2"}}`},
		},
		{
			query: `count_over_time({app="foo"} | json [1m])`,
			lines: []string{`{"msg":"hello world AAAA","a":{"b":"nested BBBB"},"k key":"v v"}`, `{"msg":"second CCCC","other":"x"}`},
		},
		{
			query: `sum by (msg, level) (count_over_time({app="foo"} | logfmt [1m]))`,
			lines: []string{`level=info msg="hello world AAAA" x=y`, `level=warn msg=second_CCCC`},
		},
		{
			query: `count_over_time({app="foo"} | logfmt [1m])`,
			lines: []string{`level=info msg="hello world AAAA" x=y`, `level=warn msg=second_CCCC k2=v2`},
		},
		{
			query: `count_over_time({app="foo"} | logfmt --strict [1m])`,
			lines: []string{`level=info msg="unterminated AAAA`, `level=warn msg=second_CCCC =oops`},
		},
		{
			query: `sum by (lvl, msg) (count_over_time({app="foo"} | regexp "(?P<lvl>\\w+) (?P<msg>.*)" [1m]))`,
			lines: []string{`info hello world AAAA`, `warn second CCCC`},
		},
		{
			query: `count_over_time({app="foo"} | regexp "(?P<lvl>\\w+) (?P<msg>.*)" [1m])`,
			lines: []string{`info hello world AAAA`, `warn second CCCC`},
		},
		{
			query: `sum by (lvl, msg) (count_over_time({app="foo"} | pattern "<lvl> <msg>" [1m]))`,
			lines: []string{`info hello world AAAA`, `warn second CCCC`},
		},
		{
			query: `count_over_time({app="foo"} | pattern "<lvl> <msg>" [1m])`,
			lines: []string{`info hello world AAAA`, `warn second CCCC`},
		},
		{
			query: `count_over_time({app="foo"} | unpack [1m])`,
			lines: []string{`{"lvl":"info","_entry":"packed entry AAAA"}`, `{"lvl":"warn","_entry":"second CCCC \"q\""}`},
		},
		{
			query: `sum by (lvl) (count_over_time({app="foo"} | unpack [1m]))`,
			lines: []string{`{"lvl":"info","_entry":"packed entry AAAA"}`, `{"lvl":"warn","_entry":"second CCCC"}`},
		},
		{
			query: `sum by (m) (count_over_time({app="foo"} | json m="msg" [1m]))`,
			lines: []string{`{"msg":"hello world AAAA"}`, `{"msg":"second CCCC"}`},
		},
		{
			query: `count_over_time({app="foo"} | json m="msg", n="a.b" [1m])`,
			lines: []string{`{"msg":"hello world AAAA","a":{"b":"nested BBBB"}}`, `{"msg":"second CCCC"}`},
		},
		{
			query: `count_over_time({app="foo"} | logfmt m="msg", l="level" [1m])`,
			lines: []string{`level=info msg="hello world AAAA"`, `level=warn msg=second_CCCC`},
		},
		{
			query: `sum by (m) (count_over_time({app="foo"} | json | line_format "{{.msg}} {{ __line__ }}" | logfmt m="msg" [1m]))`,
			lines: []string{`{"msg":"hello world AAAA"}`, `{"msg":"second CCCC"}`},
		},
		{
			query: `count_over_time({app="foo"} | json | label_format l="{{ __line__ }}", t="{{ __line__ | trunc 6 }}" [1m])`,
			lines: []string{`{"msg":"hello world AAAA"}`, `{"msg":"second CCCC"}`},
		},
		{
			query: `sum by (l) (count_over_time({app="foo"} | label_format l="{{ __line__ }}" [1m]))`,
			lines: []string{`plain line AAAA`, `second CCCC`},
		},
		{
			query: `count_over_time({app="foo"} | label_format l="{{ __line__ | urldecode }}" [1m])`,
			lines: []string{`bad%zz escape AAAA`, `second CCCC`},
		},
		{
			query: `count_over_time({app="foo"} | label_format l="{{ unixToTime __line__ }}" [1m])`,
			lines: []string{`notanumber AAAA`, `1673798889`},
		},
		{
			query: `count_over_time({app="foo"} | label_format l="{{ __line__ | b64dec }}" [1m])`,
			lines: []string{`!!!notbase64 AAAA`, `aGVsbG8=`},
		},
		{
			query: `count_over_time({app="foo"} | label_format l="{{ toDateInZone \"2006\" __line__ \"2020\" }}" [1m])`,
			lines: []string{`Not/AZone AAAA`, `UTC`},
		},
		{
			query: `count_over_time({app="foo"} | label_format l="{{ regexReplaceAll __line__ \"x\" \"y\" }}" [1m])`,
			lines: []string{`(((unbalanced AAAA`, `second CCCC`},
		},
		{
			query: `count_over_time({app="foo"} | line_format "{{ __line__ }}" [1m])`,
			lines: []string{`plain line AAAA`, `second CCCC`},
		},
		{
			query: `sum by (m) (count_over_time({app="foo"} | json | line_format "{{.msg}}" | label_format l="{{ __line__ }}" [1m]))`,
			lines: []string{`{"msg":"hello world AAAA"}`, `{"msg":"second CCCC"}`},
		},
		{
			query: `sum by (n) (sum_over_time({app="foo"} | json | unwrap n [1m]))`,
			lines: []string{`{"n":"abcAAAA"}`, `{"n":"3"}`},
		},
		{
			query: `sum by (__error__, __error_details__) (sum_over_time({app="foo"} | json | unwrap n [1m]))`,
			lines: []string{`{"n":"abcAAAA"}`, `{"n":"3"}`},
		},
		{
			query: `sum by (__error__, __error_details__) (sum_over_time({app="foo"} | json | unwrap bytes(n) [1m]))`,
			lines: []string{`{"n":"abcAAAA"}`, `{"n":"3kb"}`},
		},
		{
			query: `sum by (__error__, __error_details__) (sum_over_time({app="foo"} | json | unwrap duration(n) [1m]))`,
			lines: []string{`{"n":"abcAAAA"}`, `{"n":"3s"}`},
		},
		{
			query: `count_over_time({app="foo"} | json [1m])`,
			lines: []string{`{"msg": `, `{"msg":"BBBB" `},
		},
		{
			query: `sum by (__error__, __error_details__) (count_over_time({app="foo"} | json [1m]))`,
			lines: []string{`not json AAAA`, `{"msg":`},
		},
		{
			query: `count_over_time({app="foo"} | json | msg=~"hel.*" [1m])`,
			lines: []string{`{"msg":"hello world AAAA"}`, `{"msg":"second CCCC"}`},
		},
		{
			query: `count_over_time({app="foo"} | json | n > 1 [1m])`,
			lines: []string{`{"n":"abcAAAA"}`, `{"n":"3"}`},
		},
		{
			query: `count_over_time({app="foo"} | json | n > 1s [1m])`,
			lines: []string{`{"n":"abcAAAA"}`, `{"n":"3s"}`},
		},
		{
			query: `count_over_time({app="foo"} | json | n > 1KB [1m])`,
			lines: []string{`{"n":"abcAAAA"}`, `{"n":"3kb"}`},
		},
		{
			query: `count_over_time({app="foo"} | json | drop msg [1m])`,
			lines: []string{`{"msg":"hello world AAAA","k":"v"}`, `{"msg":"second CCCC","k":"w"}`},
		},
		{
			query: `count_over_time({app="foo"} | json | keep msg [1m])`,
			lines: []string{`{"msg":"hello world AAAA","k":"v"}`, `{"msg":"second CCCC","k":"w"}`},
		},
		{
			query: `count_over_time({app="foo"} | decolorize | json [1m])`,
			lines: []string{"{\"msg\":\"\x1b[31mred AAAA\x1b[0m\"}", `{"msg":"plain CCCC"}`},
		},
		{
			query: `count_over_time({app="foo"} | json | addr = ip("10.0.0.0/8") [1m])`,
			lines: []string{`{"addr":"10.1.2.3","msg":"AAAA"}`, `{"addr":"11.1.2.3"}`},
		},
		{
			query: `sum without (x) (count_over_time({app="foo"} | json [1m]))`,
			lines: []string{`{"msg":"hello world AAAA"}`, `{"msg":"second CCCC"}`},
		},
		{
			query: `sum by (msg) (count_over_time({app="foo"} | json | json msg="msg" [1m]))`,
			lines: []string{`{"msg":"hello world AAAA"}`, `{"msg":"second CCCC"}`},
		},
		{
			query: `sum by (app_extracted, trace_extracted, msg) (count_over_time({app="foo"} | json [1m]))`,
			lines: []string{`{"app":"hello world AAAA","trace":"tttt","msg":"m"}`, `{"app":"x","trace":"y","msg":"CCCC"}`},
		},
		{
			query: `count_over_time({app="foo"} | logfmt | label_format x=msg [1m])`,
			lines: []string{`msg="hello world AAAA"`, `msg=second_CCCC`},
		},
		{
			query: `count_over_time({app="foo"} | json | line_format "{{ .msg }}" | json [1m])`,
			lines: []string{`{"msg":"{\"in\":\"inner AAAA\"}"}`, `{"msg":"{\"in\":\"inner CCCC\"}"}`},
		},
		{
			query: `count_over_time({app="foo"} | label_format l="{{ __line__ | fromJson }}" [1m])`,
			lines: []string{`{"msg":"AAAA"}`, `{"msg":"CCCC"}`},
		},
		{
			query: `count_over_time({app="foo"} [1m])`,
			lines: []string{`plain line AAAA`, `second CCCC`},
		},
		{
			query: `bytes_over_time({app="foo"} [1m])`,
			lines: []string{`plain line AAAA`, `second CCCC`},
		},
		{
			query: `count_over_time({app="foo"} |= "AAAA" != "BBBB" [1m])`,
			lines: []string{`plain line AAAA`, `second CCCC`, `third AAAA BBBB`},
		},
		{
			query: `count_over_time({app="foo"} |~ "A+" !~ "C{4}" [1m])`,
			lines: []string{`plain line AAAA`, `second CCCC`},
		},
		{
			query: `count_over_time({app="foo"} |= ip("10.0.0.0/8") [1m])`,
			lines: []string{`from 10.1.2.3 AAAA`, `from 11.1.2.3 CCCC`},
		},
		{
			query: `count_over_time({app="foo"} |> "<_> AAAA" !> "<_> CCCC" [1m])`,
			lines: []string{`plain AAAA`, `second CCCC`},
		},
		{
			query: `count_over_time({app="foo"} |~ ".+" [1m])`,
			lines: []string{`plain line AAAA`, `second CCCC`},
		},
		{
			query: `count_over_time({app="foo"} |~ "AAAA|CCCC" [1m])`,
			lines: []string{`plain line AAAA`, `second CCCC`, `third DDDD`},
		},
		{
			query: `count_over_time({app="foo"} |= "AAAA" or "CCCC" [1m])`,
			lines: []string{`plain line AAAA`, `second CCCC`, `third DDDD`},
		},
		{
			query: `count_over_time({app="foo"} !~ "AAAA|CCCC" [1m])`,
			lines: []string{`plain line AAAA`, `second CCCC`, `third DDDD`},
		},
		{
			query: `count_over_time({app="foo"} |~ "AAAA.*CCCC" [1m])`,
			lines: []string{`first AAAA then CCCC`, `second CCCC`},
		},
		{
			query: `count_over_time({app="foo"} |~ "(?i)aaaa" [1m])`,
			lines: []string{`plain line AaAa`, `second CCCC`},
		},
		{
			query: `count_over_time({app="foo"} | pattern "<lvl> <msg>" | lvl="info" [1m])`,
			lines: []string{`info hello world AAAA`, `warn second CCCC`},
		},
		{
			query: `count_over_time({app="foo"} | regexp "(?P<lvl>\\w+) (?P<msg>.*)" | lvl="info" [1m])`,
			lines: []string{`info hello world AAAA`, `warn second CCCC`},
		},
		{
			query: `count_over_time({app="foo"} | json | __error__="" [1m])`,
			lines: []string{`{"msg":"hello world AAAA"}`, `not json CCCC`},
		},
		{
			query: `count_over_time({app="foo"} | logfmt --keep-empty [1m])`,
			lines: []string{`msg= x=y AAAA`, `level=warn msg=second_CCCC`},
		},
	}

	// processInFreshBuffer copies the line into a new buffer, runs it through the extractor, and
	// returns a weak pointer to the buffer. Nothing outside the extractor keeps the buffer, so the
	// pointer is nil after a GC unless a stage retains the line. The buffer has spare capacity, so
	// the allocator does not place it in a shared block.
	processInFreshBuffer := func(extractor log.StreamSampleExtractor, line string) weak.Pointer[byte] {
		buf := make([]byte, len(line), len(line)+128)
		copy(buf, line)
		ref := weak.Make(&buf[0])

		sample, ok := extractor.Process(1, log.UnsafeBytes{UnsafeData: buf}, log.UnsafeLabels{UnsafeData: labels.FromStrings("sm", "meta")})
		if ok {
			_ = sample.Labels.String()
		}
		return ref
	}

	for _, tt := range tests {
		t.Run(tt.query+" retains no reference to the line", func(t *testing.T) {
			expr, err := syntax.ParseSampleExpr(tt.query)
			require.NoError(t, err)
			extractor, err := expr.Extractor()
			require.NoError(t, err)
			streamExtractor := extractor.ForStream(labels.FromStrings("app", "foo", "trace", "tstream"))

			// Run two rounds, so the second round exercises the stages with the state that the first
			// left, such as warm field caches.
			for range 2 {
				for _, line := range tt.lines {
					ref := processInFreshBuffer(streamExtractor, line)
					runtime.GC()
					require.Nil(t, ref.Value(), "line %q", line)
				}
			}
		})
	}
}

// TestStreamSampleExtractor_StructuredMetadataMangling checks that no stage of a query uses the
// structured metadata after Process returns. The caller can overwrite the memory of the metadata
// right after.
//
// The test overwrites the memory after each call, then reads the sample. The sample must match the
// one that a second extractor yields for metadata that never changes.
//
// The test covers the stages that the query shapes use. A new stage that reads a label needs a
// shape in the table.
func TestStreamSampleExtractor_StructuredMetadataMangling(t *testing.T) {
	const (
		jsonLine   = `{"msg":"hello world AAAA","level":"parsed","app":"json-app"}`
		logfmtLine = `msg="hello world AAAA" level=parsed app=logfmt-app`
	)

	tests := []struct {
		query string
		line  string
	}{
		{query: `count_over_time({app="foo"} [1m])`},
		{query: `sum(count_over_time({app="foo"} [1m]))`},
		{query: `sum by (app) (count_over_time({app="foo"} |= "AAAA" [1m]))`},
		{query: `sum by (level) (count_over_time({app="foo"} [1m]))`},
		{query: `sum by (level, trace_id) (count_over_time({app="foo"} [1m]))`},
		{query: `sum without (trace_id) (count_over_time({app="foo"} [1m]))`},
		{query: `sum by (app, app_extracted) (count_over_time({app="foo"} [1m]))`},
		{query: `sum by (__error__, __error_details__) (count_over_time({app="foo"} [1m]))`},
		{query: `count_over_time({app="foo"} | __error__="" [1m])`},
		{query: `count_over_time({app="foo"} | level="error" [1m])`},
		{query: `count_over_time({app="foo"} | level=~"err.*" [1m])`},
		{query: `count_over_time({app="foo"} | size > 3 [1m])`},
		{query: `count_over_time({app="foo"} |= "AAAA" | level="error" [1m])`},
		{query: `sum_over_time({app="foo"} | unwrap size [1m])`},
		{query: `sum by (__error__, __error_details__) (sum_over_time({app="foo"} | unwrap size [1m]))`},
		{query: `sum_over_time({app="foo"} | unwrap bytes(size) [1m])`},
		{query: `sum by (__error__, __error_details__) (sum_over_time({app="foo"} | unwrap duration(size) [1m]))`},
		{query: `count_over_time({app="foo"} | label_format x=level [1m])`},
		{query: `count_over_time({app="foo"} | label_format level=trace_id [1m])`},
		{query: `sum by (t) (count_over_time({app="foo"} | label_format t="{{ .trace_id | trunc 4 }}" [1m]))`},
		{query: `sum by (l) (count_over_time({app="foo"} | label_format l="{{ .level | upper }}" [1m]))`},
		{query: `count_over_time({app="foo"} | line_format "{{ .trace_id }} {{ .level }}" [1m])`},
		{query: `sum by (m) (count_over_time({app="foo"} | line_format "{{ .trace_id }}" | pattern "<m>" [1m]))`},
		{query: `count_over_time({app="foo"} | drop trace_id [1m])`},
		{query: `count_over_time({app="foo"} | drop level="error" [1m])`},
		{query: `count_over_time({app="foo"} | keep level [1m])`},
		{query: `count_over_time({app="foo"} | json [1m])`},
		{query: `sum by (level, msg) (count_over_time({app="foo"} | json [1m]))`},
		{query: `count_over_time({app="foo"} | json | level="error" [1m])`},
		{query: `sum by (level, msg) (count_over_time({app="foo"} | logfmt [1m]))`, line: logfmtLine},
		{query: `count_over_time({app="foo"} | logfmt | level="error" [1m])`, line: logfmtLine},
		{query: `approx_count_distinct(trace_id, {app="foo"} [1m])`},
		{query: `approx_count_distinct(trace_id, {app="foo"} [1m]) by (level)`},
	}

	for _, tt := range tests {
		t.Run(tt.query+" does not use the structured metadata after Process returns", func(t *testing.T) {
			newStreamExtractor := func() log.StreamSampleExtractor {
				expr, err := syntax.ParseSampleExpr(tt.query)
				require.NoError(t, err)
				extractor, err := expr.Extractor()
				require.NoError(t, err)
				return extractor.ForStream(labels.FromStrings("app", "foo"))
			}
			unchanged, mangled := newStreamExtractor(), newStreamExtractor()

			line := tt.line
			if line == "" {
				line = jsonLine
			}

			input := log.UnsafeBytes{UnsafeData: []byte(line)}

			scratch := labels.NewScratchBuilder(0)
			var metadata labels.Labels

			// Run two rounds, so the second round exercises the stages with the state that the first
			// left, such as cached results.
			for round := range 2 {
				for _, pairs := range structuredMetadataRows {
					wantSample, wantOK := unchanged.Process(1, input, log.UnsafeLabels{UnsafeData: labels.FromStrings(pairs...)})

					scratch.Reset()
					for i := 0; i < len(pairs); i += 2 {
						scratch.Add(pairs[i], pairs[i+1])
					}
					scratch.Sort()
					scratch.Overwrite(&metadata)
					gotSample, gotOK := mangled.Process(1, input, log.UnsafeLabels{UnsafeData: metadata})
					seen := metadata

					// Overwrite the memory behind metadata with letters. With stringlabels, the new labels
					// have the same size as the old ones, so Overwrite reuses the memory of the scratch
					// builder.
					scratch.Reset()
					metadata.Range(func(l labels.Label) {
						scratch.Add(strings.Repeat("Z", len(l.Name)), strings.Repeat("Z", len(l.Value)))
					})
					scratch.Overwrite(&metadata)
					require.Equal(t, metadata.String(), seen.String(), "the overwrite must change the memory that the extractor saw")

					require.Equal(t, describeSample(wantSample, wantOK), describeSample(gotSample, gotOK), "round %d, metadata %v", round, pairs)
				}
			}
		})
	}
}

// TestStreamPipeline_StructuredMetadataMangling checks that no stage of a pipeline uses the
// structured metadata after Process or ProcessString returns, and that the returned labels do not
// alias it. The caller can overwrite the memory of the metadata once it has finished with the
// returned line.
//
// The test copies the returned line, then overwrites the memory, then reads the labels. The line
// and the labels must match the ones that a second pipeline yields for metadata that never
// changes. The test does not read the returned line after the overwrite, because the line can
// alias the metadata.
//
// The test covers the stages that the queries use. A new stage that reads a label needs a query in
// the table.
func TestStreamPipeline_StructuredMetadataMangling(t *testing.T) {
	const jsonLine = `{"msg":"hello world AAAA","level":"parsed","app":"json-app"}`

	queries := []string{
		`{app="foo"}`,
		`{app="foo"} | level="error"`,
		`{app="foo"} | line_format "{{ .trace_id }}"`,
		`{app="foo"} | line_format "{{ .trace_id }} {{ .level }}"`,
		`{app="foo"} | line_format "{{ .trace_id }}" | pattern "<m>"`,
		`{app="foo"} | label_format t="{{ .trace_id | trunc 4 }}"`,
		`{app="foo"} | drop trace_id`,
		`{app="foo"} | json | level="error"`,
	}

	for _, query := range queries {
		for _, entryPoint := range []string{"Process", "ProcessString"} {
			t.Run(query+" does not use the structured metadata after "+entryPoint+" returns", func(t *testing.T) {
				newStreamPipeline := func() log.StreamPipeline {
					expr, err := syntax.ParseLogSelector(query, true)
					require.NoError(t, err)
					pipeline, err := expr.Pipeline()
					require.NoError(t, err)
					return pipeline.ForStream(labels.FromStrings("app", "foo"))
				}
				unchanged, mangled := newStreamPipeline(), newStreamPipeline()

				process := func(sp log.StreamPipeline, metadata labels.Labels) (string, log.LabelsResult, bool) {
					if entryPoint == "ProcessString" {
						line, lr, ok := sp.ProcessString(1, jsonLine, log.UnsafeLabels{UnsafeData: metadata})
						return strings.Clone(line), lr, ok
					}
					line, lr, ok := sp.Process(1, log.UnsafeBytes{UnsafeData: []byte(jsonLine)}, log.UnsafeLabels{UnsafeData: metadata})
					return line.SafeCopyString(), lr, ok
				}

				scratch := labels.NewScratchBuilder(0)
				var metadata labels.Labels

				// Run two rounds, so the second round exercises the stages with the state that the first
				// left, such as cached results.
				for round := range 2 {
					for _, pairs := range structuredMetadataRows {
						wantLine, wantLabels, wantOK := process(unchanged, labels.FromStrings(pairs...))

						scratch.Reset()
						for i := 0; i < len(pairs); i += 2 {
							scratch.Add(pairs[i], pairs[i+1])
						}
						scratch.Sort()
						scratch.Overwrite(&metadata)
						gotLine, gotLabels, gotOK := process(mangled, metadata)
						seen := metadata

						// Overwrite the memory behind metadata with letters. With stringlabels, the new labels
						// have the same size as the old ones, so Overwrite reuses the memory of the scratch
						// builder.
						scratch.Reset()
						metadata.Range(func(l labels.Label) {
							scratch.Add(strings.Repeat("Z", len(l.Name)), strings.Repeat("Z", len(l.Value)))
						})
						scratch.Overwrite(&metadata)
						require.Equal(t, metadata.String(), seen.String(), "the overwrite must change the memory that the pipeline saw")

						require.Equal(t, wantLine, gotLine, "round %d, metadata %v", round, pairs)
						require.Equal(t,
							describeSample(log.ExtractedSample{Labels: wantLabels}, wantOK),
							describeSample(log.ExtractedSample{Labels: gotLabels}, gotOK),
							"round %d, metadata %v", round, pairs)
					}
				}
			})
		}
	}
}

// extractedSample is a sample that a test can compare. It holds the labels as rendered strings.
type extractedSample struct {
	OK        bool
	ValueBits uint64
	Labels    string
	Stream    string
	Metadata  string
	Parsed    string
}

// describeSample renders sample as an extractedSample. It reads the memory of the labels during
// the call.
func describeSample(sample log.ExtractedSample, ok bool) extractedSample {
	if !ok {
		return extractedSample{}
	}
	return extractedSample{
		OK:        true,
		ValueBits: math.Float64bits(sample.Value),
		Labels:    sample.Labels.String(),
		Stream:    sample.Labels.Stream().String(),
		Metadata:  sample.Labels.StructuredMetadata().String(),
		Parsed:    sample.Labels.Parsed().String(),
	}
}
