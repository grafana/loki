# LogQL query corpus

Each `NAME.logql` file holds queries for one theme. `NAME.golden` beside it holds the recorded output for every query in that file. The tests in `pkg/logql/syntax/corpus_test.go` read both.

Themes are `selectors`, `line_filters`, `label_filters`, `parsers_and_formatters`, `range_aggregations`, `vector_aggregations`, `binary_operations`, `histograms`, `errors`, `lexer`, `regressions` and `perf`. `errors` holds general parse failures. A theme file also holds the invalid queries that pin its own behaviour: `lexer` holds lexer errors and boundary cases, and `regressions` holds the cases behind lexer look-ahead fixes.

## Entry format

An entry is a header line followed by a body:

```text
-- NAME KIND [quoted] [skip:PROPERTY="REASON"]... --
{app="a"} |= "x"
```

- `NAME` matches `[A-Za-z0-9_.-]+` and is unique within a file.
- `KIND` is `valid` (the query must parse) or `invalid` (it must fail to parse).
- `quoted` makes the body a Go string literal, for bytes that do not survive in a text file, such as NUL or invalid UTF-8.
- `skip:PROPERTY="REASON"` exempts the entry from one property, with a non-empty reason. `PROPERTY` is one of `string_roundtrip`, `pretty_roundtrip`, `pretty_idempotent` or `clone_equal`.
- The body is every line up to the next header or the end of the file, minus one trailing newline. Blank lines and `#` lines before the first header are ignored.
- A query appears once across the whole corpus.

Files use LF line endings. A header that ends in CRLF does not match the header grammar. Use `quoted` for a query that needs a `\r`.

## Checks

For every entry, `TestCorpus_Golden` compares the recorded `tokens`, `result` and, for valid entries, `pretty` sections with the golden file. `TestCorpus_ValidityMatchesDeclaration` checks `KIND`.

For every valid entry, `TestCorpus_Properties` runs four properties as subtests:

- `string_roundtrip`: parsing `Expr.String()` gives the same expression.
- `pretty_roundtrip`: parsing `Prettify` output gives the same expression.
- `pretty_idempotent`: `Prettify` of the reparsed output equals that output.
- `clone_equal`: `Clone` gives an equal expression.

A `skip:` marker records a known failure. Most are byte sizes: `humanize.Bytes` rounds to two significant figures when printing, so `5KiB` prints as `5.1kB` and reparses as a different value. The marker's reason on each such entry repeats this. `0KB` and `18446744073709551615B` print as `0B` and `18EB`, which the lexer rejects.

`TestCorpus_EveryThemeFileHasAGolden` fails on a `.logql` file without a `.golden` file, on a `.golden` file without a `.logql` file, and on an empty corpus.

## Add a query

1. Append an entry to the theme file, or create `NAME.logql` for a new theme. A valid query goes in the theme it exercises. An invalid query goes in the theme whose behaviour it pins, or in `errors` for a general parse failure.
2. Regenerate the goldens.
3. Read the golden diff and commit both files.

## Regenerate the goldens

```sh
go test ./pkg/logql/syntax -run TestCorpus -update-corpus
```

The flag rewrites every golden file from the current lexer and parser output. It does not fail the tests, so a regeneration cannot tell a deliberate change from a regression.

Read every line of the golden diff before committing. A wrong diff looks like a token boundary moving: a `|=` that was one `PIPE_EXACT` token and is now `|` followed by `=`. Revert it and fix the cause.

## AST oracle

Until AST snapshots land in this corpus, `ParseTestCases` in `pkg/logql/syntax/parser_test.go` is the oracle for the parsed AST. The corpus checks tokens, errors, pretty output and the four properties, not AST shape.
