package logqltest

import (
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logproto"
)

func TestStreamsParser(t *testing.T) {
	t.Run("parse a log stream with repeats and structured metadata", func(t *testing.T) {
		s := newStreamsParser()
		require.NoError(t, s.parse(`{app="foo"} "value={{.i}}" @ 0s [repeat every 10s for 3] [metadata lvl="info"]`))

		streams := s.get()
		require.Len(t, streams, 1)
		require.Equal(t, `{app="foo"}`, streams[0].Labels)

		entries := streams[0].Entries
		require.Len(t, entries, 3)
		for i, e := range entries {
			require.Equal(t, epoch.Add(time.Duration(i)*10*time.Second).UnixNano(), e.Timestamp.UnixNano())
			require.Equal(t, "value="+strconv.Itoa(i), e.Line)
			require.Equal(t, `{lvl="info"}`, logproto.FromLabelAdaptersToLabels(e.StructuredMetadata).String())
		}

		// Entries for the same stream labels accumulate; a missing timestamp is an error.
		require.NoError(t, s.parse(`{app="foo"} "extra" @ 100s`))
		require.Len(t, s.get()[0].Entries, 4)
		require.Error(t, s.parse(`{app="foo"} "no timestamp"`))
	})

	t.Run("selectors that differ only in label order load into one canonical stream", func(t *testing.T) {
		s := newStreamsParser()
		require.NoError(t, s.parse(`{app="foo", env="prod"} "x" @ 0s`))
		require.NoError(t, s.parse(`{env="prod", app="foo"} "y" @ 10s`))

		streams := s.get()
		require.Len(t, streams, 1)
		require.Equal(t, `{app="foo", env="prod"}`, streams[0].Labels)
		require.Len(t, streams[0].Entries, 2)
	})

	t.Run("a backtick raw log line keeps its double quotes", func(t *testing.T) {
		bt := "`"
		s := newStreamsParser()
		require.NoError(t, s.parse(`{app="foo"} `+bt+`{"level":"info","n":1}`+bt+` @ 0s`))

		streams := s.get()
		require.Len(t, streams, 1)
		require.Len(t, streams[0].Entries, 1)
		require.Equal(t, `{"level":"info","n":1}`, streams[0].Entries[0].Line)
	})
}

func TestSplitStreamLabels(t *testing.T) {
	sel, rest, err := splitStreamLabels(`{app="foo", env="prod"} "line" @ 0s`)
	require.NoError(t, err)
	require.Equal(t, `{app="foo", env="prod"}`, sel)
	require.Equal(t, ` "line" @ 0s`, rest)

	_, _, err = splitStreamLabels(`no brace "x"`)
	require.Error(t, err)

	_, _, err = splitStreamLabels(`{unterminated "x"`)
	require.Error(t, err)
}

func TestSplitQuoted(t *testing.T) {
	bt := "`" // a backtick, awkward to embed in Go string literals
	for name, tc := range map[string]struct {
		in       string
		wantText string
		wantRest string
		wantErr  bool
	}{
		"double quoted":                     {in: ` "hello world" @ 0s`, wantText: "hello world", wantRest: " @ 0s"},
		"backtick raw":                      {in: " " + bt + "raw line" + bt + " @ 0s", wantText: "raw line", wantRest: " @ 0s"},
		"backtick keeps double quotes":      {in: " " + bt + `{"a":"b"}` + bt + " @ 0s", wantText: `{"a":"b"}`, wantRest: " @ 0s"},
		"double quotes stop at inner quote": {in: ` "a"b`, wantText: "a", wantRest: "b"},
		"double quotes keep a backtick":     {in: ` "a` + bt + `b" @ 0s`, wantText: "a" + bt + "b", wantRest: " @ 0s"},
		"first delimiter wins":              {in: ` "x" ` + bt + "y" + bt, wantText: "x", wantRest: " " + bt + "y" + bt},
		"missing quote":                     {in: ` no quote here`, wantErr: true},
		"unterminated double quote":         {in: ` "unterminated`, wantErr: true},
		"unterminated backtick":             {in: " " + bt + "unterminated", wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			text, rest, err := splitQuoted(tc.in)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantText, text)
			require.Equal(t, tc.wantRest, rest)
		})
	}
}

func TestParseMetadata(t *testing.T) {
	// No metadata at the head: rest is returned unchanged.
	md, rest, err := parseMetadata(`[repeat every 10s for 3]`)
	require.NoError(t, err)
	require.Nil(t, md)
	require.Equal(t, `[repeat every 10s for 3]`, rest)

	// A metadata block at the head is parsed and consumed from rest.
	md, rest, err = parseMetadata(`[metadata detected_level="error" "svc name"="api"] rest`)
	require.NoError(t, err)
	require.Equal(t, []logproto.LabelAdapter{
		{Name: "detected_level", Value: "error"},
		{Name: "svc name", Value: "api"},
	}, md)
	require.Equal(t, ` rest`, rest)

	// Malformed or empty metadata is rejected, not silently dropped, and every message names the
	// clause it was reading.
	_, _, err = parseMetadata(`[metadata trace_id=abc]`) // unquoted value
	require.ErrorContains(t, err, `[metadata ...]: invalid "trace_id=abc"`)
	_, _, err = parseMetadata(`[metadata k="v" junk]`) // stray token
	require.ErrorContains(t, err, `[metadata ...]: invalid `)
	_, _, err = parseMetadata(`[metadata ]`) // empty block
	require.ErrorContains(t, err, `[metadata ...]: block is empty`)
	_, _, err = parseMetadata(`[metadata ""="v"]`) // empty key
	require.ErrorContains(t, err, `[metadata ...]: empty key in `)
}

func TestStreamsParser_RejectsMalformedDirectives(t *testing.T) {
	for name, line := range map[string]string{
		"unterminated repeat":                `{app="foo"} "x" @ 0s [repeat every 10s for 19`,
		"typo'd repeat keyword":              `{app="foo"} "x" @ 0s [repaet every 10s for 19]`,
		"non-integer repeat count":           `{app="foo"} "x" @ 0s [repeat every 10s for 5.5]`,
		"unquoted metadata value":            `{app="foo"} "x" @ 0s [metadata trace_id=abc]`,
		"stray trailing tokens":              `{app="foo"} "x" @ 0s trailing junk`,
		"trailing junk after a valid clause": `{app="foo"} "x" @ 0s [repeat every 10s for 3] junk`,
		"invalid repeat step":                `{app="foo"} "x" @ 0s [repeat every 1x for 3]`,
		"repeat count overflow":              `{app="foo"} "x" @ 0s [repeat every 10s for 99999999999999999999]`,
		"zero repeat count":                  `{app="foo"} "x" @ 0s [repeat every 10s for 0]`,
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, newStreamsParser().parse(line))
		})
	}

	// A well-formed directive still loads the full set of entries.
	s := newStreamsParser()
	require.NoError(t, s.parse(`{app="foo"} "x" @ 0s [repeat every 10s for 19]`))
	require.Len(t, s.get()[0].Entries, 19)
}

func TestParseEval(t *testing.T) {
	cmd, err := parseEval(`eval instant at 60s sum(rate({app="foo"}[1m]))`)
	require.NoError(t, err)
	require.Equal(t, evalInstant, cmd.mode)
	require.Equal(t, time.Minute, cmd.ts)
	require.Equal(t, `sum(rate({app="foo"}[1m]))`, cmd.query)

	cmd, err = parseEval(`eval range from 0 to 10m step 1m count_over_time({app="foo"}[1m])`)
	require.NoError(t, err)
	require.Equal(t, evalRange, cmd.mode)
	require.Equal(t, time.Duration(0), cmd.start)
	require.Equal(t, 10*time.Minute, cmd.end)
	require.Equal(t, time.Minute, cmd.step)
	require.Equal(t, `count_over_time({app="foo"}[1m])`, cmd.query)

	cmd, err = parseEval(`eval select from 0 to 10m forward {app="foo"}`)
	require.NoError(t, err)
	require.Equal(t, evalSelect, cmd.mode)
	require.Equal(t, time.Duration(0), cmd.start)
	require.Equal(t, 10*time.Minute, cmd.end)
	require.Equal(t, 10*time.Minute, cmd.step)
	require.Equal(t, logproto.FORWARD, cmd.direction)
	require.Equal(t, `{app="foo"}`, cmd.query)

	_, err = parseEval(`eval sideways at 0s foo`)
	require.Error(t, err)

	_, err = parseEval(`eval instant garbage`)
	require.Error(t, err)

	// A non-positive range step would silently collapse the window to a single point.
	_, err = parseEval(`eval range from 0 to 10m step 0s count_over_time({app="foo"}[1m])`)
	require.Error(t, err)

	// A backwards range (end before start) would produce an empty step window.
	_, err = parseEval(`eval range from 10s to 0s step 1s count_over_time({app="foo"}[1m])`)
	require.Error(t, err)

	// An empty or backwards select window has no valid step to derive.
	_, err = parseEval(`eval select from 10s to 10s forward {app="foo"}`)
	require.Error(t, err)
	_, err = parseEval(`eval select from 10s to 0s forward {app="foo"}`)
	require.Error(t, err)
}

func TestParseEval_SelectDirection(t *testing.T) {
	for name, tc := range map[string]struct {
		line      string
		direction logproto.Direction
		query     string
	}{
		"forward":          {`eval select from 0 to 10m forward {app="foo"}`, logproto.FORWARD, `{app="foo"}`},
		"backward":         {`eval select from 0 to 10m backward {app="foo"}`, logproto.BACKWARD, `{app="foo"}`},
		"case insensitive": {`eval select from 0 to 10m BackWard {app="foo"}`, logproto.BACKWARD, `{app="foo"}`},
		"pipeline follows": {`eval select from 0 to 10m backward {app="foo"} |= "x" | logfmt`, logproto.BACKWARD, `{app="foo"} |= "x" | logfmt`},
		"extra whitespace": {`eval select from 0 to 10m   backward   {app="foo"}`, logproto.BACKWARD, `{app="foo"}`},
		// The direction is the token before the query, so the same word inside the query is
		// query text.
		"direction word inside the query": {`eval select from 0 to 10m forward {app="foo"} |= "backward"`, logproto.FORWARD, `{app="foo"} |= "backward"`},
	} {
		t.Run(name, func(t *testing.T) {
			cmd, err := parseEval(tc.line)
			require.NoError(t, err)
			require.Equal(t, evalSelect, cmd.mode)
			require.Equal(t, tc.direction, cmd.direction)
			require.Equal(t, tc.query, cmd.query)
		})
	}

	// The direction is required: a select line without one, or with a misspelled one, must be
	// rejected rather than have the stray text folded into the query.
	for name, line := range map[string]string{
		"missing":             `eval select from 0 to 10m {app="foo"}`,
		"misspelled":          `eval select from 0 to 10m backwards {app="foo"}`,
		"unknown word":        `eval select from 0 to 10m sideways {app="foo"}`,
		"direction, no query": `eval select from 0 to 10m backward`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseEval(line)
			require.ErrorContains(t, err, "malformed 'eval select'")
		})
	}

	// A metric query has no line order, so instant and range take no direction: one written there
	// stays part of the query text, where LogQL rejects it.
	cmd, err := parseEval(`eval instant at 60s backward count_over_time({app="foo"}[1m])`)
	require.NoError(t, err)
	require.Equal(t, `backward count_over_time({app="foo"}[1m])`, cmd.query)
	require.Equal(t, logproto.FORWARD, cmd.direction)
}

func TestParseLimits_ShouldReadEachKnownLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		line string
		want evalLimits
	}{
		"max_query_series":              {line: `limits max_query_series=5`, want: evalLimits{maxQuerySeries: 5}},
		"max_query_intermediate_series": {line: `limits max_query_intermediate_series=6`, want: evalLimits{maxQueryIntermediateSeries: 6}},
		"both, in either order":         {line: `limits max_query_intermediate_series=6 max_query_series=5`, want: evalLimits{maxQuerySeries: 5, maxQueryIntermediateSeries: 6}},
	} {
		t.Run(name, func(t *testing.T) {
			limits, err := parseLimits(tc.line)
			require.NoError(t, err)
			require.Equal(t, tc.want, limits)
		})
	}
}

func TestParseLimits_ShouldRejectAMalformedDirective(t *testing.T) {
	for name, tc := range map[string]struct {
		line    string
		wantErr string
	}{
		"no pairs":                     {line: `limits`, wantErr: "requires at least one"},
		"unknown key":                  {line: `limits max_query_serie=5`, wantErr: `unknown limit "max_query_serie"`},
		"unknown key with a bad value": {line: `limits nope=x`, wantErr: `unknown limit "nope"`},
		"repeated key":                 {line: `limits max_query_series=5 max_query_series=6`, wantErr: "duplicate limit"},
		"repeated intermediate key":    {line: `limits max_query_intermediate_series=5 max_query_intermediate_series=6`, wantErr: "duplicate limit"},
		"zero intermediate":            {line: `limits max_query_intermediate_series=0`, wantErr: "must be a positive integer"},
		"no value":                     {line: `limits max_query_series`, wantErr: "expected <key>=<value>"},
		"no key":                       {line: `limits =5`, wantErr: "expected <key>=<value>"},
		"empty value":                  {line: `limits max_query_series=`, wantErr: "must be a positive integer"},
		"not an integer":               {line: `limits max_query_series=5.5`, wantErr: "must be a positive integer"},
		"zero":                         {line: `limits max_query_series=0`, wantErr: "must be a positive integer"},
		"negative":                     {line: `limits max_query_series=-1`, wantErr: "must be a positive integer"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseLimits(tc.line)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestExpectationsParser(t *testing.T) {
	t.Run("fail with msg qualifier", func(t *testing.T) {
		p := newExpectationsParser()
		require.NoError(t, p.parse("expect fail msg: boom happened"))
		exp := p.get()
		require.Equal(t, &failExpectation{failMsg, "boom happened"}, exp.fail)
	})

	t.Run("scalar", func(t *testing.T) {
		p := newExpectationsParser()
		require.NoError(t, p.parse("3.5"))
		exp := p.get()
		require.NotNil(t, exp.scalar)
		require.Equal(t, 3.5, *exp.scalar)
	})

	t.Run("series with a gap", func(t *testing.T) {
		p := newExpectationsParser()
		require.NoError(t, p.parse(`{app="foo"} 1 2 3`))
		require.NoError(t, p.parse(`{app="bar"} _ 5`))
		exp := p.get()
		require.Len(t, exp.series, 2)
		require.Equal(t, `{app="foo"}`, exp.series[0].labels)
		require.Equal(t, []sample{{present: true, value: 1}, {present: true, value: 2}, {present: true, value: 3}}, exp.series[0].samples)
		require.Equal(t, `{app="bar"}`, exp.series[1].labels)
		require.Equal(t, []sample{{present: false}, {present: true, value: 5}}, exp.series[1].samples)
	})

	t.Run("expect ordered", func(t *testing.T) {
		p := newExpectationsParser()
		require.NoError(t, p.parse("expect ordered"))
		require.NoError(t, p.parse(`{app="a"} 1`))
		exp := p.get()
		require.True(t, exp.ordered)
		require.Len(t, exp.series, 1)
	})

	t.Run("expect empty", func(t *testing.T) {
		p := newExpectationsParser()
		require.NoError(t, p.parse("expect empty"))
		require.True(t, p.get().empty)
	})

	t.Run("fail with regex qualifier", func(t *testing.T) {
		p := newExpectationsParser()
		require.NoError(t, p.parse("expect fail regex: many-to-one.*explicit"))
		exp := p.get()
		require.Equal(t, &failExpectation{failRegex, "many-to-one.*explicit"}, exp.fail)
	})

	t.Run("bare fail is allowed, a typo'd qualifier is not", func(t *testing.T) {
		require.NoError(t, newExpectationsParser().parse("expect fail"))
		require.Error(t, newExpectationsParser().parse("expect fail mesg: typo"))
	})

	t.Run("fail qualifier without text is rejected", func(t *testing.T) {
		// An empty qualifier would silently match any error.
		require.Error(t, newExpectationsParser().parse("expect fail msg:"))
		require.Error(t, newExpectationsParser().parse("expect fail regex:"))
	})

	t.Run("invalid scalar line is rejected", func(t *testing.T) {
		require.Error(t, newExpectationsParser().parse("not-a-number"))
	})

	t.Run("unrecognized expect annotation is rejected", func(t *testing.T) {
		require.Error(t, newExpectationsParser().parse("expect sorted"))
	})

	t.Run("skip marks one stack's values as not compared", func(t *testing.T) {
		p := newExpectationsParser()
		require.NoError(t, p.parse(`skip values-comparison on "`+queryFrontendShardTimestampFirstStackName+`"`))
		require.NoError(t, p.parse(`{app="a"} 1`))
		exp := p.get()
		require.True(t, exp.isValueComparisonSkipped[queryFrontendShardTimestampFirstStackName])
		require.False(t, exp.isValueComparisonSkipped[directTimestampFirstStackName])
	})

	t.Run("skip directives accumulate across stacks", func(t *testing.T) {
		p := newExpectationsParser()
		require.NoError(t, p.parse(`skip values-comparison on "`+directTimestampFirstStackName+`"`))
		require.NoError(t, p.parse(`skip values-comparison on "`+queryFrontendShardTimestampFirstStackName+`"`))
		exp := p.get()
		require.True(t, exp.isValueComparisonSkipped[directTimestampFirstStackName])
		require.True(t, exp.isValueComparisonSkipped[queryFrontendShardTimestampFirstStackName])
	})

	t.Run("skip with unknown target is rejected", func(t *testing.T) {
		require.ErrorContains(t, newExpectationsParser().parse(`skip series on "`+directTimestampFirstStackName+`"`), "unsupported skip target")
	})

	t.Run("skip with unknown stack is rejected", func(t *testing.T) {
		// A typo would otherwise silently skip nothing.
		require.ErrorContains(t, newExpectationsParser().parse(`skip values-comparison on "nope"`), "unknown stack")
	})

	t.Run("malformed skip directive is rejected", func(t *testing.T) {
		// Missing `on`, or an unquoted stack name.
		require.ErrorContains(t, newExpectationsParser().parse(`skip values-comparison "`+directTimestampFirstStackName+`"`), "invalid skip directive")
		require.ErrorContains(t, newExpectationsParser().parse(`skip values-comparison on `+directTimestampFirstStackName), "invalid skip directive")
	})

	t.Run("values-toleration sets one stack's tolerance", func(t *testing.T) {
		p := newExpectationsParser()
		require.NoError(t, p.parse(`expect values-toleration 0.02 on "`+queryFrontendShardTimestampFirstStackName+`"`))
		require.NoError(t, p.parse(`{app="a"} 1`))
		exp := p.get()
		require.Equal(t, 0.02, exp.valuesToleration[queryFrontendShardTimestampFirstStackName])
		require.NotContains(t, exp.valuesToleration, directTimestampFirstStackName)
	})

	t.Run("values-toleration directives accumulate across stacks", func(t *testing.T) {
		p := newExpectationsParser()
		require.NoError(t, p.parse(`expect values-toleration 0.01 on "`+directTimestampFirstStackName+`"`))
		require.NoError(t, p.parse(`expect values-toleration 0.02 on "`+queryFrontendShardTimestampFirstStackName+`"`))
		exp := p.get()
		require.Equal(t, 0.01, exp.valuesToleration[directTimestampFirstStackName])
		require.Equal(t, 0.02, exp.valuesToleration[queryFrontendShardTimestampFirstStackName])
	})

	t.Run("values-toleration with unknown stack is rejected", func(t *testing.T) {
		require.ErrorContains(t, newExpectationsParser().parse(`expect values-toleration 0.02 on "nope"`), "unknown stack")
	})

	t.Run("values-toleration with a non-positive, non-finite, or non-numeric value is rejected", func(t *testing.T) {
		require.ErrorContains(t, newExpectationsParser().parse(`expect values-toleration 0 on "`+directTimestampFirstStackName+`"`), "must be a positive, finite number")
		require.ErrorContains(t, newExpectationsParser().parse(`expect values-toleration -0.01 on "`+directTimestampFirstStackName+`"`), "must be a positive, finite number")
		require.ErrorContains(t, newExpectationsParser().parse(`expect values-toleration abc on "`+directTimestampFirstStackName+`"`), "must be a positive, finite number")
		require.ErrorContains(t, newExpectationsParser().parse(`expect values-toleration NaN on "`+directTimestampFirstStackName+`"`), "must be a positive, finite number")
		require.ErrorContains(t, newExpectationsParser().parse(`expect values-toleration Inf on "`+directTimestampFirstStackName+`"`), "must be a positive, finite number")
	})

	t.Run("malformed values-toleration directive is rejected", func(t *testing.T) {
		// Missing `on`, or an unquoted stack name.
		require.ErrorContains(t, newExpectationsParser().parse(`expect values-toleration 0.02 "`+directTimestampFirstStackName+`"`), "invalid values-toleration directive")
		require.ErrorContains(t, newExpectationsParser().parse(`expect values-toleration 0.02 on `+directTimestampFirstStackName), "invalid values-toleration directive")
	})

	t.Run("a stack cannot both skip values-comparison and have a toleration", func(t *testing.T) {
		// skip, then toleration, on the same stack.
		p := newExpectationsParser()
		require.NoError(t, p.parse(`skip values-comparison on "`+directTimestampFirstStackName+`"`))
		require.ErrorContains(t, p.parse(`expect values-toleration 0.02 on "`+directTimestampFirstStackName+`"`), "cannot also set a toleration")

		// toleration, then skip, on the same stack.
		p = newExpectationsParser()
		require.NoError(t, p.parse(`expect values-toleration 0.02 on "`+directTimestampFirstStackName+`"`))
		require.ErrorContains(t, p.parse(`skip values-comparison on "`+directTimestampFirstStackName+`"`), "cannot also skip values-comparison")
	})

	t.Run("duplicate values-toleration directive for the same stack is rejected", func(t *testing.T) {
		p := newExpectationsParser()
		require.NoError(t, p.parse(`expect values-toleration 0.02 on "`+directTimestampFirstStackName+`"`))
		require.ErrorContains(t, p.parse(`expect values-toleration 0.03 on "`+directTimestampFirstStackName+`"`), "duplicate values-toleration directive")
	})

	t.Run("skip and values-toleration on different stacks both apply", func(t *testing.T) {
		p := newExpectationsParser()
		require.NoError(t, p.parse(`skip values-comparison on "`+directTimestampFirstStackName+`"`))
		require.NoError(t, p.parse(`expect values-toleration 0.02 on "`+queryFrontendShardTimestampFirstStackName+`"`))
		exp := p.get()
		require.True(t, exp.isValueComparisonSkipped[directTimestampFirstStackName])
		require.Equal(t, 0.02, exp.valuesToleration[queryFrontendShardTimestampFirstStackName])
	})
}

func TestExpectationsValidate(t *testing.T) {
	scalar := 1.0
	series := []expectedSeries{{labels: `{a="b"}`, samples: []sample{{present: true, value: 1}}}}
	streams := []expectedStream{{labels: `{a="b"}`, entries: []expectedLogEntry{{ts: 0, line: "x"}}}}

	// Valid: exactly one result kind (plus ordered alongside series).
	require.NoError(t, expectations{scalar: &scalar}.validate())
	require.NoError(t, expectations{series: series}.validate())
	require.NoError(t, expectations{streams: streams}.validate())
	require.NoError(t, expectations{empty: true}.validate())
	require.NoError(t, expectations{fail: &failExpectation{}}.validate())
	require.NoError(t, expectations{ordered: true, series: series}.validate())

	// Invalid: no expectation, conflicting kinds, or `expect ordered` without series.
	require.Error(t, expectations{}.validate())
	require.Error(t, expectations{fail: &failExpectation{}, series: series}.validate())
	require.Error(t, expectations{scalar: &scalar, series: series}.validate())
	require.Error(t, expectations{empty: true, series: series}.validate())
	require.Error(t, expectations{series: series, streams: streams}.validate())
	require.Error(t, expectations{ordered: true}.validate())
	require.Error(t, expectations{ordered: true, scalar: &scalar}.validate()) // ordered needs series
}

func parseExpectations(lines ...string) (expectations, error) {
	p := newExpectationsParser()
	for _, line := range lines {
		if err := p.parse(line); err != nil {
			return expectations{}, err
		}
	}
	return p.get(), p.get().validate()
}

func TestExpectationsParser_ScopedFail(t *testing.T) {
	for name, tc := range map[string]struct {
		lines []string
		want  map[failExpectation][]string
	}{
		"group with msg": {
			lines: []string{`expect fail on direct msg: boom`, `{} 3`},
			want:  map[failExpectation][]string{{failMsg, "boom"}: stacksInGroup("direct")},
		},
		"group with regex": {
			lines: []string{`expect fail on sharded regex: bo+m$`, `{} 3`},
			want:  map[failExpectation][]string{{failRegex, "bo+m$"}: stacksInGroup("sharded")},
		},
		"no qualifier": {
			lines: []string{`expect fail on unsharded`, `{} 3`},
			want:  map[failExpectation][]string{{failAny, ""}: stacksInGroup("unsharded")},
		},
		"exact name": {
			lines: []string{`expect fail on "direct (dataobj)" msg: boom`, `{} 3`},
			want:  map[failExpectation][]string{{failMsg, "boom"}: {directDataObjStackName}},
		},
		"one direct stack beside a scalar": {
			lines: []string{`expect fail on "direct (dataobj)"`, `3`},
			want:  map[failExpectation][]string{{failAny, ""}: {directDataObjStackName}},
		},
		"scoped lines cover every stack": {
			lines: []string{`expect fail on direct msg: a`, `expect fail on query-frontend msg: b`},
			want: map[failExpectation][]string{
				{failMsg, "a"}: stacksInGroup("direct"),
				{failMsg, "b"}: stacksInGroup("query-frontend"),
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			exp, err := parseExpectations(tc.lines...)
			require.NoError(t, err)

			got := map[failExpectation][]string{}
			for _, stack := range stackNames {
				if fail, ok := exp.scopedFails[stack]; ok {
					got[fail] = append(got[fail], stack)
				}
			}
			require.Equal(t, tc.want, got)
		})
	}
}

func TestExpectations_ForStack(t *testing.T) {
	exp, err := parseExpectations(`expect fail msg: b`, `expect fail on direct msg: a`)
	require.NoError(t, err)

	require.Equal(t, expectations{fail: &failExpectation{failMsg, "a"}}, exp.forStack(directDataObjStackName))
	require.Equal(t, expectations{fail: &failExpectation{failMsg, "b"}}, exp.forStack(queryFrontendShardDataObjStackName))
}

func TestExpectationsParser_FailTextKeepsAnUnknownStackName(t *testing.T) {
	exp, err := parseExpectations(`expect fail msg: boom on "nope"`)
	require.NoError(t, err)
	require.Equal(t, &failExpectation{failMsg, `boom on "nope"`}, exp.fail)
}

func TestExpectationsParser_RejectsScopedFailMistakes(t *testing.T) {
	for _, tc := range []struct {
		lines []string
		want  string
	}{
		{[]string{`expect fail on shraded msg: x`}, `unknown stack group "shraded"`},
		{[]string{`expect fail on Direct msg: x`}, `unknown stack group "Direct"`},
		{[]string{`expect fail on "direct (dataobjs)" msg: x`}, `unknown stack "direct (dataobjs)"`},
		{[]string{`expect fail on`}, `requires a stack`},
		{[]string{`expect fail on "direct (dataobj) msg: x`}, `unterminated stack name`},
		{[]string{`expect fail on direct (dataobj) msg: x`}, `unsupported`},
		{[]string{`expect fail on direct msg:`}, `requires a message substring`},
		{[]string{`expect fail on direct msg: a`, `expect fail on "direct (dataobj)" msg: b`}, `stack "direct (dataobj)" has two`},
		{[]string{`expect fail msg: a`, `expect fail msg: b`}, `two unscoped`},
		{[]string{`expect fail msg: x on "direct (dataobj)"`}, `put the stack before the message`},
		{[]string{`expect fail regex: x on "direct (dataobj)"`}, `put the stack before the message`},
		{[]string{`expect fail msg: x on sharded`}, `expect fail on sharded msg: <text>`},
		{[]string{`expect fail regex: (`}, `invalid regex`},
		{[]string{`expect fail on direct regex: (`}, `invalid regex`},
		{[]string{`expect fail on direct msg: x`}, `no expectation for stack`},
		{[]string{`expect fail on direct`, `expect fail on query-frontend`, `{} 3`}, `unscoped expectation is unused`},
		{[]string{`expect fail on direct`, `3`}, `unscoped expectation is unused`},
		{[]string{`expect fail on direct`, `expect values-toleration 0.02 on "direct (dataobj)"`, `{} 3`}, `values-toleration cannot apply`},
		{[]string{`expect fail on direct`, `skip values-comparison on "direct (dataobj)"`, `{} 3`}, `skip values-comparison cannot apply`},
		{[]string{`expect fail`, `expect values-toleration 0.02 on "direct (dataobj)"`}, `values-toleration cannot apply`},
	} {
		t.Run(strings.Join(tc.lines, "; "), func(t *testing.T) {
			_, err := parseExpectations(tc.lines...)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestExpectationsParser_ValueDirectivesAcceptGroups(t *testing.T) {
	exp, err := parseExpectations(`expect fail on unsharded`, `expect values-toleration 0.02 on sharded`, `{} 3`)
	require.NoError(t, err)
	require.Len(t, exp.valuesToleration, len(stacksInGroup("sharded")))
	for _, stack := range stacksInGroup("sharded") {
		require.Equal(t, 0.02, exp.valuesToleration[stack], stack)
	}

	exp, err = parseExpectations(`skip values-comparison on direct`, `{} 3`)
	require.NoError(t, err)
	require.Len(t, exp.isValueComparisonSkipped, len(stacksInGroup("direct")))
	for _, stack := range stacksInGroup("direct") {
		require.True(t, exp.isValueComparisonSkipped[stack], stack)
	}
}

func TestExpectationsParser_RejectsValueDirectiveMistakes(t *testing.T) {
	for _, tc := range []struct {
		lines []string
		want  string
	}{
		{[]string{`expect values-toleration 0.02 on shraded`}, `unknown stack group "shraded"`},
		{[]string{`skip values-comparison on shraded`}, `unknown stack group "shraded"`},
		{[]string{`expect values-toleration 0.02 on direct (dataobj)`}, `<stacks> is a group (direct, query-frontend, sharded, unsharded) or a quoted stack name`},
		{[]string{`skip values-comparison on direct (dataobj)`}, `<stacks> is a group (direct, query-frontend, sharded, unsharded) or a quoted stack name`},
		{[]string{`expect values-toleration 0.02 on sharded unsharded`}, `invalid values-toleration directive`},
		{[]string{`skip values-comparison on "direct (dataobj)" x`}, `invalid skip directive`},
		{[]string{`expect values-toleration 0.02 on direct`, `expect values-toleration 0.03 on "direct (dataobj)"`}, `duplicate values-toleration directive for stack "direct (dataobj)"`},
		{[]string{`skip values-comparison on direct`, `skip values-comparison on "direct (dataobj)"`}, `duplicate skip directive for stack "direct (dataobj)"`},
		{[]string{`skip values-comparison on "direct (dataobj)"`, `expect values-toleration 0.02 on direct`}, `stack "direct (dataobj)" already has values-comparison skipped`},
		{[]string{`expect fail on sharded`, `expect values-toleration 0.02 on sharded`, `{} 3`}, `values-toleration cannot apply`},
	} {
		t.Run(strings.Join(tc.lines, "; "), func(t *testing.T) {
			_, err := parseExpectations(tc.lines...)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestIsLogLine(t *testing.T) {
	require.True(t, isLogLine(`{app="foo"} "line" @ 10s`))
	require.True(t, isLogLine("{app=\"foo\"} `raw line` @ 10s"))
	require.False(t, isLogLine(`{app="foo"} 1 2 3`))
	require.False(t, isLogLine(`{app="foo"} _ 5`))
	require.False(t, isLogLine(`no braces`))
}

func TestParseLogLine(t *testing.T) {
	lbls, entry, err := parseLogLine(`{app="foo", env="prod"} "hello world" @ 90s`)
	require.NoError(t, err)
	require.Equal(t, `{app="foo", env="prod"}`, lbls.String())
	require.Equal(t, 90*time.Second, entry.ts)
	require.Equal(t, "hello world", entry.line)
	// Without a `[metadata ...]` clause the line asserts the entry carries no structured metadata.
	require.Equal(t, "{}", entry.metadata.String())

	// A backtick raw line keeps its double quotes.
	bt := "`"
	_, entry, err = parseLogLine(`{app="foo"} ` + bt + `{"a":"b"}` + bt + ` @ 0s`)
	require.NoError(t, err)
	require.Equal(t, `{"a":"b"}`, entry.line)

	_, _, err = parseLogLine(`{app="foo"} "line"`) // missing timestamp
	require.Error(t, err)

	_, _, err = parseLogLine(`{app="foo"} "line" @ 0s trailing junk`)
	require.Error(t, err)
}

func TestParseLogLine_Metadata(t *testing.T) {
	// A `[metadata ...]` clause is canonicalized to a sorted label set, so the order the pairs are
	// written in does not matter.
	lbls, entry, err := parseLogLine(`{app="foo", lvl="error"} "boom" @ 10s [metadata "svc name"="api" lvl="error"]`)
	require.NoError(t, err)
	require.Equal(t, `{app="foo", lvl="error"}`, lbls.String())
	require.Equal(t, 10*time.Second, entry.ts)
	require.Equal(t, "boom", entry.line)
	require.Equal(t, `{lvl="error", "svc name"="api"}`, entry.metadata.String())

	// An empty metadata value is significant: it asserts the key is present and empty.
	_, entry, err = parseLogLine(`{app="foo", lvl=""} "x" @ 0s [metadata lvl=""]`)
	require.NoError(t, err)
	require.Equal(t, `{lvl=""}`, entry.metadata.String())

	// A malformed clause is an error, not silently dropped.
	_, _, err = parseLogLine(`{app="foo"} "x" @ 0s [metadata lvl=error]`) // unquoted value
	require.Error(t, err)
	_, _, err = parseLogLine(`{app="foo"} "x" @ 0s [metadata ]`) // empty block
	require.Error(t, err)

	// The load-only `[repeat ...]` clause is not accepted on an expectation line.
	_, _, err = parseLogLine(`{app="foo"} "x" @ 0s [repeat every 10s for 3]`)
	require.ErrorContains(t, err, "unexpected content after log line")
}

func TestParseLogLine_Parsed(t *testing.T) {
	// Both clauses on one line: a categorized result keeps them apart from the stream labels.
	_, entry, err := parseLogLine(`{app="foo"} "boom" @ 10s [metadata trace_id="abc"] [parsed msg="boom" level="error"]`)
	require.NoError(t, err)
	require.Equal(t, `{trace_id="abc"}`, entry.metadata.String())
	require.Equal(t, `{level="error", msg="boom"}`, entry.parsed.String())

	// `[parsed ...]` stands alone, and without it a line asserts the entry has no parsed labels.
	_, entry, err = parseLogLine(`{app="foo"} "x" @ 0s [parsed level="error"]`)
	require.NoError(t, err)
	require.Equal(t, "{}", entry.metadata.String())
	require.Equal(t, `{level="error"}`, entry.parsed.String())

	// The clauses are ordered, metadata before parsed; the other way round is rejected rather than
	// silently dropping one.
	_, _, err = parseLogLine(`{app="foo"} "x" @ 0s [parsed level="error"] [metadata trace_id="abc"]`)
	require.ErrorContains(t, err, "unexpected content after log line")

	// A malformed clause is an error, and the message names the clause it was reading.
	_, _, err = parseLogLine(`{app="foo"} "x" @ 0s [parsed level=error]`) // unquoted value
	require.ErrorContains(t, err, `[parsed ...]: invalid "level=error"`)
	_, _, err = parseLogLine(`{app="foo"} "x" @ 0s [parsed ]`)
	require.ErrorContains(t, err, "[parsed ...]: block is empty")
}

func TestExpectationsParser_LogStreams(t *testing.T) {
	p := newExpectationsParser()
	require.NoError(t, p.parse(`{app="foo"} "1st" @ 0s`))
	require.NoError(t, p.parse(`{app="foo"} "2nd" @ 10s`))
	require.NoError(t, p.parse(`{app="bar"} "x" @ 5s`))
	exp := p.get()

	require.Len(t, exp.streams, 2)
	require.Equal(t, `{app="foo"}`, exp.streams[0].labels)
	require.Equal(t, []expectedLogEntry{
		{ts: 0, line: "1st", metadata: labels.EmptyLabels()},
		{ts: 10 * time.Second, line: "2nd", metadata: labels.EmptyLabels()},
	}, exp.streams[0].entries)
	require.Equal(t, `{app="bar"}`, exp.streams[1].labels)
	require.Equal(t, []expectedLogEntry{{ts: 5 * time.Second, line: "x", metadata: labels.EmptyLabels()}}, exp.streams[1].entries)

	// A malformed log line (missing timestamp) is surfaced, not silently dropped.
	require.Error(t, newExpectationsParser().parse(`{app="foo"} "no timestamp"`))
}

func TestExpectationsParser_LogStreamsWithMetadata(t *testing.T) {
	// Structured metadata joins the result label set, so an expected line repeats it in `{labels}`
	// and pins its category with the `[metadata ...]` clause.
	p := newExpectationsParser()
	require.NoError(t, p.parse(`{app="foo", lvl="error"} "boom" @ 0s [metadata lvl="error"]`))
	require.NoError(t, p.parse(`{app="foo", lvl="error"} "bang" @ 10s [metadata lvl="error"]`))
	exp := p.get()

	require.Len(t, exp.streams, 1)
	require.Equal(t, `{app="foo", lvl="error"}`, exp.streams[0].labels)
	require.Len(t, exp.streams[0].entries, 2)
	for _, e := range exp.streams[0].entries {
		require.Equal(t, `{lvl="error"}`, e.metadata.String())
	}
}

func TestParseSeriesLabels(t *testing.T) {
	// An empty-value label is preserved, so a test can assert a present-but-empty label distinctly
	// from an absent one (unlike stream labels, which syntax.ParseLabels normalizes with WithoutEmpty).
	present, err := parseSeriesLabels(`{app="a", age=""}`)
	require.NoError(t, err)
	require.Equal(t, `{age="", app="a"}`, present.String())

	absent, err := parseSeriesLabels(`{app="a"}`)
	require.NoError(t, err)
	require.Equal(t, `{app="a"}`, absent.String())
	require.NotEqual(t, present.String(), absent.String())

	empty, err := parseSeriesLabels(`{}`)
	require.NoError(t, err)
	require.Equal(t, `{}`, empty.String())
}

func TestParseSeriesLine(t *testing.T) {
	lbls, samples, err := parseSeriesLine(`{app="foo", env="prod"} 1 2 3`)
	require.NoError(t, err)
	require.Equal(t, `{app="foo", env="prod"}`, lbls.String())
	require.Equal(t, []sample{{present: true, value: 1}, {present: true, value: 2}, {present: true, value: 3}}, samples)

	lbls, samples, err = parseSeriesLine(`{} 5`)
	require.NoError(t, err)
	require.Equal(t, `{}`, lbls.String())
	require.Equal(t, []sample{{present: true, value: 5}}, samples)

	_, _, err = parseSeriesLine(`missing braces 1 2`)
	require.Error(t, err)

	_, _, err = parseSeriesLine(`{app="foo"}`) // no sample values
	require.Error(t, err)
}

func TestParseSamples(t *testing.T) {
	for name, tc := range map[string]struct {
		in   []string
		want []sample
	}{
		"single value": {
			in:   []string{"5"},
			want: []sample{{present: true, value: 5}},
		},
		"gap": {
			in:   []string{"_"},
			want: []sample{{present: false}},
		},
		"values with a gap": {
			in:   []string{"1", "_", "3"},
			want: []sample{{present: true, value: 1}, {present: false}, {present: true, value: 3}},
		},
		"incrementing expansion": {
			in:   []string{"2+3x2"},
			want: []sample{{present: true, value: 2}, {present: true, value: 5}, {present: true, value: 8}},
		},
		"constant expansion": {
			in:   []string{"4x3"},
			want: []sample{{present: true, value: 4}, {present: true, value: 4}, {present: true, value: 4}, {present: true, value: 4}},
		},
		"decrementing expansion": {
			in:   []string{"1-1x2"},
			want: []sample{{present: true, value: 1}, {present: true, value: 0}, {present: true, value: -1}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parseSamples(tc.in)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestParseSamples_SpecialValues(t *testing.T) {
	got, err := parseSamples([]string{"NaN", "+Inf", "-Inf"})
	require.NoError(t, err)
	require.Len(t, got, 3)
	require.True(t, math.IsNaN(got[0].value))
	require.True(t, math.IsInf(got[1].value, 1))
	require.True(t, math.IsInf(got[2].value, -1))
}

func TestParseSamples_RejectsMalformed(t *testing.T) {
	for name, tokens := range map[string][]string{
		"non-numeric value":        {"abc"},
		"non-integer repeat count": {"5x2.5"},
		"negative repeat count":    {"5x-1"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseSamples(tokens)
			require.Error(t, err)
		})
	}
}

func TestParseFloat(t *testing.T) {
	f, err := parseFloat("NaN")
	require.NoError(t, err)
	require.True(t, math.IsNaN(f))

	f, err = parseFloat("1.5")
	require.NoError(t, err)
	require.Equal(t, 1.5, f)

	_, err = parseFloat("not-a-number")
	require.Error(t, err)
}

func TestStripComment(t *testing.T) {
	for name, tc := range map[string]struct {
		input    string
		expected string
	}{
		"no comment": {
			input:    `no comment here`,
			expected: `no comment here`,
		},
		"trailing comment": {
			input:    `value # comment`,
			expected: `value`,
		},
		"whole line comment": {
			input:    `  # whole line comment`,
			expected: ``,
		},
		"hash inside double quotes": {
			input:    `{app="foo"} "a # b" @ 0s # real`,
			expected: `{app="foo"} "a # b" @ 0s`,
		},
		"hash inside backticks": {
			input:    "count_over_time({app=`x#y`}[1m]) # c",
			expected: "count_over_time({app=`x#y`}[1m])",
		},
		"trailing spaces before comment": {
			input:    `trailing spaces   # c`,
			expected: `trailing spaces`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.expected, stripComment(tc.input))
		})
	}
}
