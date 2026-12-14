package metastore

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
	serverutil "github.com/grafana/loki/v3/pkg/util/server"
)

// bloomModeTag is the query tag that selects the bloom lookup mode of a request. A client sets it
// in the X-Query-Tags header, for example `X-Query-Tags: bloom-mode=skip`. The key can also be
// written with an underscore, a dot, or no separator, and in any case.
const bloomModeTag = "bloom-mode"

// bloomLookupMode selects how a resolution reads the bloom filters of its equality predicates. The
// zero value is [bloomLookupCurrent].
type bloomLookupMode int

const (
	// bloomLookupCurrent tests the filters inside the reader. The reader downloads the pages of the
	// filter column when it opens. It skips only the pages that the statistics of the name column
	// prune. It is the mode of a request with no tag.
	bloomLookupCurrent bloomLookupMode = iota

	// bloomLookupSkip reads no filter. The resolution keeps every logs section that passes the
	// stream matchers and the time filter. The log readers then apply the predicates to more logs
	// sections.
	bloomLookupSkip

	// bloomLookupLazy downloads the filter pages of the predicate names only, and tests the
	// filters in the scanner.
	bloomLookupLazy

	bloomLookupModeCount
)

var bloomLookupModeNames = [bloomLookupModeCount]string{
	bloomLookupCurrent: "current",
	bloomLookupSkip:    "skip",
	bloomLookupLazy:    "lazy",
}

func (m bloomLookupMode) String() string { return bloomLookupModeNames[m] }

// bloomLookupRequest is what a request asks of the bloom lookup.
type bloomLookupRequest struct {
	// mode is the bloom lookup mode that the query tags select.
	mode bloomLookupMode

	// tagged is true when the query tags hold a bloom-mode tag. Only a tagged request writes log
	// lines. The log lines of the requests with no tag would flood the log.
	tagged bool

	// queryTags are the query tags of the request.
	queryTags string
}

// bloomLookupRequestFromContext returns what the query tags of ctx ask of the bloom lookup. It
// returns the errors of [bloomLookupModeFromContext].
func bloomLookupRequestFromContext(ctx context.Context) (bloomLookupRequest, error) {
	mode, tagged, err := bloomLookupModeFromContext(ctx)
	if err != nil {
		return bloomLookupRequest{}, err
	}
	return bloomLookupRequest{mode: mode, tagged: tagged, queryTags: httpreq.ExtractQueryTagsFromContext(ctx)}, nil
}

// bloomLookupModeFromContext returns the mode that the query tags of ctx select. A request with no
// bloom-mode tag gets [bloomLookupCurrent]. It also reports whether the query tags hold a
// bloom-mode tag.
//
// It returns a user error for:
//   - a bloom-mode tag with no value;
//   - a value that is not a mode;
//   - two different values;
//   - a bloom-mode tag that a missing comma glued to the end of another tag, such as
//     source=test bloom-mode=skip.
//
// The function does not fall back to the current mode. A fallback would skew a comparison of the
// modes with no sign. A user error is a client error, so the query frontend does not retry it.
func bloomLookupModeFromContext(ctx context.Context) (_ bloomLookupMode, tagged bool, _ error) {
	var (
		mode  bloomLookupMode
		found bool
	)
	for _, tag := range strings.Split(httpreq.ExtractQueryTagsFromContext(ctx), ",") {
		key, value, _ := strings.Cut(tag, "=")
		if normalizeTagKey(key) != normalizeTagKey(bloomModeTag) {
			if gluedTo, glued := gluedBloomModeTag(key, value); glued {
				return bloomLookupCurrent, false, serverutil.UserError(fmt.Sprintf("the query tag %s is not separated by a comma from the tag %q", bloomModeTag, gluedTo))
			}
			continue
		}

		parsed, err := parseBloomLookupMode(value)
		if err != nil {
			return bloomLookupCurrent, false, err
		}
		if found && parsed != mode {
			return bloomLookupCurrent, false, serverutil.UserError(fmt.Sprintf("the query tag %s has two different values: %s and %s", bloomModeTag, mode, parsed))
		}
		mode, found = parsed, true
	}
	return mode, found, nil
}

// normalizeTagKey returns s in lower case, without the characters that people use to separate
// words: the hyphen, the underscore, the dot and the space. It makes a tag key match whichever of
// these characters the client writes.
func normalizeTagKey(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '-', '_', '.', ' ':
			return -1
		}
		return unicode.ToLower(r)
	}, s)
}

func parseBloomLookupMode(value string) (bloomLookupMode, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	for mode, name := range bloomLookupModeNames {
		if name == value {
			return bloomLookupMode(mode), nil
		}
	}
	return bloomLookupCurrent, serverutil.UserError(fmt.Sprintf("unknown value %q of the query tag %s, want one of %s", value, bloomModeTag, strings.Join(bloomLookupModeNames[:], ", ")))
}

// gluedBloomModeTag reports whether the tag key=value holds a bloom-mode tag that a missing comma
// glued to it. If it does, it also returns the key of the tag that the bloom-mode tag is glued to.
// For the tag source=test bloom-mode=skip, it returns source.
//
// This happens in two cases. The key ends with the bloom-mode key after a space. Or a word of the
// value after its first word starts with the bloom-mode key and an equal sign. The first word of
// the value belongs to the tag itself.
func gluedBloomModeTag(key, value string) (tag string, glued bool) {
	name := normalizeTagKey(bloomModeTag)

	words := strings.Fields(value)
	for _, word := range words[min(1, len(words)):] {
		if wordKey, _, found := strings.Cut(word, "="); found && normalizeTagKey(wordKey) == name {
			return strings.TrimSpace(key), true
		}
	}

	keyWords := strings.Fields(key)
	for i := 1; i < len(keyWords); i++ {
		if normalizeTagKey(strings.Join(keyWords[i:], " ")) == name {
			return strings.Join(keyWords[:i], " "), true
		}
	}
	return "", false
}

// equalityPredicateNames returns the names of the equality predicates with a non-empty value,
// without a repeat. A bloom filter can test only such a predicate.
func equalityPredicateNames(predicates []*labels.Matcher) []string {
	var names []string
	for _, p := range equalNonEmptyPredicates(predicates) {
		if !slices.Contains(names, p.Name) {
			names = append(names, p.Name)
		}
	}
	return names
}

// readMode returns how the postings scanner reads the bloom rows in this mode. The skip mode reads
// no bloom row, so the function panics for it.
func (m bloomLookupMode) readMode() postings.BloomReadMode {
	switch m {
	case bloomLookupCurrent:
		return postings.BloomReadEager
	case bloomLookupLazy:
		return postings.BloomReadLazy
	default:
		panic(fmt.Sprintf("bloom lookup mode %d has no bloom read mode", m))
	}
}

// predicateOutcome is what a run lookup decides about one equality predicate for one candidate
// logs section.
type predicateOutcome int

const (
	// outcomeStreamLabel means that the predicate name is a stream label of the logs section. The
	// bloom filters index structured metadata only, so they cannot judge it.
	outcomeStreamLabel predicateOutcome = iota

	// outcomePass means that the filter of the logs section may hold the value.
	outcomePass

	// outcomeFail means that the logs section has no filter that may hold the value, and the
	// admission cannot tell why. An admission that an eager load made cannot tell a missing row
	// from a filter that rejects the value. The eager reader drops the rejected rows.
	outcomeFail

	// outcomeNoRow means that the logs section has no bloom row for the column. Only an admission
	// that a lazy load made can tell this.
	outcomeNoRow

	// outcomeFilterNegative means that the logs section has a bloom row, and its filter rejects the
	// value. Only an admission that a lazy load made can tell this.
	outcomeFilterNegative

	// outcomeSkipped means that the mode loads no admission, so the logs section stays.
	outcomeSkipped

	predicateOutcomeCount
)

var predicateOutcomeNames = [predicateOutcomeCount]string{
	outcomeStreamLabel:    "stream_label",
	outcomePass:           "pass",
	outcomeFail:           "fail",
	outcomeNoRow:          "no_row",
	outcomeFilterNegative: "filter_negative",
	outcomeSkipped:        "skipped",
}

func (o predicateOutcome) String() string { return predicateOutcomeNames[o] }

// admits reports whether a logs section stays when the predicate has this outcome.
func (o predicateOutcome) admits() bool {
	switch o {
	case outcomeStreamLabel, outcomePass, outcomeSkipped:
		return true
	case outcomeFail, outcomeNoRow, outcomeFilterNegative:
		return false
	default:
		panic(fmt.Sprintf("unknown predicate outcome %d", o))
	}
}

// allows reports whether a run lookup in this mode can give a predicate the outcome. The skip mode
// loads no admission, so it allows skipped only. The other modes never skip.
//
// A request can read an admission that another request loaded, in the other bloom read mode. So the
// outcome follows the admission, and the current and the lazy mode allow the same outcomes.
func (m bloomLookupMode) allows(o predicateOutcome) bool {
	if m == bloomLookupSkip {
		return o == outcomeSkipped
	}
	return m < bloomLookupModeCount && o != outcomeSkipped
}

// bloomPhase is a part of the load of an admission that the metrics time apart.
type bloomPhase int

const (
	// phaseOpenIndex is the time to open the index objects of the run and their postings sections.
	phaseOpenIndex bloomPhase = iota

	// phaseOpenLabelNames is the longest time that a postings section took to open the reader of the
	// label names.
	phaseOpenLabelNames

	// phaseOpenBloom is the longest time that a postings section took to open its bloom reader. The
	// current mode downloads the filter pages here.
	phaseOpenBloom

	// phaseScan is the time to read the bloom rows and the label names. The lazy mode downloads the
	// filter pages here.
	phaseScan

	bloomPhaseCount
)

var bloomPhaseNames = [bloomPhaseCount]string{
	phaseOpenIndex:      "open_index",
	phaseOpenLabelNames: "open_label_names",
	phaseOpenBloom:      "open_bloom",
	phaseScan:           "scan",
}

func (p bloomPhase) String() string { return bloomPhaseNames[p] }

// admissionScanStats holds what a stream selector measures about the readers of its predicate
// admissions, and about their scan. It is complete after [streamSelector.scanPredicateAdmissions].
type admissionScanStats struct {
	// openOtherReaders is the longest time that a postings section took to open its readers, except
	// the bloom reader. A selector of predicate admissions has no reader but the label names reader
	// besides the bloom reader.
	openOtherReaders time.Duration

	// openBloomReader is the longest time that a postings section took to open its bloom reader.
	openBloomReader time.Duration

	// namesBytes and bloomBytes are the stored page bytes that the readers of the label names and
	// the bloom readers downloaded from the index objects.
	namesBytes, bloomBytes int64

	// bloomRows is the number of bloom rows of the predicate names that the scan read. Only the
	// lazy read counts them. filterBytes and maxFilterBytes are the total and the largest marshaled
	// size of the filters of those rows.
	bloomRows, filterBytes, maxFilterBytes int64

	// rowNames maps each logs section to the predicate names that have a bloom row in it. Only the
	// lazy read fills it.
	rowNames map[postings.SectionRef]map[string]struct{}
}

// addBloomScan adds the bloom rows that a scan of one postings section read.
func (s *admissionScanStats) addBloomScan(scan postings.BloomHitsResult) {
	s.bloomRows += scan.RowsRead
	s.filterBytes += scan.FilterBytes
	s.maxFilterBytes = max(s.maxFilterBytes, scan.MaxFilterBytes)

	for ref, names := range scan.RowNames {
		if s.rowNames == nil {
			s.rowNames = make(map[postings.SectionRef]map[string]struct{})
		}
		dst := s.rowNames[ref]
		if dst == nil {
			dst = make(map[string]struct{})
			s.rowNames[ref] = dst
		}
		for name := range names {
			dst[name] = struct{}{}
		}
	}
}

// rowSectionsOf returns the logs sections that have a bloom row for name. The result is never nil.
func (s *admissionScanStats) rowSectionsOf(name string) map[postings.SectionRef]struct{} {
	sections := make(map[postings.SectionRef]struct{})
	for ref, names := range s.rowNames {
		if _, ok := names[name]; ok {
			sections[ref] = struct{}{}
		}
	}
	return sections
}

// admissionLoadStats holds what one load of a predicate admission measures. A load reads the bloom
// rows and the label names of one equality predicate in the index objects of one index run.
type admissionLoadStats struct {
	// mode is the bloom lookup mode of the request that started the load: current or lazy. The
	// skip mode loads no admission.
	mode bloomLookupMode

	// indexObjects is the number of index objects of the run. postingsSections is the number of
	// postings sections of the tenant that the load opened.
	indexObjects, postingsSections int

	// bloomSections lists the layout of each postings section that holds bloom rows. The metadata
	// of the sections gives it, so it costs no read.
	bloomSections []postings.BloomLayout

	// labelNamesBytes and bloomBytes are the stored page bytes that the readers of the label names
	// and the bloom readers downloaded from the index objects.
	labelNamesBytes, bloomBytes int64

	// bloomRows is the number of bloom rows of the predicate name that the load read. Only the lazy
	// mode counts them. filterBytes and maxFilterBytes are the total and the largest marshaled size
	// of the filters of those rows.
	bloomRows, filterBytes, maxFilterBytes int64

	// bloomHitSections, labelNameHitSections and bloomRowSections are the numbers of logs sections
	// in the admission, by kind. Only the lazy mode counts the sections with a bloom row.
	bloomHitSections, labelNameHitSections, bloomRowSections int

	// phases holds the duration of each phase.
	phases [bloomPhaseCount]time.Duration
}

// validate returns an error when the stats break one of their invariants. The invariants hold by
// construction, so an error means a bug in the code that fills the stats.
//
// The stats must keep these rules:
//   - the mode is current or lazy;
//   - no count, byte total or duration is negative;
//   - the largest filter is not larger than the sum of the filters;
//   - only the lazy mode counts bloom rows, filter sizes and sections with a bloom row;
//   - in the lazy mode every section with a bloom hit has a bloom row, and there are at least as
//     many rows as sections with a row.
func (s *admissionLoadStats) validate() error {
	if s.mode != bloomLookupCurrent && s.mode != bloomLookupLazy {
		return fmt.Errorf("the %d bloom lookup mode loads no admission", s.mode)
	}

	for _, total := range []struct {
		name  string
		value int64
	}{
		{"index objects", int64(s.indexObjects)},
		{"postings sections", int64(s.postingsSections)},
		{"label names bytes", s.labelNamesBytes},
		{"bloom bytes", s.bloomBytes},
		{"bloom rows", s.bloomRows},
		{"filter bytes", s.filterBytes},
		{"largest filter bytes", s.maxFilterBytes},
		{"sections with a bloom hit", int64(s.bloomHitSections)},
		{"sections with a label name hit", int64(s.labelNameHitSections)},
		{"sections with a bloom row", int64(s.bloomRowSections)},
	} {
		if total.value < 0 {
			return fmt.Errorf("%s is negative: %d", total.name, total.value)
		}
	}
	for phase, duration := range s.phases {
		if duration < 0 {
			return fmt.Errorf("the %s phase is negative: %s", bloomPhase(phase), duration)
		}
	}

	switch {
	case s.maxFilterBytes > s.filterBytes:
		return fmt.Errorf("the largest filter (%d bytes) is above the sum of the filters (%d bytes)", s.maxFilterBytes, s.filterBytes)
	case s.mode != bloomLookupLazy && (s.bloomRows != 0 || s.filterBytes != 0 || s.bloomRowSections != 0):
		return fmt.Errorf("the %s mode counts no bloom row, but the stats hold %d rows, %d filter bytes and %d sections with a row", s.mode, s.bloomRows, s.filterBytes, s.bloomRowSections)
	case s.mode == bloomLookupLazy && s.bloomHitSections > s.bloomRowSections:
		return fmt.Errorf("sections with a bloom hit (%d) are above sections with a bloom row (%d)", s.bloomHitSections, s.bloomRowSections)
	case s.mode == bloomLookupLazy && s.bloomRows < int64(s.bloomRowSections):
		return fmt.Errorf("bloom rows (%d) are below sections with a bloom row (%d)", s.bloomRows, s.bloomRowSections)
	}
	return nil
}

// runLookupStats holds what the lookup of one index run measures for a request with equality
// predicates. A lookup is one call of [ObjectMetastore.SectionsFromIndexRun].
//
// The counts are for the logs sections of the shard buckets of the request. They count a logs
// section once, although several buckets can list it.
type runLookupStats struct {
	// equalPredicates is the number of equality predicates that a bloom can judge.
	equalPredicates int

	// candidateSections is the number of logs sections that pass the stream matchers, before the
	// bloom lookup and the time window.
	candidateSections int

	// keptSections is the number of logs sections that remain after the bloom lookup and the time
	// window.
	keptSections int

	// keptSectionsWithoutBloom is the number of logs sections that would remain after the time
	// window alone. The difference with keptSections is the number of logs sections that the bloom
	// lookup removes.
	keptSectionsWithoutBloom int

	// outcomes counts the (logs section, predicate) pairs by outcome.
	outcomes [predicateOutcomeCount]int
}

// prunedSections returns the number of logs sections that the bloom lookup removed and that the
// time window alone would keep.
func (s *runLookupStats) prunedSections() int {
	return s.keptSectionsWithoutBloom - s.keptSections
}

// validate returns an error when the stats break one of their invariants. The invariants hold by
// construction, so an error means a bug in the code that fills the stats.
//
// For a lookup in the given mode, the stats must keep these rules:
//   - no count is negative;
//   - candidates >= logs sections kept without the bloom lookup >= logs sections kept;
//   - every candidate has one outcome for each equality predicate, and the mode allows each outcome;
//   - the skip mode keeps the same logs sections as the time window alone.
func (s *runLookupStats) validate(mode bloomLookupMode) error {
	var outcomes int
	for outcome, count := range s.outcomes {
		if count < 0 {
			return fmt.Errorf("the count of the %s outcome is negative: %d", predicateOutcome(outcome), count)
		}
		if count > 0 && !mode.allows(predicateOutcome(outcome)) {
			return fmt.Errorf("the %s mode cannot have the %s outcome, but the count is %d", mode, predicateOutcome(outcome), count)
		}
		outcomes += count
	}

	switch {
	case s.keptSections < 0:
		return fmt.Errorf("kept sections is negative: %d", s.keptSections)
	case s.keptSectionsWithoutBloom < s.keptSections:
		return fmt.Errorf("kept sections without the bloom lookup (%d) is below kept sections (%d)", s.keptSectionsWithoutBloom, s.keptSections)
	case s.candidateSections < s.keptSectionsWithoutBloom:
		return fmt.Errorf("candidate sections (%d) is below kept sections without the bloom lookup (%d)", s.candidateSections, s.keptSectionsWithoutBloom)
	case outcomes != s.candidateSections*s.equalPredicates:
		return fmt.Errorf("the outcomes (%d) differ from the candidate sections (%d) times the equality predicates (%d)", outcomes, s.candidateSections, s.equalPredicates)
	case mode == bloomLookupSkip && s.keptSections != s.keptSectionsWithoutBloom:
		return fmt.Errorf("the skip mode removes no section, but kept sections (%d) differ from kept sections without the bloom lookup (%d)", s.keptSections, s.keptSectionsWithoutBloom)
	}
	return nil
}

// measureLookup returns what the lookup of a request does to the logs sections that m lists in the
// shard buckets of hashRange. admissions holds one admission for each equality predicate, or none
// in the skip mode. The hash range must be valid. A nil range covers every shard bucket.
func (m *bucketedSelectorSectionMatches) measureLookup(mode bloomLookupMode, admissions predicateAdmissions, equalPredicates int, hashRange *streams.HashRange, window requestTimeWindow) runLookupStats {
	from, to := uint32(0), m.layout.Buckets()-1
	if hashRange != nil {
		from, to = m.layout.BucketRange(*hashRange)
	}

	// A logs section can sit in several shard buckets. The window keeps it when it keeps the section
	// in one of them.
	inWindow := make(map[postings.SectionRef]bool)
	for bucket := from; bucket <= to; bucket++ {
		for i := range m.byBucket[bucket] {
			match := &m.byBucket[bucket][i]
			_, _, _, ok := match.streamsInTimeWindow(window)
			inWindow[match.section] = inWindow[match.section] || ok
		}
	}

	stats := runLookupStats{equalPredicates: equalPredicates, candidateSections: len(inWindow)}
	for section, kept := range inWindow {
		admitted := true
		if mode == bloomLookupSkip {
			stats.outcomes[outcomeSkipped] += equalPredicates
		}
		for _, admission := range admissions {
			outcome := admission.outcome(section)
			stats.outcomes[outcome]++
			admitted = admitted && outcome.admits()
		}

		if !kept {
			continue
		}
		stats.keptSectionsWithoutBloom++
		if admitted {
			stats.keptSections++
		}
	}
	return stats
}

// outcome returns what the admission decides for a logs section.
func (a *predicateAdmission) outcome(section postings.SectionRef) predicateOutcome {
	if _, isStreamLabel := a.labelNameHitSections[section]; isStreamLabel {
		return outcomeStreamLabel
	}
	if _, hit := a.bloomHitSections[section]; hit {
		return outcomePass
	}
	if a.bloomRowSections == nil {
		return outcomeFail
	}
	if _, hasRow := a.bloomRowSections[section]; hasRow {
		return outcomeFilterNegative
	}
	return outcomeNoRow
}
