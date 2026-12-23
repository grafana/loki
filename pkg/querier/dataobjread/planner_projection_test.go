package dataobjread

import (
	"bytes"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/metadata"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	logqllog "github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
)

func TestNewProjectionPlan(t *testing.T) {
	tests := map[string]struct {
		query   string
		deletes []string

		// streamLabels are the label names the planned section's streams carry, which decide
		// whether a metadata matcher can be pushed into the read.
		streamLabels []string

		wantColumns  []logs.ColumnType
		wantMetadata []string

		// wantMetadataPrefetchSet is the metadata that the plan asks a prefetcher for. It lists every
		// metadata column that the extractor or a pushed predicate names, whether or not the section has it.
		wantMetadataPrefetchSet metadata.PrefetchSet

		// wantRowPredicates are the predicates pushed into the section read, which drop rows.
		wantRowPredicates []logs.RowPredicate

		// wantKeepLines and wantRejectLines are lines the pushed message predicate keeps and
		// drops. The closure is not comparable, so the test runs it on these.
		wantKeepLines, wantRejectLines []string

		// wantSectionPredicates are the matchers handed to the metastore, which drop whole
		// sections. Each is written as the matcher prints.
		wantSectionPredicates []string

		// wantNeedReturningLine is true when the unpushed query or a delete may read the line, so
		// the returned rows include it.
		wantNeedReturningLine bool

		// wantUnpushedExpr is the query without the line filter stages the read applies or that keep
		// every line. It is empty when the query has no such stage.
		wantUnpushedExpr string
	}{
		"count_over_time under a sum reads no message, only the grouping key and the error labels": {
			query:                   `sum by (app) (count_over_time({app="x"}[1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"bytes_over_time reads the message to measure the line": {
			wantNeedReturningLine:   true,
			query:                   `sum by (app) (bytes_over_time({app="x"}[1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"bytes_rate reads the message to measure the line": {
			wantNeedReturningLine:   true,
			query:                   `sum by (app) (bytes_rate({app="x"}[1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"rate under a sum reads no message, only the grouping key and the error labels": {
			query:                   `sum by (app) (rate({app="x"}[1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"rate with an unwrap under a sum narrows the metadata to the grouping key and the unwrapped name": {
			query:                   `sum by (app) (rate({app="x"} | unwrap duration | __error__="" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "duration"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "duration"}},
		},
		"a sum with no grouping reads only the error label metadata, which can set the pipeline error": {
			query:                   `sum (count_over_time({app="x"}[1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__"}},
		},
		"a bare range aggregation reads all metadata because its output keeps the whole label set": {
			query:                   `count_over_time({app="x"}[1m])`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMetadata},
			wantMetadataPrefetchSet: metadata.PrefetchSet{AllMetadata: true},
		},
		"a without grouping reads all metadata because it cannot list the surviving keys": {
			query:                   `sum without (app) (count_over_time({app="x"}[1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMetadata},
			wantMetadataPrefetchSet: metadata.PrefetchSet{AllMetadata: true},
		},
		"max over count_over_time reads all metadata, because group pushdown is not allowed for this pair": {
			query:                   `max by (app) (count_over_time({app="x"}[1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMetadata},
			wantMetadataPrefetchSet: metadata.PrefetchSet{AllMetadata: true},
		},
		"max by over max_over_time narrows the metadata to the grouping key and the unwrapped name": {
			query:                   `max by (app) (max_over_time({app="x"} | unwrap duration | __error__="" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "duration"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "duration"}},
		},
		"min by over min_over_time narrows the metadata to the grouping key and the unwrapped name": {
			query:                   `min by (app) (min_over_time({app="x"} | unwrap duration | __error__="" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "duration"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "duration"}},
		},
		"min with no grouping over min_over_time reads only the unwrapped name and the error labels": {
			query:                   `min(min_over_time({app="x"} | unwrap duration | __error__="" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "duration"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "duration"}},
		},
		"max by the unwrapped name reads all metadata, because its grouping is not pushed down": {
			query:                   `max by (duration) (max_over_time({app="x"} | unwrap duration | __error__="" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMetadata},
			wantMetadataPrefetchSet: metadata.PrefetchSet{AllMetadata: true},
		},
		"min without over min_over_time reads all metadata, because it cannot list the surviving keys": {
			query:                   `min without (app) (min_over_time({app="x"} | unwrap duration | __error__="" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMetadata},
			wantMetadataPrefetchSet: metadata.PrefetchSet{AllMetadata: true},
		},
		"max over min_over_time reads all metadata, because group pushdown is not allowed for this pair": {
			query:                   `max by (app) (min_over_time({app="x"} | unwrap duration | __error__="" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMetadata},
			wantMetadataPrefetchSet: metadata.PrefetchSet{AllMetadata: true},
		},
		"an unwrap narrows the metadata to the grouping key and the unwrapped name": {
			query:                   `sum by (app) (sum_over_time({app="x"} | unwrap duration [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "duration"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "duration"}},
		},
		"an unwrap on a bare range aggregation reads all metadata because its output keeps the whole label set": {
			query:                   `max_over_time({app="x"} | unwrap duration [1m]) by (pod)`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMetadata},
			wantMetadataPrefetchSet: metadata.PrefetchSet{AllMetadata: true},
		},
		"a duration label filter narrows the metadata to the grouping key and the filtered name": {
			query:                   `sum by (app) (count_over_time({app="x"} | latency > 1s [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "latency"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "latency"}},
		},
		"a numeric label filter narrows the metadata to the grouping key and the filtered name": {
			query:                   `sum by (app) (count_over_time({app="x"} | status > 400 [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "status"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "status"}},
		},
		"sum(max_over_time) reads all metadata, because the extractor keeps every label": {
			query:                   `sum by (app) (max_over_time({app="x"} | unwrap duration | __error__="" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMetadata},
			wantMetadataPrefetchSet: metadata.PrefetchSet{AllMetadata: true},
		},
		"sum(sum_over_time) narrows the metadata, because merging its series keeps the total": {
			query:                   `sum by (app) (sum_over_time({app="x"} | unwrap duration | __error__="" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "duration"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "duration"}},
		},
		"a range aggregation with its own grouping reads all metadata, because that grouping wins": {
			query:                   `sum by (app) (max_over_time({app="x"} | unwrap duration | __error__="" [1m]) by (pod))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMetadata},
			wantMetadataPrefetchSet: metadata.PrefetchSet{AllMetadata: true},
		},
		// A metadata key colliding with a stream label reaches the output renamed, while its
		// column keeps the original name. The plan cannot tell which of the two a query means,
		// so it reads both.
		"a grouping on a renamed key reads the column behind it as well": {
			query:                   `sum by (level_extracted) (count_over_time({app="x"}[1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "level", "level_extracted"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "level", "level_extracted"}},
		},
		"a matcher on a renamed key is not pushed as a predicate when the streams carry that label": {
			query:                   `sum by (app) (count_over_time({app="x"} | level_extracted="error" [1m]))`,
			streamLabels:            []string{"level"},
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "level", "level_extracted"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "level", "level_extracted"}},
		},
		"a matcher on a renamed key is pushed as a predicate when no stream carries that label": {
			query:                   `sum by (app) (count_over_time({app="x"} | level_extracted="error" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "level", "level_extracted"},
			wantRowPredicates:       []logs.RowPredicate{logs.MetadataMatcherRowPredicate{Key: "level_extracted", Value: "error"}},
			wantSectionPredicates:   nil,
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "level", "level_extracted"}},
		},
		"two equalities on one name reach the metastore as one": {
			query:        `sum by (app) (count_over_time({app="x"} | level="error" | level="warn" [1m]))`,
			wantColumns:  []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata: []string{"__error__", "__error_details__", "app", "level"},
			wantRowPredicates: []logs.RowPredicate{
				logs.MetadataMatcherRowPredicate{Key: "level", Value: "error"},
				logs.MetadataMatcherRowPredicate{Key: "level", Value: "warn"},
			},
			wantSectionPredicates:   []string{`level="error"`},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "level"}},
		},
		"an unwrap's own filters name metadata the read must project": {
			query:                   `sum by (app) (sum_over_time({app="x"} | unwrap duration | __error__="" | level="error" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "duration", "level"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "duration", "level"}},
		},
		"a delete's label filter narrows the metadata to the grouping key and the filtered name": {
			query:                   `sum by (app) (count_over_time({app="x"}[1m]))`,
			deletes:                 []string{`{app="x"} | latency > 1s`},
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "latency"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "latency"}},
		},
		"a binary filter with a converting child narrows the metadata, and still pushes the string half": {
			query:                   `sum by (app) (count_over_time({app="x"} | level="error" and latency > 1s [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "latency", "level"},
			wantRowPredicates:       []logs.RowPredicate{logs.MetadataMatcherRowPredicate{Key: "level", Value: "error"}},
			wantSectionPredicates:   []string{`level="error"`},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "latency", "level"}},
		},
		"an equality against an empty value is pushed to the reader but withheld from the metastore": {
			query:        `sum by (app) (count_over_time({app="x"} | level="" [1m]))`,
			wantColumns:  []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata: []string{"__error__", "__error_details__", "app", "level"},
			// The reader reduces an absent column against an empty value and keeps the row, but
			// a section holding no such column has no bloom entry, so the metastore would drop
			// exactly the sections the query must read.
			wantRowPredicates:       []logs.RowPredicate{logs.MetadataMatcherRowPredicate{Key: "level", Value: ""}},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "level"}},
		},
		"a filter on the pipeline error label is projected but not pushed as a predicate": {
			query:                   `sum by (app) (count_over_time({app="x"} | __error__="" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"a line filter reads the message and is pushed as a message predicate": {
			wantUnpushedExpr:        `sum by (app) (count_over_time({app="x"}[1m]))`,
			query:                   `sum by (app) (count_over_time({app="x"} |= "boom" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantRowPredicates:       []logs.RowPredicate{logs.LogMessageFilterRowPredicate{}},
			wantKeepLines:           []string{"boom", "a boom b"},
			wantRejectLines:         []string{"", "ok"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"chained line filters are pushed as one message predicate that requires all of them": {
			wantUnpushedExpr:        `sum by (app) (count_over_time({app="x"}[1m]))`,
			query:                   `sum by (app) (count_over_time({app="x"} != "a" |~ "b.*" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantRowPredicates:       []logs.RowPredicate{logs.LogMessageFilterRowPredicate{}},
			wantKeepLines:           []string{"b", "xbx"},
			wantRejectLines:         []string{"ab", "c"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"an or chain is pushed as one message predicate that keeps a line matching any operand": {
			wantUnpushedExpr:        `sum by (app) (count_over_time({app="x"}[1m]))`,
			query:                   `sum by (app) (count_over_time({app="x"} |= "a" or "b" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantRowPredicates:       []logs.RowPredicate{logs.LogMessageFilterRowPredicate{}},
			wantKeepLines:           []string{"a", "b", "xay"},
			wantRejectLines:         []string{"c", ""},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"a line filter after a parser is pushed and the parser reads only the metadata the query names and the error labels": {
			wantNeedReturningLine:   true,
			wantUnpushedExpr:        `sum by (app) (count_over_time({app="x"} | json [1m]))`,
			query:                   `sum by (app) (count_over_time({app="x"} | json |= "boom" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantRowPredicates:       []logs.RowPredicate{logs.LogMessageFilterRowPredicate{}},
			wantKeepLines:           []string{"boom"},
			wantRejectLines:         []string{"ok"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"line filters on both sides of a parser are pushed as one message predicate": {
			wantNeedReturningLine:   true,
			wantUnpushedExpr:        `sum by (app) (count_over_time({app="x"} | json [1m]))`,
			query:                   `sum by (app) (count_over_time({app="x"} |= "a" | json |= "b" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantRowPredicates:       []logs.RowPredicate{logs.LogMessageFilterRowPredicate{}},
			wantKeepLines:           []string{"ab", "xbxa"},
			wantRejectLines:         []string{"a", "b"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"a line filter after a label filter is pushed after the metadata predicate": {
			wantUnpushedExpr: `sum by (app) (count_over_time({app="x"} | level="error" [1m]))`,
			query:            `sum by (app) (count_over_time({app="x"} | level="error" |= "boom" [1m]))`,
			wantColumns:      []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:     []string{"__error__", "__error_details__", "app", "level"},
			wantRowPredicates: []logs.RowPredicate{
				logs.MetadataMatcherRowPredicate{Key: "level", Value: "error"},
				logs.LogMessageFilterRowPredicate{},
			},
			wantSectionPredicates:   []string{`level="error"`},
			wantKeepLines:           []string{"boom"},
			wantRejectLines:         []string{"ok"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app", "level"}},
		},
		"a line filter before a label filter is still pushed after the metadata predicate": {
			wantUnpushedExpr: `sum by (app) (count_over_time({app="x"} | level="error" [1m]))`,
			query:            `sum by (app) (count_over_time({app="x"} |= "boom" | level="error" [1m]))`,
			wantColumns:      []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:     []string{"__error__", "__error_details__", "app", "level"},
			wantRowPredicates: []logs.RowPredicate{
				logs.MetadataMatcherRowPredicate{Key: "level", Value: "error"},
				logs.LogMessageFilterRowPredicate{},
			},
			wantSectionPredicates:   []string{`level="error"`},
			wantKeepLines:           []string{"boom"},
			wantRejectLines:         []string{"ok"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app", "level"}},
		},
		"a line filter before a line_format is pushed and one after it is not": {
			wantNeedReturningLine:   true,
			wantUnpushedExpr:        `sum by (app) (count_over_time({app="x"} | line_format "{{.app}}" |= "b" [1m]))`,
			query:                   `sum by (app) (count_over_time({app="x"} |= "a" | line_format "{{.app}}" |= "b" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMetadata, logs.ColumnTypeMessage},
			wantRowPredicates:       []logs.RowPredicate{logs.LogMessageFilterRowPredicate{}},
			wantKeepLines:           []string{"a", "ab"},
			wantRejectLines:         []string{"b"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, AllMetadata: true},
		},
		"a line filter after a line_format is not pushed": {
			wantNeedReturningLine:   true,
			query:                   `sum by (app) (count_over_time({app="x"} | line_format "{{.app}}" |= "b" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMetadata, logs.ColumnTypeMessage},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, AllMetadata: true},
		},
		"a line filter after a decolorize is not pushed": {
			wantNeedReturningLine:   true,
			query:                   `sum by (app) (count_over_time({app="x"} | decolorize != "x" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"a line filter after an unpack is not pushed": {
			wantNeedReturningLine:   true,
			query:                   `sum by (app) (count_over_time({app="x"} | unpack |= "x" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"a line filter that keeps every line is dropped from the query and reads no message": {
			query:                   `sum by (app) (count_over_time({app="x"} |= "" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantUnpushedExpr:        `sum by (app) (count_over_time({app="x"}[1m]))`,
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"bytes_over_time with a line filter pushes the filter and still reads the line": {
			query:                   `sum by (app) (bytes_over_time({app="x"} |= "boom" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantRowPredicates:       []logs.RowPredicate{logs.LogMessageFilterRowPredicate{}},
			wantKeepLines:           []string{"boom"},
			wantRejectLines:         []string{"ok"},
			wantNeedReturningLine:   true,
			wantUnpushedExpr:        `sum by (app) (bytes_over_time({app="x"}[1m]))`,
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"an unwrap with a line filter pushes the filter and needs no line": {
			query:                   `sum by (app) (sum_over_time({app="x"} |= "boom" | unwrap duration [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "duration"},
			wantRowPredicates:       []logs.RowPredicate{logs.LogMessageFilterRowPredicate{}},
			wantKeepLines:           []string{"boom"},
			wantRejectLines:         []string{"ok"},
			wantUnpushedExpr:        `sum by (app) (sum_over_time({app="x"} | unwrap duration [1m]))`,
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app", "duration"}},
		},
		"a query's line filter is pushed and a delete's line filter is not": {
			wantNeedReturningLine:   true,
			wantUnpushedExpr:        `sum by (app) (count_over_time({app="x"}[1m]))`,
			query:                   `sum by (app) (count_over_time({app="x"} |= "boom" [1m]))`,
			deletes:                 []string{`{app="x"} |= "secret"`},
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantRowPredicates:       []logs.RowPredicate{logs.LogMessageFilterRowPredicate{}},
			wantKeepLines:           []string{"boom", "boom secret"},
			wantRejectLines:         []string{"secret"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"a metadata equality is pushed as a matcher predicate and given to the metastore": {
			query:                   `sum by (app) (count_over_time({app="x"} | level="error" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "level"},
			wantRowPredicates:       []logs.RowPredicate{logs.MetadataMatcherRowPredicate{Key: "level", Value: "error"}},
			wantSectionPredicates:   []string{`level="error"`},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "level"}},
		},
		"a column that is grouped on and filtered on is read once": {
			query:                   `sum by (level) (count_over_time({app="x"} | level="error" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "level"},
			wantRowPredicates:       []logs.RowPredicate{logs.MetadataMatcherRowPredicate{Key: "level", Value: "error"}},
			wantSectionPredicates:   []string{`level="error"`},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "level"}},
		},
		"a metadata inequality is pushed as a filter predicate": {
			query:                   `sum by (app) (count_over_time({app="x"} | level!="error" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "level"},
			wantRowPredicates:       []logs.RowPredicate{logs.MetadataFilterRowPredicate{Key: "level"}},
			wantSectionPredicates:   []string{`level!="error"`},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "level"}},
		},
		"an inequality before a parser is pushed as a filter predicate": {
			wantNeedReturningLine:   true,
			query:                   `sum by (app) (count_over_time({app="x"} | level!="error" | json [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "level"},
			wantRowPredicates:       []logs.RowPredicate{logs.MetadataFilterRowPredicate{Key: "level"}},
			wantSectionPredicates:   []string{`level!="error"`},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app", "level"}},
		},
		"an and inside one label filter pushes both sides": {
			query:        `sum by (app) (count_over_time({app="x"} | level="error" and pod="a" [1m]))`,
			wantColumns:  []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata: []string{"__error__", "__error_details__", "app", "level", "pod"},
			wantRowPredicates: []logs.RowPredicate{
				logs.MetadataMatcherRowPredicate{Key: "level", Value: "error"},
				logs.MetadataMatcherRowPredicate{Key: "pod", Value: "a"},
			},
			wantSectionPredicates:   []string{`level="error"`, `pod="a"`},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "level", "pod"}},
		},
		"both sides of an and are pushed": {
			query:        `sum by (app) (count_over_time({app="x"} | level="error" | pod="a" [1m]))`,
			wantColumns:  []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata: []string{"__error__", "__error_details__", "app", "level", "pod"},
			wantRowPredicates: []logs.RowPredicate{
				logs.MetadataMatcherRowPredicate{Key: "level", Value: "error"},
				logs.MetadataMatcherRowPredicate{Key: "pod", Value: "a"},
			},
			wantSectionPredicates:   []string{`level="error"`, `pod="a"`},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "level", "pod"}},
		},
		"neither side of an or is pushed because the other can satisfy the filter": {
			query:                   `sum by (app) (count_over_time({app="x"} | level="error" or pod="a" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "level", "pod"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "level", "pod"}},
		},
		"an or of equalities on one name is pushed as one regular expression filter and handed to the metastore": {
			query:                   `sum by (app) (count_over_time({app="x"} | level="error" or level="warn" or level="info" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "level"},
			wantRowPredicates:       []logs.RowPredicate{logs.MetadataFilterRowPredicate{Key: "level"}},
			wantSectionPredicates:   []string{`level=~"error|warn|info"`},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "level"}},
		},
		"an or of equalities quotes the characters of a regular expression": {
			query:                   `sum by (app) (count_over_time({app="x"} | level="a+b" or level="c" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "level"},
			wantRowPredicates:       []logs.RowPredicate{logs.MetadataFilterRowPredicate{Key: "level"}},
			wantSectionPredicates:   []string{`level=~"a\\+b|c"`},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "level"}},
		},
		"an or of equalities that holds an empty value keeps the rows with no value": {
			query:                   `sum by (app) (count_over_time({app="x"} | level="" or level="error" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "level"},
			wantRowPredicates:       []logs.RowPredicate{logs.MetadataFilterRowPredicate{Key: "level"}},
			wantSectionPredicates:   []string{`level=~"|error"`},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "level"}},
		},
		"an or with an inequality is not pushed": {
			query:                   `sum by (app) (count_over_time({app="x"} | level="error" or level!="warn" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "level"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "level"}},
		},
		"a matcher on a stream label is not pushed because the predicate cannot see that label": {
			query:        `sum by (app) (count_over_time({app="x"} | app="x" [1m]))`,
			streamLabels: []string{"app"},
			wantColumns:  []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata: []string{"__error__", "__error_details__", "app"},
			// The metastore still receives it: it decides per section whether the name is a
			// stream label there.
			wantSectionPredicates:   []string{`app="x"`},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"a line filter is still pushed when a matcher on a stream label is not": {
			wantUnpushedExpr:        `sum by (app) (count_over_time({app="x"} | app="x" [1m]))`,
			query:                   `sum by (app) (count_over_time({app="x"} | app="x" |= "boom" [1m]))`,
			streamLabels:            []string{"app"},
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantRowPredicates:       []logs.RowPredicate{logs.LogMessageFilterRowPredicate{}},
			wantKeepLines:           []string{"boom"},
			wantRejectLines:         []string{"ok"},
			wantSectionPredicates:   []string{`app="x"`},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"a parser reads the message, the metadata the query names and the error labels, and pushes nothing": {
			wantNeedReturningLine:   true,
			query:                   `sum by (app) (count_over_time({app="x"} | json | level="error" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "level"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app", "level"}},
		},
		"a metadata equality before a parser is pushed and the parser reads the message, the metadata the query names and the error labels": {
			wantNeedReturningLine:   true,
			query:                   `sum by (app) (count_over_time({app="x"} | level="error" | json [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "level"},
			wantRowPredicates:       []logs.RowPredicate{logs.MetadataMatcherRowPredicate{Key: "level", Value: "error"}},
			wantSectionPredicates:   []string{`level="error"`},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app", "level"}},
		},
		"the same name before and after a parser pushes only the first filter": {
			wantNeedReturningLine:   true,
			query:                   `sum by (app) (count_over_time({app="x"} | level="error" | json | level="warn" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "level"},
			wantRowPredicates:       []logs.RowPredicate{logs.MetadataMatcherRowPredicate{Key: "level", Value: "error"}},
			wantSectionPredicates:   []string{`level="error"`},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app", "level"}},
		},
		"a numeric filter before a metadata filter does not stop the pushdown": {
			wantNeedReturningLine:   true,
			query:                   `sum by (app) (count_over_time({app="x"} | status > 400 | level="error" | json [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "level", "status"},
			wantRowPredicates:       []logs.RowPredicate{logs.MetadataMatcherRowPredicate{Key: "level", Value: "error"}},
			wantSectionPredicates:   []string{`level="error"`},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app", "level", "status"}},
		},
		"an and with a filter on the error label still pushes the other side": {
			wantNeedReturningLine:   true,
			query:                   `sum by (app) (count_over_time({app="x"} | level="error" and __error__="" | json [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "level"},
			wantRowPredicates:       []logs.RowPredicate{logs.MetadataMatcherRowPredicate{Key: "level", Value: "error"}},
			wantSectionPredicates:   []string{`level="error"`},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app", "level"}},
		},
		"a filter on the error label after a numeric filter is not pushed": {
			query:                   `sum by (app) (count_over_time({app="x"} | duration > 1s | __error__="LabelFilterErr" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "duration"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "duration"}},
		},
		"an ip filter after a numeric filter is not pushed": {
			query:                   `sum by (app) (count_over_time({app="x"} | status > 400 | addr=ip("10.0.0.0/8") [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "addr", "app", "status"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "addr", "app", "status"}},
		},
		"a stream label name before a parser is not pushed to the reader but still goes to the metastore": {
			wantNeedReturningLine:   true,
			query:                   `sum by (app) (count_over_time({app="x"} | app="x" | json [1m]))`,
			streamLabels:            []string{"app"},
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantSectionPredicates:   []string{`app="x"`},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"a line filter and a metadata filter before a parser push the message predicate last": {
			wantNeedReturningLine: true,
			wantUnpushedExpr:      `sum by (app) (count_over_time({app="x"} | level="error" | json [1m]))`,
			query:                 `sum by (app) (count_over_time({app="x"} |= "boom" | level="error" | json [1m]))`,
			wantColumns:           []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:          []string{"__error__", "__error_details__", "app", "level"},
			wantRowPredicates: []logs.RowPredicate{
				logs.MetadataMatcherRowPredicate{Key: "level", Value: "error"},
				logs.LogMessageFilterRowPredicate{},
			},
			wantSectionPredicates:   []string{`level="error"`},
			wantKeepLines:           []string{"boom"},
			wantRejectLines:         []string{"ok"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app", "level"}},
		},
		"a line_format that ignores the line reads all metadata and no message": {
			query:                   `sum by (app) (count_over_time({app="x"} | line_format "{{.app}}" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMetadata},
			wantMetadataPrefetchSet: metadata.PrefetchSet{AllMetadata: true},
		},
		"a line_format that calls __line__ reads the message and all metadata": {
			wantNeedReturningLine:   true,
			query:                   `sum by (app) (count_over_time({app="x"} | line_format "{{ __line__ }}" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMetadata, logs.ColumnTypeMessage},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, AllMetadata: true},
		},
		"a label_format that renames reads all metadata and no message": {
			query:                   `sum by (app) (count_over_time({app="x"} | label_format pod=app [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMetadata},
			wantMetadataPrefetchSet: metadata.PrefetchSet{AllMetadata: true},
		},
		"a label_format that calls __line__ reads the message and all metadata": {
			wantNeedReturningLine:   true,
			query:                   `sum by (app) (count_over_time({app="x"} | label_format pod="{{ __line__ }}" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMetadata, logs.ColumnTypeMessage},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, AllMetadata: true},
		},
		"a label_format with a later template that ignores the line still reads the message": {
			wantNeedReturningLine:   true,
			query:                   `sum by (z) (count_over_time({app="x"} | label_format z="{{ __line__ }}", y="{{ .app }}" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMetadata, logs.ColumnTypeMessage},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, AllMetadata: true},
		},
		"an expression parser reads the message and all metadata, because a clash with a metadata key changes its result": {
			wantNeedReturningLine:   true,
			query:                   `sum by (b, zz) (count_over_time({app="x"} | logfmt a="x", b="y" [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMetadata, logs.ColumnTypeMessage},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, AllMetadata: true},
		},
		"a logfmt with a drop reads the message and only the grouping key and the error labels": {
			wantNeedReturningLine:   true,
			query:                   `sum by (detected_level) (count_over_time({app="x"} | logfmt | drop __error__, __error_details__ [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "detected_level"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "detected_level"}},
		},
		"a json parser with an empty nested key reads the clashing key behind a doubled suffix name": {
			wantNeedReturningLine:   true,
			query:                   `sum by (a__extracted) (count_over_time({app="x"} | json [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "a", "a_", "a__extracted"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "a", "a_", "a__extracted"}},
		},
		"a json parser with trailing blanks in a nested key reads the clashing key behind a longer run of underscores": {
			wantNeedReturningLine:   true,
			query:                   `sum by (a_b___extracted) (count_over_time({app="x"} | json [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "a_b", "a_b_", "a_b__", "a_b___extracted"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "a_b", "a_b_", "a_b__", "a_b___extracted"}},
		},
		"a json parser reads the clashing key behind a renamed key and extra underscores": {
			wantNeedReturningLine:   true,
			query:                   `sum by (k_extracted__extracted) (count_over_time({app="x"} | json [1m]))`,
			streamLabels:            []string{"k"},
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "k", "k_extracted", "k_extracted_", "k_extracted__extracted"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "k", "k_extracted", "k_extracted_", "k_extracted__extracted"}},
		},
		"a parser reads the clashing key behind a name that carries the suffix twice": {
			wantNeedReturningLine:   true,
			query:                   `sum by (k_extracted_extracted) (count_over_time({app="x"} | logfmt [1m]))`,
			streamLabels:            []string{"k"},
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "k", "k_extracted", "k_extracted_extracted"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "k", "k_extracted", "k_extracted_extracted"}},
		},
		"a drop and a keep read no message and only the grouping key and the error labels": {
			query:                   `sum by (app) (count_over_time({app="x"} | drop pod | keep app [1m]))`,
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"a delete with a label_format widens the projection to all metadata": {
			query:                   `sum by (app) (count_over_time({app="x"}[1m]))`,
			deletes:                 []string{`{app="x"} | label_format y=trace_id | y="abc"`},
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMetadata},
			wantMetadataPrefetchSet: metadata.PrefetchSet{AllMetadata: true},
		},
		"a delete with only stream matchers widens nothing": {
			query:                   `sum by (app) (count_over_time({app="x"}[1m]))`,
			deletes:                 []string{`{app="x"}`},
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"a delete with a line filter widens the projection to the message": {
			wantNeedReturningLine:   true,
			query:                   `sum by (app) (count_over_time({app="x"}[1m]))`,
			deletes:                 []string{`{app="x"} |= "secret"`},
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "app"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app"}},
		},
		"a delete with a metadata filter widens the projection to that key": {
			query:                   `sum by (app) (count_over_time({app="x"}[1m]))`,
			deletes:                 []string{`{app="x"} | trace_id="abc"`},
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "trace_id"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{MetadataNames: []string{"__error__", "__error_details__", "app", "trace_id"}},
		},
		"a delete with a parser widens the projection to the message and the metadata its filters name": {
			wantNeedReturningLine:   true,
			query:                   `sum by (app) (count_over_time({app="x"}[1m]))`,
			deletes:                 []string{`{app="x"} | json | level="error"`},
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "level"},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app", "level"}},
		},
		"a delete with a parser does not stop the query's own filter from being pushed": {
			wantNeedReturningLine:   true,
			query:                   `sum by (app) (count_over_time({app="x"} | level="error" [1m]))`,
			deletes:                 []string{`{app="x"} | json | trace_id="abc"`},
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMessage},
			wantMetadata:            []string{"__error__", "__error_details__", "app", "level", "trace_id"},
			wantRowPredicates:       []logs.RowPredicate{logs.MetadataMatcherRowPredicate{Key: "level", Value: "error"}},
			wantSectionPredicates:   []string{`level="error"`},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, MetadataNames: []string{"__error__", "__error_details__", "app", "level", "trace_id"}},
		},
		"a delete that reads neither the line nor an arbitrary label does not narrow a query that reads both": {
			wantNeedReturningLine:   true,
			query:                   `sum by (app) (count_over_time({app="x"} | line_format "{{ __line__ }}" [1m]))`,
			deletes:                 []string{`{app="x"} | trace_id="abc"`},
			wantColumns:             []logs.ColumnType{logs.ColumnTypeStreamID, logs.ColumnTypeTimestamp, logs.ColumnTypeMetadata, logs.ColumnTypeMessage},
			wantMetadataPrefetchSet: metadata.PrefetchSet{Message: true, AllMetadata: true},
		},
	}

	lines := []string{"", "boom", "ok", "a", "b", "ab", "c", "xbx", "a boom b", "boom secret", "x", `{"level":"error"}`, "level=error boom", "\x1b[31mboom\x1b[0m", "a=1 b=2", `{"a":{"":1}}`, "detected_level=warn", "k_extracted=v", `{"a":{"b  ":1}}`, `{"k_extracted":{"":"p"}}`}

	// requirePlanMatchesQuery checks the pushed read against the whole query. The pushed
	// predicates and line filter, then the unpushed query, must give the same samples and labels.
	// The unpushed extractor gets no line when the plan says nothing reads it. It gets only the
	// metadata keys that the plan returns. A stage that still reads the line, or a key the plan
	// leaves out, fails the check.
	//
	// The predicates read the stored metadata only, and an absent key reads as the empty value. A
	// predicate that drops a row the whole query keeps fails the check.
	requirePlanMatchesQuery := func(t *testing.T, expr syntax.SampleExpr, plan ProjectionPlan, streamLabelNames []string) {
		t.Helper()

		metadata := []labels.Labels{
			labels.EmptyLabels(),
			labels.FromStrings("level", "error", "duration", "3s", "latency", "2s", "status", "500"),
			labels.FromStrings("level", "info", "pod", "a", "duration", "x", "latency", "500ms", "status", "200"),
			labels.FromStrings("level", "warn"),
			labels.FromStrings("level", "a+b"),
			labels.FromStrings("level", "error", "noise", "n", "app", "m", "a", "m", "k", "m", "a_b", "m"),
		}

		streamLabelSet := map[string]struct{}{"app": {}}
		streamLabelPairs := []string{"app", "x"}
		for _, name := range streamLabelNames {
			if _, ok := streamLabelSet[name]; !ok {
				streamLabelSet[name] = struct{}{}
				streamLabelPairs = append(streamLabelPairs, name, "s")
			}
		}
		streamLabels := labels.FromStrings(streamLabelPairs...)
		_, _, predicates := plan.forStreams(streamLabelSet)

		keepsRow := func(md labels.Labels) bool {
			for _, predicate := range predicates {
				switch typed := predicate.(type) {
				case logs.MetadataMatcherRowPredicate:
					if md.Get(typed.Key) != typed.Value {
						return false
					}
				case logs.MetadataFilterRowPredicate:
					if !typed.Keep(typed.Key, md.Get(typed.Key)) {
						return false
					}
				}
			}
			return true
		}

		whole, err := expr.Extractor()
		require.NoError(t, err)
		pipeline := whole
		if unpushed := plan.UnpushedExpr(); unpushed != nil {
			pipeline, err = unpushed.Extractor()
			require.NoError(t, err)
		}
		wholeStream, pipelineStream := whole.ForStream(streamLabels), pipeline.ForStream(streamLabels)

		for _, line := range lines {
			for _, md := range metadata {
				want, wantOK := wholeStream.Process(0, logqllog.UnsafeBytes{UnsafeData: []byte(line)}, logqllog.UnsafeLabels{UnsafeData: md})

				var (
					got   logqllog.ExtractedSample
					gotOK = keepsRow(md) && (plan.lineFilter == nil || plan.lineFilter.Filter([]byte(line)))
				)
				if gotOK {
					input := []byte(line)
					if !plan.needReturningLine {
						input = nil
					}
					stored := md
					if !plan.needAllMetadata {
						stored = md.MatchLabels(true, plan.metadataNames...)
					}
					got, gotOK = pipelineStream.Process(0, logqllog.UnsafeBytes{UnsafeData: input}, logqllog.UnsafeLabels{UnsafeData: stored})
				}

				require.Equal(t, wantOK, gotOK, "line %q, metadata %s", line, md)
				if wantOK {
					require.Equal(t, want.Value, got.Value, "line %q, metadata %s", line, md)
					require.Equal(t, want.Labels.String(), got.Labels.String(), "line %q, metadata %s", line, md)
				}
			}
		}
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			expr, err := syntax.ParseSampleExpr(test.query)
			require.NoError(t, err)

			deletes := make([]syntax.LogSelectorExpr, 0, len(test.deletes))
			for _, selector := range test.deletes {
				parsed, err := syntax.ParseLogSelector(selector, true)
				require.NoError(t, err)
				deletes = append(deletes, parsed)
			}

			// The store builds the extractor first, and that rewrites the AST the plan walks.
			_, err = expr.Extractor()
			require.NoError(t, err)

			plan, err := NewProjectionPlan(expr, deletes)
			require.NoError(t, err)

			streamLabels := map[string]struct{}{}
			for _, name := range test.streamLabels {
				streamLabels[name] = struct{}{}
			}

			require.Equal(t, test.wantNeedReturningLine, plan.needReturningLine)
			require.Equal(t, test.wantMetadataPrefetchSet, plan.MetadataPrefetchSet())
			if test.wantUnpushedExpr == "" {
				require.Nil(t, plan.UnpushedExpr())
			} else {
				// A query with no stage left prints a space after the selector. Parse both sides to print
				// them alike.
				want, err := syntax.ParseSampleExpr(test.wantUnpushedExpr)
				require.NoError(t, err)
				got, err := syntax.ParseSampleExpr(plan.UnpushedExpr().String())
				require.NoError(t, err)
				require.Equal(t, want.String(), got.String())
			}
			requirePlanMatchesQuery(t, expr, plan, test.streamLabels)

			columns, metadata, predicates := plan.forStreams(streamLabels)
			require.Equal(t, test.wantColumns, columns)
			require.Equal(t, test.wantMetadata, metadata)
			requirePredicatesEqual(t, test.wantRowPredicates, predicates)

			if len(predicates) > 0 && plan.lineFilter != nil {
				message, ok := predicates[len(predicates)-1].(logs.LogMessageFilterRowPredicate)
				require.True(t, ok, "want the message predicate last, got %T", predicates[len(predicates)-1])

				for _, line := range test.wantKeepLines {
					require.True(t, message.Keep([]byte(line)), "line %q should be kept", line)
				}
				for _, line := range test.wantRejectLines {
					require.False(t, message.Keep([]byte(line)), "line %q should be dropped", line)
				}

				var (
					data    []byte
					offsets = []int32{0}
					want    []int32
				)
				for i, line := range lines {
					data = append(data, line...)
					offsets = append(offsets, int32(len(data)))
					if message.Keep([]byte(line)) {
						want = append(want, int32(i))
					}
				}
				require.NotNil(t, message.KeepBatch)
				require.Equal(t, want, message.KeepBatch(data, offsets, nil))
			}

			var sectionPredicates []string
			for _, matcher := range plan.sectionPredicates() {
				sectionPredicates = append(sectionPredicates, matcher.String())
			}
			require.Equal(t, test.wantSectionPredicates, sectionPredicates)
		})
	}
}

func TestMetadataPredicate(t *testing.T) {
	tests := map[string]struct {
		matcher    *labels.Matcher
		wantKeep   []string
		wantReject []string
	}{
		"an equality becomes a matcher predicate so the reader can skip pages by column statistics": {
			matcher: labels.MustNewMatcher(labels.MatchEqual, "level", "error"),
		},
		"an inequality becomes a filter predicate keeping the values that do not match": {
			matcher:    labels.MustNewMatcher(labels.MatchNotEqual, "level", "error"),
			wantKeep:   []string{"warn", ""},
			wantReject: []string{"error"},
		},
		"a regular expression becomes a filter predicate keeping the values that match": {
			matcher:    labels.MustNewMatcher(labels.MatchRegexp, "level", "err.*"),
			wantKeep:   []string{"error", "errno"},
			wantReject: []string{"warn"},
		},
		"a negated regular expression becomes a filter predicate keeping the values that do not match": {
			matcher:    labels.MustNewMatcher(labels.MatchNotRegexp, "level", "err.*"),
			wantKeep:   []string{"warn", ""},
			wantReject: []string{"error", "errno"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			predicate := metadataPredicate(test.matcher)

			if test.matcher.Type == labels.MatchEqual {
				require.Equal(t, logs.MetadataMatcherRowPredicate{Key: test.matcher.Name, Value: test.matcher.Value}, predicate)
				return
			}

			filter, ok := predicate.(logs.MetadataFilterRowPredicate)
			require.True(t, ok, "want a metadata filter, got %T", predicate)
			require.Equal(t, test.matcher.Name, filter.Key)
			for _, value := range test.wantKeep {
				require.True(t, filter.Keep(test.matcher.Name, value), "value %q should be kept", value)
			}
			for _, value := range test.wantReject {
				require.False(t, filter.Keep(test.matcher.Name, value), "value %q should be rejected", value)
			}
		})
	}
}

// requirePredicatesEqual compares row predicates, matching a MetadataFilterRowPredicate on its
// key alone because its Keep closure is not comparable.
func requirePredicatesEqual(t *testing.T, want, got []logs.RowPredicate) {
	t.Helper()
	require.Len(t, got, len(want))
	for i := range want {
		// Match a LogMessageFilterRowPredicate on its type alone, because its Keep closure is not
		// comparable.
		if _, ok := want[i].(logs.LogMessageFilterRowPredicate); ok {
			gotMessage, ok := got[i].(logs.LogMessageFilterRowPredicate)
			require.True(t, ok, "predicate %d: want a message filter, got %T", i, got[i])
			require.NotNil(t, gotMessage.Keep)
			continue
		}
		if wantFilter, ok := want[i].(logs.MetadataFilterRowPredicate); ok {
			gotFilter, ok := got[i].(logs.MetadataFilterRowPredicate)
			require.True(t, ok, "predicate %d: want a metadata filter, got %T", i, got[i])
			require.Equal(t, wantFilter.Key, gotFilter.Key)
			require.NotNil(t, gotFilter.Keep)
			continue
		}
		require.Equal(t, want[i], got[i])
	}
}

func TestNewProjectionPlan_ContainsFilters(t *testing.T) {
	lines := []string{"", "a", "b", "ab", "ba", "abc", "xyz", "level=error a"}

	for _, tc := range []struct {
		name         string
		query        string
		wantContains bool
	}{
		{name: "describes a chain of literal filters", query: `count_over_time({app="x"} |= "a" != "c" [1m])`, wantContains: true},
		{name: "describes literal filters on both sides of a stage that keeps the line", query: `count_over_time({app="x"} |= "a" | logfmt != "b" [1m])`, wantContains: true},
		{name: "does not describe a regular expression", query: `count_over_time({app="x"} |= "a" |~ "b+" [1m])`},
		{name: "does not describe an or of literals", query: `count_over_time({app="x"} |= "a" or "b" [1m])`},
		{name: "does not describe a query without line filters", query: `count_over_time({app="x"} | logfmt [1m])`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expr, err := syntax.ParseSampleExpr(tc.query)
			require.NoError(t, err)
			plan, err := NewProjectionPlan(expr, nil)
			require.NoError(t, err)

			if !tc.wantContains {
				require.Nil(t, plan.containsFilters)
				return
			}
			require.NotEmpty(t, plan.containsFilters)
			require.NotNil(t, plan.lineFilter)
			for _, line := range lines {
				want := plan.lineFilter.Filter([]byte(line))
				got := true
				for _, filter := range plan.containsFilters {
					if bytes.Contains([]byte(line), filter.Pattern) == filter.Negate {
						got = false
					}
				}
				require.Equal(t, want, got, "line %q", line)
			}
		})
	}
}
