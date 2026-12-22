package metastore

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
)

// IndexRun is the index objects of one run, which a query reads as one index.
// An index object of no run is a run of its own.
//
// A run splits the postings of one logs section across its index objects. A
// stream matches only if each matcher matches one of its labels, and the labels
// can sit in different index objects. So a query must read all index objects of
// a run with one stream selector.
//
// A run is never empty. Its entries share TableOfContentsPath and RunID.
type IndexRun []IndexEntry

// indexRuns groups entries into index runs. Each entry of no run is a run of
// its own. The runs and their entries keep the order of entries. The order
// does not matter to a query, because the stream selector unions the postings
// of every index object of a run.
func indexRuns(entries []IndexEntry) []IndexRun {
	type runKey struct {
		tocPath string
		runID   indexpointers.RunID
	}

	var (
		out  []IndexRun
		runs = make(map[runKey]int)
	)
	for _, entry := range entries {
		if entry.RunID == 0 {
			out = append(out, IndexRun{entry})
			continue
		}
		key := runKey{tocPath: entry.TableOfContentsPath, runID: entry.RunID}
		if i, ok := runs[key]; ok {
			out[i] = append(out[i], entry)
			continue
		}
		runs[key] = len(out)
		out = append(out, IndexRun{entry})
	}
	return out
}

// errIncompleteRun reports a run that the ToC lists only in part. A query
// that reads part of a run misses the streams whose labels sit in the index
// objects that the ToC does not list, and returns wrong results without an
// error.
var errIncompleteRun = errors.New("the ToC lists only part of an index run")

// checkLength returns an error that wraps errIncompleteRun if an index object
// of r records a run length other than the number of index objects of r. See
// [indexpointers.CheckRunLength].
//
// Call it before pruning r by posting key. The entries of a run share one
// time range, so a time filter keeps all of them or none, and only a ToC that
// lists part of the run gives fewer entries than the recorded length.
func (r IndexRun) checkLength() error {
	for _, entry := range r {
		pointer := indexpointers.IndexPointer{Path: entry.Path, RunID: entry.RunID, RunLength: entry.RunLength}
		if err := indexpointers.CheckRunLength(pointer, len(r)); err != nil {
			return fmt.Errorf("%w: %s: %w", errIncompleteRun, r, err)
		}
	}
	return nil
}

// maxLoggedRunPaths is the largest number of index object paths that
// [IndexRun.String] lists, so a log line of a large run stays short.
const maxLoggedRunPaths = 8

// String describes r for logs and errors. It names the paths of up to
// maxLoggedRunPaths index objects of r.
func (r IndexRun) String() string {
	first := r[0]
	if first.RunID == 0 {
		return first.Path
	}

	var paths strings.Builder
	for i, entry := range r[:min(len(r), maxLoggedRunPaths)] {
		if i > 0 {
			paths.WriteString(" ")
		}
		paths.WriteString(entry.Path)
	}
	if more := len(r) - maxLoggedRunPaths; more > 0 {
		fmt.Fprintf(&paths, " and %d more", more)
	}
	return fmt.Sprintf("run %d of %s [%s]", first.RunID, first.TableOfContentsPath, paths.String())
}

// withPostingsFor returns r with only the index objects that can hold a
// posting that matchers and predicates read. ok is false if no index object
// can.
//
// It keeps an index object if its posting key range overlaps a column that a
// matcher or predicate names, whatever the value. So it keeps every index
// object that the stream selector reads a row from:
//
//   - A stream matcher reads the label postings of its name.
//   - An equality predicate reads the bloom postings and the label postings of
//     its name.
//   - Other predicates read no postings.
//
// An index object with unknown posting key bounds can hold any posting, so it
// stays.
func (r IndexRun) withPostingsFor(matchers, predicates []*labels.Matcher) (_ IndexRun, ok bool) {
	type column struct {
		kind postings.PostingKind
		name string
	}

	var columns []column
	for _, m := range matchers {
		columns = append(columns, column{kind: postings.KindLabel, name: m.Name})
	}
	for _, p := range equalNonEmptyPredicates(predicates) {
		columns = append(columns,
			column{kind: postings.KindBloom, name: p.Name},
			column{kind: postings.KindLabel, name: p.Name},
		)
	}

	kept := make(IndexRun, 0, len(r))
	for _, entry := range r {
		if slices.ContainsFunc(columns, func(c column) bool { return entry.PostingKeys.OverlapsColumn(c.kind, c.name) }) {
			kept = append(kept, entry)
		}
	}
	if len(kept) == 0 {
		return nil, false
	}
	return kept, true
}

// equalNonEmptyPredicates returns the equality predicates of predicates. A bloom
// filter proves only that a value is absent, so only an equality can prune a
// section.
//
// It skips an equality with an empty value. That predicate matches the lines
// that lack the label, and no bloom holds those lines, so it cannot prune.
func equalNonEmptyPredicates(predicates []*labels.Matcher) []*labels.Matcher {
	var equal []*labels.Matcher
	for _, p := range predicates {
		if p != nil && p.Type == labels.MatchEqual && p.Value != "" {
			equal = append(equal, p)
		}
	}
	return equal
}
