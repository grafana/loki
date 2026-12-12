package print

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/fatih/color"

	"github.com/grafana/loki/v3/pkg/logcli/output"
	"github.com/grafana/loki/v3/pkg/logcli/util"
	"github.com/grafana/loki/v3/pkg/loghttp"
	logqlmodel "github.com/grafana/loki/v3/pkg/logql/model"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
)

type QueryResultPrinter struct {
	ShowLabelsKey       []string
	IgnoreLabelsKey     []string
	Quiet               bool
	FixedLabelsLen      int
	Forward             bool
	IncludeCommonLabels bool

	printedWarnings map[string]struct{}
}

func NewQueryResultPrinter(showLabelsKey []string, ignoreLabelsKey []string, quiet bool, fixedLabelsLen int, forward bool, includeCommonLabels bool) *QueryResultPrinter {
	return &QueryResultPrinter{
		ShowLabelsKey:       showLabelsKey,
		IgnoreLabelsKey:     ignoreLabelsKey,
		Quiet:               quiet,
		FixedLabelsLen:      fixedLabelsLen,
		Forward:             forward,
		IncludeCommonLabels: includeCommonLabels,
		printedWarnings:     make(map[string]struct{}),
	}
}

type streamEntryPair struct {
	entry  loghttp.Entry
	labels loghttp.LabelSet
	// streamKey identifies the stream the entry came from, using the labels as
	// returned by Loki (before common/ignored labels are removed for display).
	streamKey string
}

// BatchEntry is an entry printed at the end of a batch, together with the
// stream it belongs to, so that it can be recognised when the next batch
// overlaps with it.
type BatchEntry struct {
	loghttp.Entry
	streamKey string
}

func (r *QueryResultPrinter) PrintResult(value loghttp.ResultValue, out output.LogOutput, lastEntry []*BatchEntry) (int, []*BatchEntry, error) {
	length := -1
	var entry []*BatchEntry
	switch value.Type() {
	case logqlmodel.ValueTypeStreams:
		var err error
		length, entry, err = r.printStream(value.(loghttp.Streams), out, lastEntry)
		if err != nil {
			return 0, nil, err
		}
	case loghttp.ResultTypeScalar:
		if err := printScalar(value.(loghttp.Scalar)); err != nil {
			return 0, nil, err
		}
	case loghttp.ResultTypeMatrix:
		if err := printMatrix(value.(loghttp.Matrix)); err != nil {
			return 0, nil, err
		}
	case loghttp.ResultTypeVector:
		if err := printVector(value.(loghttp.Vector)); err != nil {
			return 0, nil, err
		}
	default:
		return 0, nil, fmt.Errorf("unable to print unsupported type: %v", value.Type())
	}
	return length, entry, nil
}

func (r *QueryResultPrinter) printStream(streams loghttp.Streams, out output.LogOutput, lastEntry []*BatchEntry) (int, []*BatchEntry, error) {
	common := commonLabels(streams)

	// Remove the labels we want to show from common
	if len(r.ShowLabelsKey) > 0 {
		common = matchLabels(false, common, r.ShowLabelsKey)
	}

	if len(common) > 0 && !r.Quiet {
		log.Println("Common labels:", color.RedString(common.String()))
	}

	if len(r.IgnoreLabelsKey) > 0 && !r.Quiet {
		log.Println("Ignoring labels key:", color.RedString(strings.Join(r.IgnoreLabelsKey, ",")))
	}

	if len(r.ShowLabelsKey) > 0 && !r.Quiet {
		log.Println("Print only labels key:", color.RedString(strings.Join(r.ShowLabelsKey, ",")))
	}

	// Remove ignored and common labels from the cached labels and
	// calculate the max labels length
	maxLabelsLen := r.FixedLabelsLen
	streamKeys := make([]string, len(streams))
	for i, s := range streams {
		streamKeys[i] = s.Labels.String()
		ls := s.Labels
		// Remove common labels
		if !r.IncludeCommonLabels {
			ls = subtract(s.Labels, common)
		}

		if len(r.ShowLabelsKey) > 0 {
			ls = matchLabels(true, ls, r.ShowLabelsKey)
		}

		// Remove ignored labels
		if len(r.IgnoreLabelsKey) > 0 {
			ls = matchLabels(false, ls, r.IgnoreLabelsKey)
		}

		// Overwrite existing Labels
		streams[i].Labels = ls

		// Update max labels length
		length := len(ls.String())
		if maxLabelsLen < length {
			maxLabelsLen = length
		}
	}

	// sort and display entries
	allEntries := make([]streamEntryPair, 0)

	for i, s := range streams {
		for _, e := range s.Entries {
			allEntries = append(allEntries, streamEntryPair{
				entry:     e,
				labels:    s.Labels,
				streamKey: streamKeys[i],
			})
		}
	}

	if len(allEntries) == 0 {
		return 0, nil, nil
	}

	if r.Forward {
		sort.Slice(allEntries, func(i, j int) bool { return allEntries[i].entry.Timestamp.Before(allEntries[j].entry.Timestamp) })
	} else {
		sort.Slice(allEntries, func(i, j int) bool { return allEntries[i].entry.Timestamp.After(allEntries[j].entry.Timestamp) })
	}

	printed := 0
	for _, e := range allEntries {
		// Skip the last entry if it overlaps, this happens because batching includes the last entry from the last batch
		if len(lastEntry) > 0 && e.entry.Timestamp.Equal(lastEntry[0].Timestamp) {
			skip := false
			// Because many logs can share a timestamp in the unlucky event a batch ends with a timestamp
			// shared by multiple entries we have to check all that were stored to see if we've already
			// printed them.
			for _, le := range lastEntry {
				if e.entry.Line == le.Line && e.streamKey == le.streamKey {
					skip = true
				}
			}
			if skip {
				continue
			}
		}
		if err := out.FormatAndPrintln(e.entry.Timestamp, e.labels, maxLabelsLen, e.entry.Line); err != nil {
			return 0, nil, err
		}
		printed++
	}

	// Loki allows multiple entries at the same timestamp, this is a bit of a mess if a batch ends
	// with an entry that shared multiple timestamps, so we need to keep a list of all these entries
	// because the next query is going to contain them too and we want to not duplicate anything already
	// printed.
	lel := []*BatchEntry{}
	// Start with the timestamp of the last entry
	le := allEntries[len(allEntries)-1].entry
	for i, e := range allEntries {
		// Save any entry which has this timestamp (most of the time this will only be the single last entry)
		if e.entry.Timestamp.Equal(le.Timestamp) {
			lel = append(lel, &BatchEntry{Entry: allEntries[i].entry, streamKey: allEntries[i].streamKey})
		}
	}

	return printed, lel, nil
}

func printMatrix(matrix loghttp.Matrix) error {
	// yes we are effectively unmarshalling and then immediately marshalling this object back to json.  we are doing this b/c
	// it gives us more flexibility with regard to output types in the future.  initially we are supporting just formatted json but eventually
	// we might add output options such as render to an image file on disk
	bytes, err := json.MarshalIndent(matrix, "", "  ")
	if err != nil {
		return fmt.Errorf("error marshalling matrix: %v", err)
	}

	fmt.Print(string(bytes))
	return nil
}

func printVector(vector loghttp.Vector) error {
	bytes, err := json.MarshalIndent(vector, "", "  ")
	if err != nil {
		return fmt.Errorf("error marshalling vector: %v", err)
	}

	fmt.Print(string(bytes))
	return nil
}

func printScalar(scalar loghttp.Scalar) error {
	bytes, err := json.MarshalIndent(scalar, "", "  ")
	if err != nil {
		return fmt.Errorf("error marshalling scalar: %v", err)
	}

	fmt.Print(string(bytes))
	return nil
}

type kvLogger struct {
	*tabwriter.Writer
}

func (k kvLogger) Log(keyvals ...interface{}) error {
	for i := 0; i < len(keyvals); i += 2 {
		fmt.Fprintln(k.Writer, color.BlueString("%s", keyvals[i]), "\t", fmt.Sprintf("%v", keyvals[i+1]))
	}
	k.Flush()
	return nil
}

func (r *QueryResultPrinter) PrintStats(stats stats.Result) {
	writer := tabwriter.NewWriter(os.Stderr, 0, 8, 0, '\t', 0)
	stats.Log(kvLogger{Writer: writer})
}

// PrintWarnings logs each distinct warning of a query once, because every batch of the query can return it again.
func (r *QueryResultPrinter) PrintWarnings(warnings []string) {
	for _, w := range warnings {
		if _, ok := r.printedWarnings[w]; ok {
			continue
		}
		r.printedWarnings[w] = struct{}{}
		log.Println("Warning:", w)
	}
}

func matchLabels(on bool, l loghttp.LabelSet, names []string) loghttp.LabelSet {
	return util.MatchLabels(on, l, names)
}

// return commonLabels labels between given labels set
func commonLabels(streams loghttp.Streams) loghttp.LabelSet {
	if len(streams) == 0 {
		return nil
	}

	result := streams[0].Labels
	for i := 1; i < len(streams); i++ {
		result = intersect(result, streams[i].Labels)
	}
	return result
}

// intersect two labels set
func intersect(a, b loghttp.LabelSet) loghttp.LabelSet {
	set := loghttp.LabelSet{}

	for ka, va := range a {
		if vb, ok := b[ka]; ok {
			if vb == va {
				set[ka] = va
			}
		}
	}
	return set
}

// subtract labels set b from labels set a
func subtract(a, b loghttp.LabelSet) loghttp.LabelSet {
	set := loghttp.LabelSet{}

	for ka, va := range a {
		if vb, ok := b[ka]; ok {
			if vb == va {
				continue
			}
		}
		set[ka] = va
	}
	return set
}
