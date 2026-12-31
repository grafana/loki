# LogQL query corpus

Each `NAME.logql` file holds queries for one theme. `NAME.golden` beside it holds the recorded output for every query in that file. The tests in `pkg/logql/syntax/corpus_test.go` read both.

Themes are `selectors`, `line_filters`, `label_filters`, `parsers_and_formatters`, `range_aggregations`, `vector_aggregations`, `binary_operations`, `histograms`, `errors`, `lexer`, `regressions`, `evaluation_bugs` and `perf`. `errors` holds general parse failures. A theme file also holds the invalid queries that pin its own behaviour: `lexer` holds lexer errors and boundary cases, `regressions` holds the cases behind lexer look-ahead fixes, and `evaluation_bugs` holds queries that parse but have evaluated to a wrong result, with their working neighbours.

## Entry format

An entry is a header line followed by a body:

```text
-- NAME KIND [quoted] [skip:PROPERTY="REASON"]... --
{app="a"} |= "x"
```

- `NAME` matches `[A-Za-z0-9_.-]+` and is unique within a file.
- `KIND` is `valid` (the query must parse) or `invalid` (it must fail to parse).
- `quoted` makes the body a Go string literal, for bytes that do not survive in a text file, such as NUL or invalid UTF-8.
- `skip:PROPERTY="REASON"` exempts the entry from one property, with a non-empty reason. `PROPERTY` is one of `string_roundtrip`, `pretty_roundtrip`, `pretty_idempotent`, `pretty_roundtrip_narrow`, `pretty_idempotent_narrow`, `clone_equal`, `regex_matches_go` or `parser_hints_equal`.
- The body is every line up to the next header or the end of the file, minus one trailing newline. Blank lines and `#` lines before the first header are ignored.
- A query appears once across the whole corpus.

Files use LF line endings. The loader rejects a line that ends in CR. Use `quoted` for a query that needs a `\r`.

## Checks

For every entry, `TestCorpus_Golden` compares the recorded `tokens`, `result` and, for valid entries, `pretty` and `ast` sections with the golden file. `TestCorpus_ValidityMatchesDeclaration` checks `KIND`.

For every valid entry, `TestCorpus_Properties` runs eight properties as subtests. The two `_narrow` ones run with `MaxCharsPerLine` pinned to 20, and the goldens and the others with it pinned to 100:

- `string_roundtrip`: parsing `Expr.String()` gives the same expression.
- `pretty_roundtrip`: parsing `Prettify` output gives the same expression.
- `pretty_idempotent`: `Prettify` of the reparsed output equals that output.
- `pretty_roundtrip_narrow` and `pretty_idempotent_narrow`: the two `pretty_` properties again at width 20, which forces `Prettify` to split lines.
- `clone_equal`: `Clone` gives an expression that is equal and has the same `String()`.
- `regex_matches_go`: each regex line filter and regex label filter keeps the lines that Go's `regexp` keeps, over a fixed set of lines and label values. Label filters are anchored.
- `parser_hints_equal`: each log range of a metric query extracts the same samples with and without parser hints, over a fixed set of log entries.

The last two are in `pkg/logql/syntax/corpus_differential_test.go`. They evaluate the query, so a new regex may need a line there that shows its bug.

A `skip:` marker records a known failure. The property still runs, and the subtest is skipped while it fails. Once it passes, the subtest fails and asks for the marker to be removed. Most `string_` and `pretty_` skips are byte sizes: `humanize.Bytes` rounds to two significant figures when printing, so `5KiB` prints as `5.1kB` and reparses as a different value. The marker's reason on each such entry repeats this. Those entries carry the same skip on the `_narrow` properties. The other `_narrow` skips are `Prettify` bugs that only show once a line splits: it drops the `or` alternatives of a line filter, and it drops grouping parentheses on a nested binary expression. `0KB` and `18446744073709551615B` print as `0B` and `18EB`, which the lexer rejects. `1 / 0` becomes a `NaN` literal, which prints as `NaN` and does not parse.

`TestCorpus_ValidEntriesHoldEveryToken` fails when a keyword, operator, function or parser flag of the lexer is in no valid entry.

`TestCorpus_EveryThemeFileHasAGolden` fails on a `.logql` file without a `.golden` file, on a `.golden` file without a `.logql` file, and on an empty corpus.

## Add a query

1. Append an entry to the theme file, or create `NAME.logql` for a new theme. A valid query goes in the theme it exercises. An invalid query goes in the theme whose behaviour it pins, or in `errors` for a general parse failure.
2. Regenerate the goldens.
3. Read the golden diff and commit both files.

Other tests read the corpus too:

- A `perf` entry needs a `perfBudgets` entry in `pkg/logql/syntax/corpus_cost_test.go`, or `TestCorpus_PerfQueriesStayWithinAllocationBudget` fails.
- `clone_test.go` and `serialize_test.go` in `pkg/logql/syntax` run the clone and the JSON serialisation round trip over every valid entry.
- Every valid query also runs in `TestCorpus_ShouldEndTheSameWayOnEveryStack` in `pkg/logql/internal/logqltest/corpus_test.go`, on every stack of `stackDefs` that `corpusStacks` there lists as run. A stack added to `stackDefs` must be listed in `corpusStacks`, as run or as not run with a reason. A query that ends differently on the query-frontend stack than on the direct stack needs an entry in `corpusDiffersOnQueryFrontend`, and one that returns other values when sharded needs an entry in `corpusDiffersWhenSharded`.
- `corpus_bench_test.go` benchmarks the parser over the corpus: the `perf` entries one by one, and every valid entry of a theme file per operation.

## Regenerate the goldens

```sh
go test ./pkg/logql/syntax -run TestCorpus -update-corpus
```

The flag rewrites every golden file from the current lexer and parser output. It does not fail the tests, so a regeneration cannot tell a deliberate change from a regression.

Read every line of the golden diff before committing. A wrong diff looks like a token boundary moving: a `|= "|="` line in `tokens` that becomes `| "|"` followed by `= "="`. Revert it and fix the cause.

## AST oracle

The `ast` section is the parsed AST rendered by `dumpAST` in `pkg/logql/syntax/corpus_ast_test.go`: exported, non-zero fields only, matchers as `name op "value"` and durations as Go durations. Hand-written ASTs for a curated set of queries stay in `ParseTestCases` in `pkg/logql/syntax/parser_test.go`. They cover operator precedence and associativity, `on`/`ignoring` with `group_left`/`group_right`, `by`/`without` grouping, pipeline stage order, line filter chaining and `or`, `offset`, `unwrap` conversions, `label_replace`, duration and `ip()` label filters, `drop`, `keep` and `decolorize` (which `dumpAST` renders only as strings), and each parse error shape. `TestCorpus_ContainsEveryParseTestCase` requires each of them to be a corpus entry too, so a regenerated golden never replaces the only reviewed expectation.
