package logqltest

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"testing"

	"github.com/prometheus/prometheus/promql"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/pkg/push"

	"github.com/grafana/loki/v3/pkg/dataobj/objtest"
	"github.com/grafana/loki/v3/pkg/logql"
	logqlmodel "github.com/grafana/loki/v3/pkg/logql/model"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
)

const (
	// tenant is the tenant every stack writes and queries. It is the objtest tenant, because an
	// objtest.Builder stores logs for that tenant only.
	tenant = objtest.Tenant

	// defaultEpsilon is the tolerance used when comparing floating point results.
	defaultEpsilon = 1e-9
)

// RunScript parses and executes a single `.logqltest` script, failing t on any mismatch.
//
// A script describes log streams to load and metric queries to evaluate against absolute
// expected results, in a DSL documented in README.md. Loaded streams are encoded into a real
// chunk store and each query runs through logql.Engine, the production querier and storage read
// path, so the full chunk-decode/parsing/extraction pipeline is exercised end-to-end.
//
// Every query runs on several execution stacks. They differ in the query path, the sample order
// and the data source. README.md lists them.
func RunScript(t *testing.T, name, script string) {
	t.Helper()

	stacks := newExecutionStacks(t, name)
	runScriptWith(t, t.Fatalf, name, script, stacks, func(cmd evalCmd, exp expectations) {
		runEval(t, name, stacks, cmd, exp)
	})
}

// evalOutcome is how one eval ended on one execution stack.
type evalOutcome struct {
	// eval identifies the eval, as its subtest does.
	eval string
	// skipped is set when the stack does not support the eval, which then has no err.
	skipped bool
	// err is the error the query failed with, or nil when it succeeded.
	err error
}

// isSeriesLimitFailure reports whether the query failed on the series limit. It reads the error
// message, because a query-frontend stack returns the error decoded from an HTTP response, which
// errors.Is cannot match against logqlmodel.ErrLimit.
func (o evalOutcome) isSeriesLimitFailure() bool {
	return o.err != nil && strings.Contains(o.err.Error(), "maximum number of series")
}

// isPipelineFailure reports whether the query failed on a pipeline error. It reads the error
// message for the same reason as evalOutcome.isSeriesLimitFailure.
func (o evalOutcome) isPipelineFailure() bool {
	return o.err != nil && strings.Contains(o.err.Error(), "pipeline error:")
}

// runScript runs every eval of script on each of stacks and returns how each one ended,
// by stack name, in script order. Every stack has an outcome for every eval, so the outcomes of two
// stacks line up.
//
// It does not check the results against the eval expectations. A test compares the outcomes of
// two stacks instead, so the stacks can run with options, such as a low series limit, that the
// expectations don't account for.
func runScript(t *testing.T, name, script string, stacks []executionStack) map[string][]evalOutcome {
	t.Helper()

	outcomes := make(map[string][]evalOutcome, len(stacks))
	runScriptWith(t, t.Fatalf, name, script, stacks, func(cmd evalCmd, exp expectations) {
		for _, stack := range stacks {
			outcome := evalOutcome{eval: cmd.label(), skipped: !stack.isEvalSupported(cmd, exp.forStack(stack.name()))}
			if !outcome.skipped {
				_, outcome.err = stack.eval(cmd)
			}
			outcomes[stack.name()] = append(outcomes[stack.name()], outcome)
		}
	})
	return outcomes
}

// runScriptWith parses script, loads its streams into every stack, and calls runEval for each of
// its evals. Use runScript to compare how the evals end on the stacks; RunScript uses it to check
// them against their expectations.
//
// It calls fatalf with a message when the script is invalid, and runs no evals after it. fatalf
// must not return; callers pass t.Fatalf.
func runScriptWith(t *testing.T, fatalf func(format string, args ...any), name, script string, stacks []executionStack, runEval func(cmd evalCmd, exp expectations)) {
	t.Helper()

	streams := newStreamsParser()
	streamsChanged := true

	// Every stack reads the same stores, which are expensive to build.
	stores := newScriptStores(t)

	// refreshStreams gives every stack the current data before an eval.
	refreshStreams := func() {
		if !streamsChanged {
			return
		}
		stores.setStreams(streams.get())
		for _, s := range stacks {
			s.setStores(stores)
		}
		streamsChanged = false
	}

	lines := strings.Split(script, "\n")

	for i := 0; i < len(lines); {
		trimmed := strings.TrimSpace(stripComment(lines[i]))
		if trimmed == "" {
			i++
			continue
		}

		fields := strings.Fields(trimmed)
		switch fields[0] {
		case "clear":
			// Reset the loaded streams so the next scenario starts from a clean slate.
			streams = newStreamsParser()
			streamsChanged = true
			i++
		case "load":
			var err error
			i, err = parseLoadBlock(streams, lines, i+1)
			if err != nil {
				fatalf("%s: %v", name, err)
			}
			streamsChanged = true
		case "eval":
			cmd, err := parseEval(trimmed)
			if err != nil {
				fatalf("%s: %v", name, err)
			}
			i++
			block := newEvalBlockParser()
			i = consumeBlock(lines, i, func(content string) {
				if err := block.parse(content); err != nil {
					fatalf("%s: invalid eval line %q: %v", name, content, err)
				}
			})
			cmd.limits = block.limits
			exp := block.expected.get()
			if err := exp.validate(); err != nil {
				fatalf("%s: eval %q: %v", name, cmd.query, err)
			}
			refreshStreams()
			runEval(cmd, exp)
		default:
			fatalf("%s: unexpected command %q", name, fields[0])
		}
	}
}

// evalBlockParser parses the indented lines under an `eval`: at most one `limits` line and the
// expectations. The zero value is not usable; build one with newEvalBlockParser.
type evalBlockParser struct {
	expected  *expectationsParser
	limits    evalLimits
	hasLimits bool
}

// newEvalBlockParser returns an evalBlockParser with no limits and no expectations.
func newEvalBlockParser() *evalBlockParser {
	return &evalBlockParser{expected: newExpectationsParser()}
}

// parse reads one trimmed line of an eval block. It returns an error for a second `limits` line, a
// malformed `limits` line, or an invalid expectation.
func (b *evalBlockParser) parse(content string) error {
	if content != "limits" && !strings.HasPrefix(content, "limits ") {
		return b.expected.parse(content)
	}
	if b.hasLimits {
		return fmt.Errorf("a second `limits` line in one eval: put all the limits of one eval on one line")
	}
	limits, err := parseLimits(content)
	if err != nil {
		return err
	}
	b.limits, b.hasLimits = limits, true
	return nil
}

// newExecutionStacks builds the execution stacks a script runs on. Each stack owns its querier.
// The stacks read the script's shared stores.
func newExecutionStacks(t *testing.T, scriptName string) []executionStack {
	t.Helper()

	must := func(stack *queryFrontendExecutionStack, err error) executionStack {
		t.Helper()
		require.NoErrorf(t, err, "%s: build query-frontend stack", scriptName)
		return stack
	}

	return []executionStack{
		// The engine runs straight over the querier.
		newDirectTimestampFirstStack(t, directTimestampFirstStackName),
		newDirectStreamFirstStack(t, directStreamFirstStackName),
		newDirectDataObjStack(t, directDataObjStackName),

		// The engine runs behind a query-frontend and a query-scheduler.
		must(newQueryFrontendTimestampFirstStack(t, queryFrontendNoShardTimestampFirstStackName)),
		must(newQueryFrontendTimestampFirstStack(t, queryFrontendShardTimestampFirstStackName, withQuerySharding())),
		must(newQueryFrontendTimestampFirstStack(t, queryFrontendShardLoglineTimestampFirstStackName, withQuerySharding(), withLogline())),
		must(newQueryFrontendStreamFirstStack(t, queryFrontendShardStreamFirstStackName)),
		must(newQueryFrontendDataObjStack(t, queryFrontendShardDataObjStackName)),
		must(newQueryFrontendDataObjAndChunkStack(t, queryFrontendShardDataObjAndChunkStackName)),
		must(newQueryFrontendDataObjMetastoreGatewayStack(t, queryFrontendShardDataObjMetastoreGatewayStackName)),

		// Every engine runs with max query series cutoff on.
		must(newQueryFrontendTimestampFirstStack(t, queryFrontendNoShardMaxQuerySeriesCutoffStackName, withMaxQuerySeriesCutoff())),
	}
}

// runEval runs cmd on each execution stack as its own subtest, and checks it against the expectation
// of that stack. A stack that does not support the query skips its subtest (visible in the output)
// instead of being omitted.
func runEval(t *testing.T, name string, stacks []executionStack, cmd evalCmd, exp expectations) {
	t.Helper()

	t.Run(cmd.label(), func(t *testing.T) {
		for _, stack := range stacks {
			t.Run(stack.name(), func(t *testing.T) {
				stackExp := exp.forStack(stack.name())
				if !stack.isEvalSupported(cmd, stackExp) {
					t.Skipf("%s: stack does not support this query", stack.name())
				}
				res, err := stack.eval(cmd)
				assertResult(t, name, cmd, stackExp, res, err, stack.isQueryShardingSupported(), stack.isStreamFirstEnabled(),
					stackExp.isValueComparisonSkipped[stack.name()], effectiveEpsilon(stackExp, stack.name()))
			})
		}
	})
}

// effectiveEpsilon returns the floating point comparison tolerance for stackName: the value set
// by an `expect values-toleration <epsilon> on "<stack>"` directive if the eval has one for this
// stack, or defaultEpsilon otherwise.
func effectiveEpsilon(exp expectations, stackName string) float64 {
	if v, ok := exp.valuesToleration[stackName]; ok {
		return v
	}
	return defaultEpsilon
}

// assertResult applies exp to a result any execution stack produces. On a fail expectation it
// checks the error; otherwise it compares the data and, for a sharding stack running a shardable
// query, asserts the response reported at least two shards.
func assertResult(t *testing.T, name string, cmd evalCmd, exp expectations, res logqlmodel.Result, err error, queryShardingEnabled, streamFirstEnabled, isValueComparisonSkipped bool, epsilon float64) {
	t.Helper()

	require.NoError(t, checkError(name, cmd, exp, err))
	if exp.fail != nil {
		return
	}
	require.NoError(t, compareResult(name, cmd, exp, res.Data, isValueComparisonSkipped, epsilon))

	if queryShardingEnabled && isQueryShardingSupported(cmd.query) {
		require.GreaterOrEqualf(t, res.Statistics.Summary.Shards, int64(2),
			"%s: query %q expected to shard (>=2 shards), got %d; list its op in isQueryShardingSupported if it legitimately does not shard",
			name, cmd.query, res.Statistics.Summary.Shards)
	}

	// An eligible query must report stream-first. The opposite (zero) does not always hold when
	// the stack shards: the shard mapper can still promote part of an ineligible query into its own
	// stream-first sub-query (see shardmapper.go). Skip the check in that case.
	expr, parseErr := syntax.ParseExpr(cmd.query)
	require.NoErrorf(t, parseErr, "%s: query %q", name, cmd.query)
	streamFirstEligible := len(logql.StreamFirstRangeAggregations(expr)) > 0
	switch {
	case streamFirstEnabled && streamFirstEligible:
		require.Positivef(t, res.Statistics.Summary.StreamFirstQueries,
			"%s: query %q expected to run stream-first, got %d stream-first queries",
			name, cmd.query, res.Statistics.Summary.StreamFirstQueries)
	case !streamFirstEnabled || !queryShardingEnabled:
		require.Zerof(t, res.Statistics.Summary.StreamFirstQueries,
			"%s: query %q expected to run timestamp-first, got %d stream-first queries",
			name, cmd.query, res.Statistics.Summary.StreamFirstQueries)
	}
}

// checkError checks whether the query failed as exp expects. It returns nil when err is the expected
// failure, or when err is nil and exp expects a result. It returns a descriptive error otherwise.
func checkError(name string, cmd evalCmd, exp expectations, err error) error {
	if exp.fail == nil {
		if err != nil {
			return fmt.Errorf("%s: query %q failed: %w", name, cmd.query, err)
		}
		return nil
	}

	want := *exp.fail
	if err == nil {
		return fmt.Errorf("%s: expected query %q to fail", name, cmd.query)
	}
	switch want.kind {
	case failMsg:
		if !strings.Contains(err.Error(), want.text) {
			return fmt.Errorf("%s: query %q failure mismatch: want a message containing %q, got %q", name, cmd.query, want.text, err)
		}
	case failRegex:
		// The parser rejects a pattern that does not compile.
		if !regexp.MustCompile(want.text).MatchString(err.Error()) {
			return fmt.Errorf("%s: query %q failure mismatch: want a message matching %q, got %q", name, cmd.query, want.text, err)
		}
	}
	return nil
}

// parseLoadBlock consumes a load command's indented data lines into p, returning the index of the
// next line to process. A block with no data lines is an error rather than a silently empty store.
func parseLoadBlock(p *streamsParser, lines []string, i int) (int, error) {
	loaded := 0
	var parseErr error
	next := consumeBlock(lines, i, func(content string) {
		if parseErr != nil {
			return
		}
		if err := p.parse(content); err != nil {
			parseErr = fmt.Errorf("invalid load line %q: %w", content, err)
			return
		}
		loaded++
	})
	if parseErr != nil {
		return next, parseErr
	}
	if loaded == 0 {
		return next, fmt.Errorf("load block has no data lines")
	}
	return next, nil
}

// consumeBlock feeds each indented, non-blank, non-comment line following a command to fn. It
// skips comment lines (indented or not) and stops at the first blank line, non-indented
// non-comment line, or EOF, returning the next line index.
func consumeBlock(lines []string, i int, fn func(content string)) int {
	for i < len(lines) {
		raw := lines[i]
		if strings.TrimSpace(raw) == "" {
			// A blank line ends the block.
			break
		}
		if strings.HasPrefix(strings.TrimSpace(raw), "#") {
			// Skip a comment line inside the block.
			i++
			continue
		}
		if raw[0] != ' ' && raw[0] != '\t' {
			// A non-indented line ends the block.
			break
		}

		if content := strings.TrimSpace(stripComment(raw)); content != "" {
			fn(content)
		}
		i++
	}
	return i
}

// compareResult checks a query result against the expectation, returning a descriptive error on the
// first mismatch (nil on success). Keeping the comparators pure (error-returning rather than
// asserting on a *testing.T) lets the tests exercise the failure path directly.
//
// Each compare* function below self-guards against every other expectation kind (so it gives a
// clear "expected X, got Y" error even when called directly, as the tests do). With skipValues
// true the comparators check result shape only — series count, timestamps, structured metadata,
// and present/absent samples (or log lines) — and skip value equality. Otherwise, values are
// compared within epsilon (see floatsEqual).
func compareResult(name string, cmd evalCmd, exp expectations, data any, skipValues bool, epsilon float64) error {
	switch v := data.(type) {
	case promql.Scalar:
		if exp.empty {
			return fmt.Errorf("%s: expected an empty result, got scalar %v", name, v.V)
		}
		return compareScalar(name, exp, v, skipValues, epsilon)
	case promql.Vector:
		if exp.empty {
			if len(v) != 0 {
				return fmt.Errorf("%s: expected an empty result, got %v", name, v)
			}
			return nil
		}
		return compareVector(name, cmd, exp, v, skipValues, epsilon)
	case promql.Matrix:
		if exp.empty {
			if len(v) != 0 {
				return fmt.Errorf("%s: expected an empty result, got %d series", name, len(v))
			}
			return nil
		}
		return compareMatrix(name, cmd, exp, v, skipValues, epsilon)
	case logqlmodel.Streams:
		if exp.empty {
			if len(v) != 0 {
				return fmt.Errorf("%s: expected an empty result, got %d streams", name, len(v))
			}
			return nil
		}
		return compareStreams(name, exp, v, skipValues)
	default:
		return fmt.Errorf("%s: unsupported result type %T", name, data)
	}
}

func compareScalar(name string, exp expectations, s promql.Scalar, skipValues bool, epsilon float64) error {
	if len(exp.series) > 0 {
		return fmt.Errorf("%s: expected series, got a scalar", name)
	}
	if len(exp.streams) > 0 {
		return fmt.Errorf("%s: expected log streams, got a scalar", name)
	}
	if exp.scalar == nil {
		return fmt.Errorf("%s: scalar result but no scalar value expected", name)
	}
	if !skipValues && !floatsEqual(*exp.scalar, s.V, epsilon) {
		return fmt.Errorf("%s: scalar mismatch: want %v, got %v", name, *exp.scalar, s.V)
	}
	return nil
}

func compareVector(name string, cmd evalCmd, exp expectations, v promql.Vector, skipValues bool, epsilon float64) error {
	if exp.scalar != nil {
		return fmt.Errorf("%s: expected a scalar, got a vector", name)
	}
	if len(exp.streams) > 0 {
		return fmt.Errorf("%s: expected log streams, got a vector", name)
	}

	// Instant results carry a single timestamp: the query's evaluation time.
	wantTS := epoch.Add(cmd.ts).UnixMilli()

	// With `expect ordered` the series must appear in the given order (for sort/sort_desc).
	if exp.ordered {
		if len(v) != len(exp.series) {
			return fmt.Errorf("%s: series count mismatch: want %d, got %d", name, len(exp.series), len(v))
		}
		for i, es := range exp.series {
			if len(es.samples) != 1 {
				return fmt.Errorf("%s: instant result expects one value per series: %s", name, es.labels)
			}
			if !es.samples[0].present {
				return fmt.Errorf("%s: instant result cannot have a gap: %s", name, es.labels)
			}
			if es.labels != v[i].Metric.String() {
				return fmt.Errorf("%s: series at position %d: want %s, got %s", name, i, es.labels, v[i].Metric.String())
			}
			if v[i].T != wantTS {
				return fmt.Errorf("%s: series %s has timestamp %dms, expected %dms", name, v[i].Metric.String(), v[i].T, wantTS)
			}
			if !skipValues && !floatsEqual(es.samples[0].value, v[i].F, epsilon) {
				return fmt.Errorf("%s: series %s (position %d) value mismatch: want %v, got %v", name, es.labels, i, es.samples[0].value, v[i].F)
			}
		}
		return nil
	}

	want := map[string]float64{}
	for _, es := range exp.series {
		if len(es.samples) != 1 {
			return fmt.Errorf("%s: instant result expects one value per series: %s", name, es.labels)
		}
		if !es.samples[0].present {
			return fmt.Errorf("%s: instant result cannot have a gap: %s", name, es.labels)
		}
		if _, dup := want[es.labels]; dup {
			return fmt.Errorf("%s: duplicate expected series %s", name, es.labels)
		}
		want[es.labels] = es.samples[0].value
	}

	got := map[string]float64{}
	for _, s := range v {
		key := s.Metric.String()
		if s.T != wantTS {
			return fmt.Errorf("%s: series %s has timestamp %dms, expected %dms", name, key, s.T, wantTS)
		}
		if _, dup := got[key]; dup {
			return fmt.Errorf("%s: engine returned duplicate series %s", name, key)
		}
		got[key] = s.F
	}

	if len(got) != len(want) {
		return fmt.Errorf("%s: series count mismatch: want %v, got %v", name, want, got)
	}
	for k, wv := range want {
		gv, ok := got[k]
		if !ok {
			return fmt.Errorf("%s: missing expected series %s; got %v", name, k, got)
		}
		if !skipValues && !floatsEqual(wv, gv, epsilon) {
			return fmt.Errorf("%s: series %s value mismatch: want %v, got %v", name, k, wv, gv)
		}
	}
	return nil
}

func compareMatrix(name string, cmd evalCmd, exp expectations, m promql.Matrix, skipValues bool, epsilon float64) error {
	if exp.scalar != nil {
		return fmt.Errorf("%s: expected a scalar, got a matrix", name)
	}
	if len(exp.streams) > 0 {
		return fmt.Errorf("%s: expected log streams, got a matrix", name)
	}
	if exp.ordered {
		return fmt.Errorf("%s: `expect ordered` is only supported for instant queries", name)
	}

	// Timestamps (ms) of each range step.
	var stepMillis []int64
	for ts := cmd.start; ts <= cmd.end; ts += cmd.step {
		stepMillis = append(stepMillis, epoch.Add(ts).UnixMilli())
		if cmd.step == 0 {
			break
		}
	}
	stepMillisSet := make(map[int64]struct{}, len(stepMillis))
	for _, ms := range stepMillis {
		stepMillisSet[ms] = struct{}{}
	}

	want := map[string][]sample{}
	for _, es := range exp.series {
		if len(es.samples) != len(stepMillis) {
			return fmt.Errorf("%s: series %s has %d points, expected %d steps", name, es.labels, len(es.samples), len(stepMillis))
		}
		if _, dup := want[es.labels]; dup {
			return fmt.Errorf("%s: duplicate expected series %s", name, es.labels)
		}
		want[es.labels] = es.samples
	}

	got := map[string]map[int64]float64{}
	for _, s := range m {
		key := s.Metric.String()
		if _, dup := got[key]; dup {
			return fmt.Errorf("%s: engine returned duplicate series %s", name, key)
		}
		byTS := map[int64]float64{}
		for _, p := range s.Floats {
			if _, ok := stepMillisSet[p.T]; !ok {
				return fmt.Errorf("%s: series %s has point at unexpected timestamp t=%dms", name, key, p.T)
			}
			if _, dup := byTS[p.T]; dup {
				return fmt.Errorf("%s: engine returned duplicate point for series %s at t=%dms", name, key, p.T)
			}
			byTS[p.T] = p.F
		}
		got[key] = byTS
	}

	if len(got) != len(want) {
		return fmt.Errorf("%s: series count mismatch: want %d, got %d (%v)", name, len(want), len(got), keys(got))
	}
	for k, points := range want {
		gotTS, ok := got[k]
		if !ok {
			return fmt.Errorf("%s: missing expected series %s; got series %v", name, k, keys(got))
		}
		for i, p := range points {
			ts := stepMillis[i]
			gv, has := gotTS[ts]
			if !p.present {
				if has {
					return fmt.Errorf("%s: series %s step %d (t=%dms) should be empty, got %v", name, k, i, ts, gv)
				}
				continue
			}
			if !has {
				return fmt.Errorf("%s: series %s missing point at step %d (t=%dms)", name, k, i, ts)
			}
			if !skipValues && !floatsEqual(p.value, gv, epsilon) {
				return fmt.Errorf("%s: series %s step %d value mismatch: want %v, got %v", name, k, i, p.value, gv)
			}
		}
	}
	return nil
}

// compareStreams checks a log-selection result against the expected streams. Streams are
// matched as a set keyed by label string (like vector/matrix series); the log lines within a
// matched stream are compared as an exact, ordered sequence, since a stream's line order is
// meaningful (chronological, per the query direction) rather than incidental.
//
// Every stack runs a log-selection query with the `categorize-labels` response encoding, so a
// result stream's labels are its stream labels alone and each line carries its own structured
// metadata and parsed labels. Both categories are compared per line.
func compareStreams(name string, exp expectations, got logqlmodel.Streams, skipValues bool) error {
	if exp.scalar != nil {
		return fmt.Errorf("%s: expected a scalar, got log streams", name)
	}
	if len(exp.series) > 0 {
		return fmt.Errorf("%s: expected series, got log streams", name)
	}

	want := map[string][]expectedLogEntry{}
	for _, es := range exp.streams {
		if _, dup := want[es.labels]; dup {
			return fmt.Errorf("%s: duplicate expected stream %s", name, es.labels)
		}
		want[es.labels] = es.entries
	}

	gotByLabels := map[string][]push.Entry{}
	for _, s := range got {
		if _, dup := gotByLabels[s.Labels]; dup {
			return fmt.Errorf("%s: engine returned duplicate stream %s", name, s.Labels)
		}
		gotByLabels[s.Labels] = s.Entries
	}

	if len(gotByLabels) != len(want) {
		return fmt.Errorf("%s: stream count mismatch: want %d, got %d (%v)", name, len(want), len(gotByLabels), streamKeys(gotByLabels))
	}
	for lbls, wantEntries := range want {
		gotEntries, ok := gotByLabels[lbls]
		if !ok {
			return fmt.Errorf("%s: missing expected stream %s; got streams %v", name, lbls, streamKeys(gotByLabels))
		}
		if len(gotEntries) != len(wantEntries) {
			return fmt.Errorf("%s: stream %s has %d lines, expected %d", name, lbls, len(gotEntries), len(wantEntries))
		}
		for i, we := range wantEntries {
			ge := gotEntries[i]
			wantTS := epoch.Add(we.ts).UnixMilli()
			if gotTS := ge.Timestamp.UnixMilli(); gotTS != wantTS {
				return fmt.Errorf("%s: stream %s line %d has timestamp %dms, expected %dms", name, lbls, i, gotTS, wantTS)
			}
			// A categorized label is part of an entry's identity, not its value, so both categories
			// are checked even on a stack whose value comparison is skipped.
			wantMetadata, gotMetadata := we.metadata.String(), sortedLabels(ge.StructuredMetadata).String()
			if gotMetadata != wantMetadata {
				return fmt.Errorf("%s: stream %s line %d structured metadata mismatch: want %s, got %s", name, lbls, i, wantMetadata, gotMetadata)
			}
			wantParsed, gotParsed := we.parsed.String(), sortedLabels(ge.Parsed).String()
			if gotParsed != wantParsed {
				return fmt.Errorf("%s: stream %s line %d parsed labels mismatch: want %s, got %s", name, lbls, i, wantParsed, gotParsed)
			}
			if !skipValues && ge.Line != we.line {
				return fmt.Errorf("%s: stream %s line %d mismatch: want %q, got %q", name, lbls, i, we.line, ge.Line)
			}
		}
	}
	return nil
}

func streamKeys(m map[string][]push.Entry) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// floatsEqual reports whether a and b are equal within epsilon: the absolute difference is within
// epsilon, or the difference relative to the larger magnitude is.
func floatsEqual(a, b, epsilon float64) bool {
	if math.IsNaN(a) || math.IsNaN(b) {
		return math.IsNaN(a) && math.IsNaN(b)
	}
	if math.IsInf(a, 0) || math.IsInf(b, 0) {
		return a == b
	}
	diff := math.Abs(a - b)
	if diff <= epsilon {
		return true
	}
	return diff/math.Max(math.Abs(a), math.Abs(b)) <= epsilon
}

func keys(m map[string]map[int64]float64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
