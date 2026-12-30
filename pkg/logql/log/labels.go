package log

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/prometheus/prometheus/model/labels"

	logqlerr "github.com/grafana/loki/v3/pkg/logql/errors"
)

// MaxParserFieldCacheSize is the maximum number of keys in one parser field cache.
const MaxParserFieldCacheSize = 1024

// maxLabelsResultCacheBytes is roughly how much memory one label cache can use before it is emptied.
// Too small slows down queries that see the same labels again. Too large adds up, as each query has its own cache.
const maxLabelsResultCacheBytes = 16 * 1024 * 1024 // 16 MiB

// labelsResultOverhead is the approximate size of a cached result without the text of its labels: the
// result itself, its place in the map and the unused space in its allocations.
const labelsResultOverhead = 170

// errorLabelsCount is how many labels appendErrorLabels can add: __error__ and __error_details__.
const errorLabelsCount = 2

var EmptyLabelsResult = NewLabelsResult(labels.EmptyLabels().String(), labels.StableHash(labels.EmptyLabels()), labels.EmptyLabels(), labels.EmptyLabels(), labels.EmptyLabels())

// LabelsResult is a computed labels result that contains the labels set with associated string and hash.
// The is mainly used for caching and returning labels computations out of pipelines and stages.
type LabelsResult interface {
	String() string
	Labels() labels.Labels
	Stream() labels.Labels
	StructuredMetadata() labels.Labels
	Parsed() labels.Labels
	Hash() uint64
}

// NewLabelsResult creates a new LabelsResult.
// It takes the string representation of the labels, the hash of the labels and the labels categorized.
func NewLabelsResult(allLabelsStr string, hash uint64, stream, structuredMetadata, parsed labels.Labels) LabelsResult {
	return &labelsResult{
		s:                  allLabelsStr,
		h:                  hash,
		stream:             stream,
		structuredMetadata: structuredMetadata,
		parsed:             parsed,
	}
}

type labelsResult struct {
	s string
	h uint64

	stream             labels.Labels
	structuredMetadata labels.Labels
	parsed             labels.Labels
}

func (l labelsResult) String() string {
	return l.s
}

func (l labelsResult) Labels() labels.Labels {
	size := l.stream.Len() + l.structuredMetadata.Len() + l.parsed.Len()
	b := labels.NewScratchBuilder(size)

	l.stream.Range(func(l labels.Label) {
		b.Add(l.Name, l.Value)
	})
	l.structuredMetadata.Range(func(l labels.Label) {
		b.Add(l.Name, l.Value)
	})
	l.parsed.Range(func(l labels.Label) {
		b.Add(l.Name, l.Value)
	})

	b.Sort()
	return b.Labels()
}

func (l labelsResult) Hash() uint64 {
	return l.h
}

func (l labelsResult) Stream() labels.Labels {
	return l.stream
}

func (l labelsResult) StructuredMetadata() labels.Labels {
	return l.structuredMetadata
}

func (l labelsResult) Parsed() labels.Labels {
	return l.parsed
}

type LabelCategory int

const (
	StreamLabel LabelCategory = iota
	StructuredMetadataLabel
	ParsedLabel
	InvalidCategory

	numValidCategories = 3
)

var allCategories = []LabelCategory{
	StreamLabel,
	StructuredMetadataLabel,
	ParsedLabel,
}

func categoriesContain(categories []LabelCategory, category LabelCategory) bool {
	for _, c := range categories {
		if c == category {
			return true
		}
	}
	return false
}

// labelsResultCache holds results by a key that the caller computes, up to about maxLabelsResultCacheBytes.
type labelsResultCache struct {
	results map[uint64]LabelsResult
	bytes   int
}

func newLabelsResultCache() labelsResultCache {
	return labelsResultCache{results: make(map[uint64]LabelsResult)}
}

func (c *labelsResultCache) get(key uint64) (LabelsResult, bool) {
	res, ok := c.results[key]
	return res, ok
}

// add stores res under key. If res does not fit, it empties the cache first, so that the cache follows the
// labels of the current lines.
func (c *labelsResultCache) add(key uint64, res LabelsResult) {
	size := labelsResultSize(res)
	if c.bytes+size > maxLabelsResultCacheBytes {
		clear(c.results)
		c.bytes = 0
	}
	c.results[key] = res
	c.bytes += size
}

// labelsResultSize returns the approximate number of bytes that a cached result takes.
func labelsResultSize(res LabelsResult) int {
	return labelsResultOverhead + len(res.String()) +
		int(res.Stream().ByteSize()+res.StructuredMetadata().ByteSize()+res.Parsed().ByteSize())
}

// BaseLabelsBuilder is a label builder used by pipeline and stages.
// Only one base builder is used and it contains cache for each LabelsBuilders.
//
// A BaseLabelsBuilder and the LabelsBuilders created from it share the result cache and the hasher.
// They are not safe for concurrent use.
type BaseLabelsBuilder struct {
	del []string
	add [numValidCategories][]labels.Label
	// nolint:structcheck
	// https://github.com/golangci/golangci-lint/issues/826
	err string
	// nolint:structcheck
	errDetails string

	groups                       []string
	baseMap                      map[string]string
	parserKeyHints               ParserHint       // label key hints for metric queries that allows to limit parser extractions to only this list of labels.
	labelFilterHints             LabelFilterHints // lets a parser skip a line that cannot pass a filter positioned later in the pipeline, or stop early once a label it just extracted already fails one.
	without, noLabels            bool
	referencedStructuredMetadata bool
	jsonPaths                    map[string][]string // Maps label names to their original JSON paths

	resultCache labelsResultCache
	hasher
}

// LabelsBuilder is the same as labels.Builder but tailored for this package.
type LabelsBuilder struct {
	base          labels.Labels
	buf           []labels.Label
	currentResult LabelsResult
	groupedResult LabelsResult

	*BaseLabelsBuilder
}

// NewBaseLabelsBuilderWithGrouping creates a new base labels builder with grouping to compute results.
func NewBaseLabelsBuilderWithGrouping(groups []string, parserKeyHints ParserHint, without, noLabels bool) *BaseLabelsBuilder {
	if parserKeyHints == nil {
		parserKeyHints = NoParserHints()
	}

	const labelsCapacity = 16
	return &BaseLabelsBuilder{
		del: make([]string, 0, 5),
		add: [numValidCategories][]labels.Label{
			StreamLabel:             make([]labels.Label, 0, labelsCapacity),
			StructuredMetadataLabel: make([]labels.Label, 0, labelsCapacity),
			ParsedLabel:             make([]labels.Label, 0, labelsCapacity),
		},
		resultCache:      newLabelsResultCache(),
		hasher:           newHasher(),
		groups:           groups,
		parserKeyHints:   parserKeyHints,
		labelFilterHints: NoLabelFilterHints(),
		noLabels:         noLabels,
		without:          without,
		jsonPaths:        make(map[string][]string),
	}
}

// NewBaseLabelsBuilder creates a new base labels builder.
func NewBaseLabelsBuilder() *BaseLabelsBuilder {
	return NewBaseLabelsBuilderWithGrouping(nil, NoParserHints(), false, false)
}

// WithLabelFilterHints sets the hints that let a parser skip a line that
// cannot pass a filter positioned later in the pipeline, or stop extracting
// a line early once a label it just extracted already fails one. Returns b
// for chaining.
func (b *BaseLabelsBuilder) WithLabelFilterHints(h LabelFilterHints) *BaseLabelsBuilder {
	if h == nil {
		h = NoLabelFilterHints()
	}
	b.labelFilterHints = h
	return b
}

// ForLabels creates a labels builder for a given labels set as base.
// The labels cache is shared across all created LabelsBuilders.
func (b *BaseLabelsBuilder) ForLabels(lbs labels.Labels, hash uint64) *LabelsBuilder {
	// Verify the cached result is for these exact labels: Hash can collide, and serving a colliding
	// stream's result would attribute this stream's output to the other stream's labels.
	if labelResult, ok := b.resultCache.get(hash); ok && labels.Equal(labelResult.Stream(), lbs) {
		res := &LabelsBuilder{
			base:              lbs,
			currentResult:     labelResult,
			BaseLabelsBuilder: b,
		}
		return res
	}
	labelResult := NewLabelsResult(lbs.String(), hash, lbs, labels.EmptyLabels(), labels.EmptyLabels())
	b.resultCache.add(hash, labelResult)
	res := &LabelsBuilder{
		base:              lbs,
		currentResult:     labelResult,
		BaseLabelsBuilder: b,
	}
	return res
}

// Reset clears all current state for the builder.
func (b *BaseLabelsBuilder) Reset() {
	b.del = b.del[:0]
	for k := range b.add {
		b.add[k] = b.add[k][:0]
	}
	b.err = ""
	b.errDetails = ""
	b.baseMap = nil
	b.parserKeyHints.Reset()
}

// ParserLabelHints returns a limited list of expected labels to extract for metric queries.
// Returns nil when it's impossible to hint labels extractions.
func (b *BaseLabelsBuilder) ParserLabelHints() ParserHint {
	return b.parserKeyHints
}

// LabelFilterHints returns the hints that let a parser skip a line that
// cannot pass a filter positioned later in the pipeline, or stop extracting
// a line early once a label it just extracted already fails one.
func (b *BaseLabelsBuilder) LabelFilterHints() LabelFilterHints {
	return b.labelFilterHints
}

func (b *BaseLabelsBuilder) hasDel() bool {
	return len(b.del) > 0
}

func (b *BaseLabelsBuilder) hasAdd() bool {
	for _, lbls := range b.add {
		if len(lbls) > 0 {
			return true
		}
	}
	return false
}

func (b *BaseLabelsBuilder) sizeAdd() int {
	var length int
	for _, lbls := range b.add {
		length += len(lbls)
	}
	return length
}

// SetErr sets the error and its details. The input details may be nil.
//
// The two go together, because each error owns its own details. A later stage that replaces the
// error must not inherit the details of the one before it.
func (b *LabelsBuilder) SetErr(err string, details error) *LabelsBuilder {
	b.err = err
	b.errDetails = ""
	if details != nil {
		b.errDetails = details.Error()
	}

	return b
}

// GetErr return the current error label value.
func (b *LabelsBuilder) GetErr() string {
	return b.err
}

// HasErr tells if the error label has been set.
func (b *LabelsBuilder) HasErr() bool {
	return b.err != ""
}

func (b *LabelsBuilder) SetErrorDetails(desc string) *LabelsBuilder {
	b.errDetails = desc
	return b
}

func (b *LabelsBuilder) ResetError() *LabelsBuilder {
	b.err = ""
	return b
}

func (b *LabelsBuilder) ResetErrorDetails() *LabelsBuilder {
	b.errDetails = ""
	return b
}

func (b *LabelsBuilder) GetErrorDetails() string {
	return b.errDetails
}

func (b *LabelsBuilder) HasErrorDetails() bool {
	return b.errDetails != ""
}

// HasInCategory returns whether the builder has the given key in the specified category.
func (b *LabelsBuilder) HasInCategory(key string, category LabelCategory) bool {
	return labelsContain(b.add[category], key)
}

// BaseHas returns whether the base labels have the given key, ignoring keys already removed by a previous stage (e.g. `drop`).
func (b *LabelsBuilder) BaseHas(key string) bool {
	if slices.Contains(b.del, key) {
		return false
	}
	return b.base.Has(key)
}

// GetWithCategory returns the value and the category of a labels key if it exists.
func (b *LabelsBuilder) GetWithCategory(key string) (string, LabelCategory, bool) {
	v, category, ok := b.getWithCategory(key)
	if category == StructuredMetadataLabel {
		b.referencedStructuredMetadata = true
	}

	return v, category, ok
}

// GetWithCategory returns the value and the category of a labels key if it exists.
func (b *LabelsBuilder) getWithCategory(key string) (string, LabelCategory, bool) {
	for category, lbls := range b.add {
		for _, l := range lbls {
			if l.Name == key {
				return l.Value, LabelCategory(category), true
			}
		}
	}
	for _, d := range b.del {
		if d == key {
			return "", InvalidCategory, false
		}
	}

	value := b.base.Get(key)

	if value != "" {
		return value, StreamLabel, true
	}

	return "", InvalidCategory, false
}

func (b *LabelsBuilder) Get(key string) (string, bool) {
	v, _, ok := b.GetWithCategory(key)
	return v, ok
}

// Del deletes the label of the given name.
func (b *LabelsBuilder) Del(ns ...string) *LabelsBuilder {
	for _, n := range ns {
		for category := range b.add {
			b.deleteWithCategory(LabelCategory(category), n)
		}
		b.del = append(b.del, n)
	}
	return b
}

// deleteWithCategory removes the label from the specified category
func (b *LabelsBuilder) deleteWithCategory(category LabelCategory, n string) {
	for i, l := range b.add[category] {
		if l.Name == n {
			b.add[category] = append(b.add[category][:i], b.add[category][i+1:]...)
		}
	}
}

// Set the name/value pair as a label.
// The value `v` may not be set if a category with higher preference already contains `n`.
// Category preference goes as Parsed > Structured Metadata > Stream.
func (b *LabelsBuilder) Set(category LabelCategory, n, v string) *LabelsBuilder {
	// Parsed takes precedence over Structured Metadata and Stream labels.
	// If category is Parsed, we delete `n` from the structured metadata and stream labels.
	if category == ParsedLabel {
		b.deleteWithCategory(StructuredMetadataLabel, n)
		b.deleteWithCategory(StreamLabel, n)
	}

	// Structured Metadata takes precedence over Stream labels.
	// If category is `StructuredMetadataLabel`,we delete `n` from the stream labels.
	// If `n` exists in the parsed labels, we won't overwrite it's value and we just return what we have.
	if category == StructuredMetadataLabel {
		b.deleteWithCategory(StreamLabel, n)
		if labelsContain(b.add[ParsedLabel], n) {
			return b
		}
	}

	// Finally, if category is `StreamLabel` and `n` already exists in either the structured metadata or
	// parsed labels, the `Set` operation is a noop and we return the unmodified labels builder.
	if category == StreamLabel {
		if labelsContain(b.add[StructuredMetadataLabel], n) || labelsContain(b.add[ParsedLabel], n) {
			return b
		}
	}

	for i, a := range b.add[category] {
		if a.Name == n {
			b.add[category][i].Value = v
			return b
		}
	}
	b.add[category] = append(b.add[category], labels.Label{Name: n, Value: v})

	if category == ParsedLabel {
		// We record parsed labels as extracted so that future parse stages can
		// quickly bypass any existing extracted fields.
		//
		// Note that because this is used for bypassing extracted fields, and
		// because parsed labels always take precedence over structured metadata
		// and stream labels, we must only call RecordExtracted for parsed labels.
		b.parserKeyHints.RecordExtracted(n)
	}
	return b
}

// Add the labels to the builder. If a label with the same name
// already exists in the base labels, a suffix is added to the name.
//
// Add does not copy the name and value strings of lbs, except a name that gets the duplicate
// suffix. The builder keeps them until the next call of Reset. With the slicelabels build, the
// labels that the builder returns can share them for longer.
func (b *LabelsBuilder) Add(category LabelCategory, lbs labels.Labels) *LabelsBuilder {
	lbs.Range(func(l labels.Label) {
		name := l.Name
		if b.BaseHas(name) {
			name = fmt.Sprintf("%s%s", name, DuplicateSuffix)

			// The renamed label can itself already be taken (e.g. by a stream label of that
			// exact name): in such case, we preserve the already existing one and the this value
			// gets dropped.
			if _, _, ok := b.getWithCategory(name); ok {
				return
			}
		}

		if name == logqlerr.ErrorLabel {
			b.err = l.Value
			return
		}

		if name == logqlerr.ErrorDetailsLabel {
			b.errDetails = l.Value
			return
		}

		b.Set(category, name, l.Value)
	})
	return b
}

// SetJSONPath sets the original JSON path parts that a label came from
func (b *LabelsBuilder) SetJSONPath(labelName string, jsonPath []string) *LabelsBuilder {
	b.jsonPaths[labelName] = jsonPath
	return b
}

// GetJSONPath gets the original JSON path parts for a given label if available
func (b *LabelsBuilder) GetJSONPath(labelName string) []string {
	path, ok := b.jsonPaths[labelName]
	if !ok {
		return nil
	}

	return path
}

func (b *LabelsBuilder) appendErrors(buf []labels.Label) []labels.Label {
	if b.err != "" {
		buf = append(buf, labels.Label{
			Name:  logqlerr.ErrorLabel,
			Value: b.err,
		})
	}
	if b.errDetails != "" {
		buf = append(buf, labels.Label{
			Name:  logqlerr.ErrorDetailsLabel,
			Value: b.errDetails,
		})
	}

	return buf
}

func (b *LabelsBuilder) UnsortedLabels(buf []labels.Label, categories ...LabelCategory) []labels.Label {
	if categories == nil {
		categories = allCategories
	}

	if !b.hasDel() && !b.hasAdd() && categoriesContain(categories, StreamLabel) {
		if buf == nil {
			buf = make([]labels.Label, 0, b.base.Len()+1) // +1 for error label.
		} else {
			buf = buf[:0]
		}

		b.base.Range(func(l labels.Label) {
			buf = append(buf, l)
		})

		if categoriesContain(categories, ParsedLabel) {
			buf = b.appendErrors(buf)
		}

		return buf
	}

	// In the general case, labels are removed, modified or moved
	// rather than added.
	if buf == nil {
		size := b.base.Len() + b.sizeAdd() + 1
		buf = make([]labels.Label, 0, size)
	} else {
		buf = buf[:0]
	}

	if categoriesContain(categories, StreamLabel) {
		b.base.Range(func(l labels.Label) {
			// Skip stream labels to be deleted
			for _, n := range b.del {
				if l.Name == n {
					return
				}
			}

			// Skip stream labels which value will be replaced by structured metadata
			if labelsContain(b.add[StructuredMetadataLabel], l.Name) {
				return
			}

			// Skip stream labels which value will be replaced by parsed labels
			if labelsContain(b.add[ParsedLabel], l.Name) {
				return
			}

			// Take value from stream label if present
			if value, found := findLabelValue(b.add[StreamLabel], l.Name); found {
				buf = append(buf, labels.Label{Name: l.Name, Value: value})
			} else {
				buf = append(buf, l)
			}
		})
	}

	if categoriesContain(categories, StructuredMetadataLabel) {
		for _, l := range b.add[StructuredMetadataLabel] {
			if labelsContain(b.add[ParsedLabel], l.Name) {
				continue
			}

			buf = append(buf, l)
		}
	}

	if categoriesContain(categories, ParsedLabel) {
		buf = append(buf, b.add[ParsedLabel]...)
	}
	if (b.HasErr() || b.HasErrorDetails()) && categoriesContain(categories, ParsedLabel) {
		buf = b.appendErrors(buf)
	}

	return buf
}

type stringMapPool struct {
	pool sync.Pool
}

func newStringMapPool() *stringMapPool {
	return &stringMapPool{
		pool: sync.Pool{
			New: func() interface{} {
				return make(map[string]string)
			},
		},
	}
}

func (s *stringMapPool) Get() map[string]string {
	m := s.pool.Get().(map[string]string)
	clear(m)
	return m
}

func (s *stringMapPool) Put(m map[string]string) {
	s.pool.Put(m)
}

var smp = newStringMapPool()

// puts labels entries into an existing map, it is up to the caller to
// properly clear the map if it is going to be reused
func (b *LabelsBuilder) IntoMap(m map[string]string) {
	if !b.hasDel() && !b.hasAdd() && !b.HasErr() {
		if b.baseMap == nil {
			b.baseMap = b.base.Map()
		}
		for k, v := range b.baseMap {
			m[k] = v
		}
		return
	}
	b.buf = b.UnsortedLabels(b.buf)
	// todo should we also cache maps since limited by the result ?
	// Maps also don't create a copy of the labels.
	for _, l := range b.buf {
		m[l.Name] = l.Value
	}
}

func (b *LabelsBuilder) Map() (map[string]string, bool) {
	if !b.hasDel() && !b.hasAdd() && !b.HasErr() {
		if b.baseMap == nil {
			b.baseMap = b.base.Map()
		}
		return b.baseMap, false
	}
	b.buf = b.UnsortedLabels(b.buf)
	// todo should we also cache maps since limited by the result ?
	// Maps also don't create a copy of the labels.
	res := smp.Get()
	for _, l := range b.buf {
		res[l.Name] = l.Value
	}
	return res, true
}

// LabelsResult returns the LabelsResult from the builder.
// No grouping is applied and the cache is used when possible.
func (b *LabelsBuilder) LabelsResult() LabelsResult {
	// unchanged path.
	if !b.hasDel() && !b.hasAdd() && !b.HasErr() {
		return b.currentResult
	}

	// Get all labels at once and look them up without allocations.
	b.buf = b.UnsortedLabels(b.buf)
	key := b.categorizedKey(b.buf)

	if cached, ok := b.resultCache.get(key); ok {
		return cached
	}

	lbls := labels.New(b.buf...)
	hash := b.Hash(lbls)

	// Now segregate the sorted labels into their categories
	var stream, meta, parsed []labels.Label

	for _, l := range b.buf {
		// Skip error labels for stream and meta categories
		if l.Name == logqlerr.ErrorLabel || l.Name == logqlerr.ErrorDetailsLabel {
			parsed = append(parsed, l)
			continue
		}

		// Check which category this label belongs to
		if labelsContain(b.add[ParsedLabel], l.Name) {
			parsed = append(parsed, l)
		} else if labelsContain(b.add[StructuredMetadataLabel], l.Name) {
			meta = append(meta, l)
		} else {
			stream = append(stream, l)
		}
	}

	result := NewLabelsResult(lbls.String(), hash, labels.New(stream...), labels.New(meta...), labels.New(parsed...))
	b.resultCache.add(key, result)

	return result
}

// categorizedKey returns the cache key for buf, the output of UnsortedLabels for all categories. It sorts
// each category of buf in place. Equal labels in different categories get different keys. If all are stream
// labels, the key is their hash, as in ForLabels and toUncategorizedResult.
func (b *LabelsBuilder) categorizedKey(buf []labels.Label) uint64 {
	metadata, parsed := len(b.add[StructuredMetadataLabel]), len(b.add[ParsedLabel])
	if b.err != "" {
		parsed++
	}
	if b.errDetails != "" {
		parsed++
	}

	// buf holds the stream labels, which are already sorted, then the structured metadata, then the parsed labels.
	parsedStart := len(buf) - parsed
	sortLabelPairsByName(buf[parsedStart-metadata : parsedStart])
	sortLabelPairsByName(buf[parsedStart:])

	// The counts mark where each category starts.
	return b.HashSorted(buf) ^ uint64(metadata)<<32 ^ uint64(parsed)
}

// sortLabelPairsByName sorts buf in place by Name, using the exact
// comparator labels.New uses internally - so hashing buf in this order
// (see hasher.HashSorted) produces the same hash labels.New(buf...)
// would, without first paying for its packed-string encoding.
func sortLabelPairsByName(buf []labels.Label) {
	slices.SortFunc(buf, func(a, b labels.Label) int { return strings.Compare(a.Name, b.Name) })
}

func labelsContain(labels []labels.Label, name string) bool {
	for _, l := range labels {
		if l.Name == name {
			return true
		}
	}
	return false
}

func findLabelValue(labels []labels.Label, name string) (string, bool) {
	for _, l := range labels {
		if l.Name == name {
			return l.Value, true
		}
	}
	return "", false
}

func (b *BaseLabelsBuilder) toUncategorizedResult(buf []labels.Label) LabelsResult {
	sortLabelPairsByName(buf)
	hash := b.HashSorted(buf)
	if cached, ok := b.resultCache.get(hash); ok {
		return cached
	}

	lbls := labels.New(buf...)
	res := NewLabelsResult(lbls.String(), hash, lbls, labels.EmptyLabels(), labels.EmptyLabels())
	b.resultCache.add(hash, res)
	return res
}

// GroupedLabels returns the LabelsResult from the builder.
// Groups are applied and the cache is used when possible.
//
// The special error labels that carry a pipeline error survive the grouping.
func (b *LabelsBuilder) GroupedLabels() LabelsResult {
	if b.noLabels {
		return b.toNoLabelsGroup()
	}
	// Fast path when no stage changed a label. Both results it returns are memoized for the whole
	// stream, so an errored line takes the slow path below instead of polluting the cached value.
	if !b.hasDel() && !b.hasAdd() && !b.HasErr() {
		if len(b.groups) == 0 {
			return b.currentResult
		}
		return b.toBaseGroup()
	}
	// no grouping
	if len(b.groups) == 0 {
		return b.LabelsResult()
	}

	if b.without {
		return b.toWithoutGroup()
	}
	return b.toByGroup()
}

// toNoLabelsGroup returns the GroupedLabels result for a `by ()` grouping, which emits one
// unlabeled series.
func (b *LabelsBuilder) toNoLabelsGroup() LabelsResult {
	if !b.HasErr() {
		return EmptyLabelsResult
	}

	if b.buf == nil {
		b.buf = make([]labels.Label, 0, errorLabelsCount)
	} else {
		b.buf = b.buf[:0]
	}

	// The grouping keeps no label, but the error still has to reach the output.
	b.buf = b.appendErrorLabels(b.buf)
	return b.toUncategorizedResult(b.buf)
}

// toByGroup returns the GroupedLabels result for a `by (...)` grouping.
func (b *LabelsBuilder) toByGroup() LabelsResult {
	if b.buf == nil {
		b.buf = make([]labels.Label, 0, len(b.groups)+errorLabelsCount)
	} else {
		b.buf = b.buf[:0]
	}
Outer:
	for _, g := range b.groups {
		for category, la := range b.add {
			for _, l := range la {
				if g == l.Name {
					if LabelCategory(category) == StructuredMetadataLabel {
						b.referencedStructuredMetadata = true
					}
					b.buf = append(b.buf, l)
					continue Outer
				}
			}
		}

		// A deleted stream label is gone, but a label added after the delete (e.g. by a parser) is not.
		if slices.Contains(b.del, g) {
			continue
		}

		value := b.base.Get(g)
		if value != "" {
			b.buf = append(b.buf, labels.Label{Name: g, Value: value})
		}
	}
	b.buf = b.appendErrorLabels(b.buf)
	return b.toUncategorizedResult(b.buf)
}

// toWithoutGroup returns the GroupedLabels result for a `without (...)` grouping.
func (b *LabelsBuilder) toWithoutGroup() LabelsResult {
	if b.buf == nil {
		size := b.base.Len() + b.sizeAdd() - len(b.del) - len(b.groups)
		if size < 0 {
			size = 0
		}
		b.buf = make([]labels.Label, 0, size+errorLabelsCount)
	} else {
		b.buf = b.buf[:0]
	}

	b.base.Range(func(l labels.Label) {
		for _, n := range b.del {
			if l.Name == n {
				return
			}
		}
		for _, lbls := range b.add {
			for _, la := range lbls {
				if l.Name == la.Name {
					return
				}
			}
		}
		for _, lg := range b.groups {
			if l.Name == lg {
				return
			}
		}
		b.buf = append(b.buf, l)
	})

	for category, lbls := range b.add {
	OuterAdd:
		for _, la := range lbls {
			for _, lg := range b.groups {
				if la.Name == lg {
					if LabelCategory(category) == StructuredMetadataLabel {
						b.referencedStructuredMetadata = true
					}
					continue OuterAdd
				}
			}
			b.buf = append(b.buf, la)
		}
	}

	b.buf = b.appendErrorLabels(b.buf)
	return b.toUncategorizedResult(b.buf)
}

// toBaseGroup returns the grouping applied to the base labels, memoized for the whole stream.
// It carries no error label, so a line with an error must not use it.
func (b *LabelsBuilder) toBaseGroup() LabelsResult {
	if b.groupedResult != nil {
		return b.groupedResult
	}
	var lbs labels.Labels
	if b.without {
		lbs = labels.NewBuilder(b.base).Del(b.groups...).Labels()
	} else {
		lbs = labels.NewBuilder(b.base).Keep(b.groups...).Labels()
	}
	res := NewLabelsResult(lbs.String(), labels.StableHash(lbs), lbs, labels.EmptyLabels(), labels.EmptyLabels())
	b.groupedResult = res
	return res
}

// appendErrorLabels returns buf with the labels that report the pipeline error, which grouping does
// not keep. It returns buf unchanged when the builder holds no error.
//
// appendErrorLabels compacts buf in place, so the caller must use the returned slice.
func (b *LabelsBuilder) appendErrorLabels(buf []labels.Label) []labels.Label {
	if !b.HasErr() {
		return buf
	}

	// The builder owns the error, so its values win. The input buf can already hold __error__ or
	// __error_details__: keeping them, instead of the builder's error, would make the two labels
	// report different errors.
	buf = slices.DeleteFunc(buf, func(l labels.Label) bool {
		return l.Name == logqlerr.ErrorLabel || l.Name == logqlerr.ErrorDetailsLabel
	})

	buf = append(buf, labels.Label{Name: logqlerr.ErrorLabel, Value: b.err})
	if b.errDetails != "" {
		buf = append(buf, labels.Label{Name: logqlerr.ErrorDetailsLabel, Value: b.errDetails})
	}

	return buf
}

// parserFieldCache maps a key to a label name and an extract flag. The flag is false when the
// parser never extracts the key.
//
// The cache keeps the answer from the first line that has the key. Use one cache for one set of hints.
type parserFieldCache map[string]parserField

type parserField struct {
	labelName string
	extract   bool
}

// get returns the label name of key and whether the parser can extract it. The flag is false when
// the parser never extracts the key. The label name has no meaning in that case.
//
// get calls sanitize and reads hints only when the cache has no entry for key. sanitize returns the
// label name of the key and whether the key gives a label.
func (c parserFieldCache) get(key []byte, hints ParserHint, sanitize func() (string, bool)) (string, bool) {
	// A parser renames a key that collides with a stream or metadata label by adding DuplicateSuffix.
	// It then checks the hints again with the new name. So get reports false only when the hints
	// reject both names, and the caller can skip the key before the collision lookups. A caller that
	// renames in another way cannot rely on a false flag.
	return c.lookup(key, func() (string, bool) {
		labelName, valid := sanitize()
		extract := valid && (hints.ShouldExtract(labelName) || hints.ShouldExtract(labelName+DuplicateSuffix))
		return labelName, extract
	})
}

// lookup returns the answer that resolve gave for key. It calls resolve only when the cache has no
// entry for key.
func (c parserFieldCache) lookup(key []byte, resolve func() (string, bool)) (string, bool) {
	field, found := c[string(key)]
	if found {
		return field.labelName, field.extract
	}
	labelName, extract := resolve()
	// Log lines supply most keys, so their number has no bound. A full cache stops storing keys, and
	// lookup then calls resolve on every call for a key that it does not hold.
	if len(c) < MaxParserFieldCacheSize {
		c[string(key)] = parserField{labelName: labelName, extract: extract}
	}
	return labelName, extract
}
