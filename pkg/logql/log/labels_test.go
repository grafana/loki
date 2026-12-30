package log

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	logqlerr "github.com/grafana/loki/v3/pkg/logql/errors"
)

func TestLabelsBuilder_Get(t *testing.T) {
	lbs := labels.FromStrings("already", "in")
	b := NewBaseLabelsBuilder().ForLabels(lbs, labels.StableHash(lbs))
	b.Reset()
	b.Set(StructuredMetadataLabel, "foo", "bar")
	b.Set(ParsedLabel, "bar", "buzz")

	_, category, ok := b.GetWithCategory("bar")
	require.Equal(t, ParsedLabel, category)
	require.True(t, ok)
	require.False(t, b.referencedStructuredMetadata)

	_, category, ok = b.GetWithCategory("foo")
	require.Equal(t, StructuredMetadataLabel, category)
	require.True(t, ok)
	require.True(t, b.referencedStructuredMetadata)

	b.Del("foo")
	_, _, ok = b.GetWithCategory("foo")
	require.False(t, ok)
	v, category, ok := b.GetWithCategory("bar")
	require.True(t, ok)
	require.Equal(t, "buzz", v)
	require.Equal(t, ParsedLabel, category)
	v, category, ok = b.GetWithCategory("already")
	require.True(t, ok)
	require.Equal(t, "in", v)
	require.Equal(t, StreamLabel, category)
	b.Del("bar")
	_, _, ok = b.GetWithCategory("bar")
	require.False(t, ok)
	b.Del("already")
	_, _, ok = b.GetWithCategory("already")
	require.False(t, ok)
}

func TestLabelsBuilder_BaseHas(t *testing.T) {
	lbs := labels.FromStrings("already", "in")
	b := NewBaseLabelsBuilder().ForLabels(lbs, labels.StableHash(lbs))
	b.Reset()
	require.True(t, b.BaseHas("already"))
	require.False(t, b.BaseHas("missing"))

	b.Del("already")
	require.False(t, b.BaseHas("already"))
}

func TestLabelsBuilder_GroupedLabels_ByAfterDelete(t *testing.T) {
	lbs := labels.FromStrings("app", "a", "name", "stream")
	b := NewBaseLabelsBuilderWithGrouping([]string{"name"}, nil, false, false).ForLabels(lbs, labels.StableHash(lbs))

	// A deleted stream label is not grouped on.
	b.Reset()
	b.Del("name")
	require.Equal(t, labels.EmptyLabels(), b.GroupedLabels().Labels())

	// A label added after the delete is.
	b.Reset()
	b.Del("name")
	b.Set(ParsedLabel, "name", "parsed")
	require.Equal(t, labels.FromStrings("name", "parsed"), b.GroupedLabels().Labels())
}

func TestLabelsBuilder_LabelsError(t *testing.T) {
	lbs := labels.FromStrings("already", "in")
	b := NewBaseLabelsBuilder().ForLabels(lbs, labels.StableHash(lbs))
	b.Reset()
	b.SetErr("err", nil)
	lbsWithErr := b.LabelsResult()

	expectedLbs := labels.FromStrings(
		logqlerr.ErrorLabel, "err",
		"already", "in",
	)
	require.Equal(t, expectedLbs, lbsWithErr.Labels())
	require.Equal(t, expectedLbs.String(), lbsWithErr.String())
	require.Equal(t, labels.StableHash(expectedLbs), lbsWithErr.Hash())
	require.Equal(t, labels.FromStrings("already", "in"), lbsWithErr.Stream())
	require.Equal(t, labels.EmptyLabels(), lbsWithErr.StructuredMetadata())
	require.Equal(t, labels.FromStrings(logqlerr.ErrorLabel, "err"), lbsWithErr.Parsed())

	// make sure the original labels is unchanged.
	require.Equal(t, labels.FromStrings("already", "in"), lbs)
}

func TestLabelsBuilder_LabelsErrorFromAdd(t *testing.T) {
	lbs := labels.FromStrings("already", "in")
	b := NewBaseLabelsBuilder().ForLabels(lbs, labels.StableHash(lbs))
	b.Reset()

	// This works for any category
	b.Add(StructuredMetadataLabel, labels.FromStrings(logqlerr.ErrorLabel, "test error", logqlerr.ErrorDetailsLabel, "test details"))
	lbsWithErr := b.LabelsResult()

	expectedLbs := labels.FromStrings(
		logqlerr.ErrorLabel, "test error",
		logqlerr.ErrorDetailsLabel, "test details",
		"already", "in",
	)
	require.Equal(t, expectedLbs, lbsWithErr.Labels())
	require.Equal(t, expectedLbs.String(), lbsWithErr.String())
	require.Equal(t, labels.StableHash(expectedLbs), lbsWithErr.Hash())
	require.Equal(t, labels.FromStrings("already", "in"), lbsWithErr.Stream())
	require.Equal(t, labels.EmptyLabels(), lbsWithErr.StructuredMetadata())
	require.Equal(t, labels.FromStrings(logqlerr.ErrorLabel, "test error", logqlerr.ErrorDetailsLabel, "test details"), lbsWithErr.Parsed())

	// make sure the original labels is unchanged.
	require.Equal(t, labels.FromStrings("already", "in"), lbs)
}

func TestLabelsBuilder_IntoMap(t *testing.T) {
	strs := []string{
		"namespace", "loki",
		"job", "us-central1/loki",
		"cluster", "us-central1",
		"ToReplace", "text",
	}
	lbs := labels.FromStrings(strs...)

	t.Run("it still copies the map after a Reset", func(t *testing.T) {
		b := NewBaseLabelsBuilder().ForLabels(lbs, labels.StableHash(lbs))

		m := map[string]string{}
		b.IntoMap(m)

		require.Equal(t, map[string]string{
			"namespace": "loki",
			"job":       "us-central1/loki",
			"cluster":   "us-central1",
			"ToReplace": "text",
		}, m)

		b.Reset()

		m2 := map[string]string{}
		b.IntoMap(m2)
		require.Equal(t, map[string]string{
			"namespace": "loki",
			"job":       "us-central1/loki",
			"cluster":   "us-central1",
			"ToReplace": "text",
		}, m2)
	})

	t.Run("it can copy the map several times", func(t *testing.T) {
		b := NewBaseLabelsBuilder().ForLabels(lbs, labels.StableHash(lbs))

		m := map[string]string{}
		b.IntoMap(m)

		require.Equal(t, map[string]string{
			"namespace": "loki",
			"job":       "us-central1/loki",
			"cluster":   "us-central1",
			"ToReplace": "text",
		}, m)

		m2 := map[string]string{}
		b.IntoMap(m2)
		require.Equal(t, map[string]string{
			"namespace": "loki",
			"job":       "us-central1/loki",
			"cluster":   "us-central1",
			"ToReplace": "text",
		}, m2)
	})
}

func TestLabelsBuilder_LabelsResult(t *testing.T) {
	strs := []string{
		"namespace", "loki",
		"job", "us-central1/loki",
		"cluster", "us-central1",
		"ToReplace", "text",
	}
	lbs := labels.FromStrings(strs...)
	b := NewBaseLabelsBuilder().ForLabels(lbs, labels.StableHash(lbs))
	b.Reset()
	assertLabelResult(t, lbs, b.LabelsResult())
	b.SetErr("err", nil)
	withErr := labels.FromStrings(append(strs, logqlerr.ErrorLabel, "err")...)
	assertLabelResult(t, withErr, b.LabelsResult())

	b.Set(StructuredMetadataLabel, "foo", "bar")
	b.Set(StreamLabel, "namespace", "tempo")
	b.Set(ParsedLabel, "buzz", "fuzz")
	b.Set(ParsedLabel, "ToReplace", "other")
	b.Del("job")

	expectedStreamLbls := labels.FromStrings(
		"namespace", "tempo",
		"cluster", "us-central1",
	)
	expectedStucturedMetadataLbls := labels.FromStrings(
		"foo", "bar",
	)
	expectedParsedLbls := labels.FromStrings(
		logqlerr.ErrorLabel, "err",
		"buzz", "fuzz",
		"ToReplace", "other",
	)

	expected := mergeLabels(expectedStreamLbls, expectedStucturedMetadataLbls, expectedParsedLbls)

	assertLabelResult(t, expected, b.LabelsResult())
	// cached.
	assertLabelResult(t, expected, b.LabelsResult())

	actual := b.LabelsResult()
	assert.Equal(t, expectedStreamLbls, actual.Stream())
	assert.Equal(t, expectedStucturedMetadataLbls, actual.StructuredMetadata())
	assert.Equal(t, expectedParsedLbls, actual.Parsed())

	b.Reset()
	b.Set(StreamLabel, "namespace", "tempo")
	b.Set(StreamLabel, "bazz", "tazz")
	b.Set(StructuredMetadataLabel, "bazz", "sazz")
	b.Set(ParsedLabel, "ToReplace", "other")

	expectedStreamLbls = labels.FromStrings(
		"namespace", "tempo",
		"cluster", "us-central1",
		"job", "us-central1/loki",
	)
	expectedStucturedMetadataLbls = labels.FromStrings(
		"bazz", "sazz",
	)
	expectedParsedLbls = labels.FromStrings(
		"ToReplace", "other",
	)

	expected = mergeLabels(expectedStreamLbls, expectedStucturedMetadataLbls, expectedParsedLbls)
	assertLabelResult(t, expected, b.LabelsResult())
	// cached.
	assertLabelResult(t, expected, b.LabelsResult())
	actual = b.LabelsResult()
	assert.Equal(t, expectedStreamLbls, actual.Stream())
	assert.Equal(t, expectedStucturedMetadataLbls, actual.StructuredMetadata())
	assert.Equal(t, expectedParsedLbls, actual.Parsed())
}

func TestLabelsBuilder_Set(t *testing.T) {
	strs := []string{
		"namespace", "loki",
		"cluster", "us-central1",
		"toreplace", "fuzz",
	}
	lbs := labels.FromStrings(strs...)
	b := NewBaseLabelsBuilder().ForLabels(lbs, labels.StableHash(lbs))

	// test duplicating stream label with parsed label
	b.Set(StructuredMetadataLabel, "stzz", "stvzz")
	b.Set(ParsedLabel, "toreplace", "buzz")
	expectedStreamLbls := labels.FromStrings("namespace", "loki", "cluster", "us-central1")
	expectedStucturedMetadataLbls := labels.FromStrings("stzz", "stvzz")
	expectedParsedLbls := labels.FromStrings("toreplace", "buzz")

	expected := mergeLabels(expectedStreamLbls, expectedStucturedMetadataLbls, expectedParsedLbls)

	actual := b.LabelsResult()
	assertLabelResult(t, expected, actual)
	assert.Equal(t, expectedStreamLbls, actual.Stream())
	assert.Equal(t, expectedStucturedMetadataLbls, actual.StructuredMetadata())
	assert.Equal(t, expectedParsedLbls, actual.Parsed())

	b.Reset()

	// test duplicating structured metadata label with parsed label
	b.Set(StructuredMetadataLabel, "stzz", "stvzz")
	b.Set(StructuredMetadataLabel, "toreplace", "muzz")
	b.Set(ParsedLabel, "toreplace", "buzz")
	expectedStreamLbls = labels.FromStrings("namespace", "loki", "cluster", "us-central1")
	expectedStucturedMetadataLbls = labels.FromStrings("stzz", "stvzz")
	expectedParsedLbls = labels.FromStrings("toreplace", "buzz")

	expected = mergeLabels(expectedStreamLbls, expectedStucturedMetadataLbls, expectedParsedLbls)

	actual = b.LabelsResult()
	assertLabelResult(t, expected, actual)
	assert.Equal(t, expectedStreamLbls, actual.Stream())
	assert.Equal(t, expectedStucturedMetadataLbls, actual.StructuredMetadata())
	assert.Equal(t, expectedParsedLbls, actual.Parsed())

	b.Reset()

	// test duplicating stream label with structured meta data label
	b.Set(StructuredMetadataLabel, "toreplace", "muzz")
	b.Set(ParsedLabel, "stzz", "stvzz")
	expectedStreamLbls = labels.FromStrings("namespace", "loki", "cluster", "us-central1")
	expectedStucturedMetadataLbls = labels.FromStrings("toreplace", "muzz")
	expectedParsedLbls = labels.FromStrings("stzz", "stvzz")

	expected = mergeLabels(expectedStreamLbls, expectedStucturedMetadataLbls, expectedParsedLbls)

	actual = b.LabelsResult()
	assertLabelResult(t, expected, actual)
	assert.Equal(t, expectedStreamLbls, actual.Stream())
	assert.Equal(t, expectedStucturedMetadataLbls, actual.StructuredMetadata())
	assert.Equal(t, expectedParsedLbls, actual.Parsed())

	b.Reset()

	// test duplicating parsed label with structured meta data label
	b.Set(ParsedLabel, "toreplace", "puzz")
	b.Set(StructuredMetadataLabel, "stzz", "stvzzz")
	b.Set(StructuredMetadataLabel, "toreplace", "muzz")
	expectedStreamLbls = labels.FromStrings("namespace", "loki", "cluster", "us-central1")
	expectedStucturedMetadataLbls = labels.FromStrings("stzz", "stvzzz")
	expectedParsedLbls = labels.FromStrings("toreplace", "puzz")

	expected = mergeLabels(expectedStreamLbls, expectedStucturedMetadataLbls, expectedParsedLbls)

	actual = b.LabelsResult()
	assertLabelResult(t, expected, actual)
	assert.Equal(t, expectedStreamLbls, actual.Stream())
	assert.Equal(t, expectedStucturedMetadataLbls, actual.StructuredMetadata())
	assert.Equal(t, expectedParsedLbls, actual.Parsed())

	b.Reset()

	// test duplicating structured meta data label with stream label
	b.Set(ParsedLabel, "stzz", "stvzzz")
	b.Set(StructuredMetadataLabel, "toreplace", "muzz")
	expectedStreamLbls = labels.FromStrings("namespace", "loki", "cluster", "us-central1")
	expectedStucturedMetadataLbls = labels.FromStrings("toreplace", "muzz")
	expectedParsedLbls = labels.FromStrings("stzz", "stvzzz")

	expected = mergeLabels(expectedStreamLbls, expectedStucturedMetadataLbls, expectedParsedLbls)

	actual = b.LabelsResult()
	assertLabelResult(t, expected, actual)
	assert.Equal(t, expectedStreamLbls, actual.Stream())
	assert.Equal(t, expectedStucturedMetadataLbls, actual.StructuredMetadata())
	assert.Equal(t, expectedParsedLbls, actual.Parsed())
}

func TestLabelsBuilder_UnsortedLabels(t *testing.T) {
	strs := []string{
		"namespace", "loki",
		"cluster", "us-central1",
		"toreplace", "fuzz",
	}
	lbs := labels.FromStrings(strs...)
	b := NewBaseLabelsBuilder().ForLabels(lbs, labels.StableHash(lbs))
	b.add[StructuredMetadataLabel] = []labels.Label{{Name: "toreplace", Value: "buzz"}, {Name: "fzz", Value: "bzz"}}
	b.add[ParsedLabel] = []labels.Label{{Name: "pzz", Value: "pvzz"}}
	expected := []labels.Label{{Name: "cluster", Value: "us-central1"}, {Name: "namespace", Value: "loki"}, {Name: "fzz", Value: "bzz"}, {Name: "toreplace", Value: "buzz"}, {Name: "pzz", Value: "pvzz"}}
	actual := b.UnsortedLabels(nil)
	require.ElementsMatch(t, expected, actual)

	b.Reset()
	b.add[StructuredMetadataLabel] = []labels.Label{{Name: "fzz", Value: "bzz"}}
	b.add[ParsedLabel] = []labels.Label{{Name: "toreplace", Value: "buzz"}, {Name: "pzz", Value: "pvzz"}}
	expected = []labels.Label{{Name: "cluster", Value: "us-central1"}, {Name: "namespace", Value: "loki"}, {Name: "fzz", Value: "bzz"}, {Name: "toreplace", Value: "buzz"}, {Name: "pzz", Value: "pvzz"}}
	actual = b.UnsortedLabels(nil)
	sortLabelSlice(expected)
	sortLabelSlice(actual)
	assert.Equal(t, expected, actual)

	b.Reset()
	b.add[StructuredMetadataLabel] = []labels.Label{{Name: "fzz", Value: "bzz"}, {Name: "toreplacezz", Value: "test"}}
	b.add[ParsedLabel] = []labels.Label{{Name: "toreplacezz", Value: "buzz"}, {Name: "pzz", Value: "pvzz"}}
	expected = []labels.Label{{Name: "cluster", Value: "us-central1"}, {Name: "namespace", Value: "loki"}, {Name: "fzz", Value: "bzz"}, {Name: "toreplace", Value: "fuzz"}, {Name: "pzz", Value: "pvzz"}, {Name: "toreplacezz", Value: "buzz"}}
	actual = b.UnsortedLabels(nil)
	sortLabelSlice(expected)
	sortLabelSlice(actual)
	assert.Equal(t, expected, actual)
}

func sortLabelSlice(l []labels.Label) {
	slices.SortFunc(l, func(a, b labels.Label) int {
		return strings.Compare(a.Name, b.Name)
	})
}

// TestHashSorted checks that HashSorted returns the same hash as labels.StableHash of the same label set.
// It also checks that a hasher that has hashed many times allocates nothing.
//
// The compiler cannot catch a vendor bump that changes the separator byte of StableHash.
// In the default (stringlabels) build, hashSep is a copy of that byte, so this test fails after a bump.
func TestHashSorted(t *testing.T) {
	// Hash many times first, so that the cases below run on the reused buffer.
	h := newHasher()
	for range 100 {
		h.HashSorted(nil)
	}

	cases := map[string][]labels.Label{
		"empty": {},
		"single": {
			{Name: "level", Value: "info"},
		},
		"typical": {
			{Name: "namespace", Value: "loki"},
			{Name: "job", Value: "us-central1/loki"},
			{Name: "cluster", Value: "us-central1"},
			{Name: "level", Value: "info"},
		},
		"empty values": {
			{Name: "foo", Value: ""},
			{Name: "bar", Value: ""},
		},
		"non-ascii": {
			{Name: "msg", Value: "héllo wörld"},
			{Name: "lang", Value: "日本語"},
		},
	}

	// Exercise the xxhash.New()/Write-API fallback both HashSorted and
	// StableHash switch to once the buffer would exceed 1KB.
	big := make([]labels.Label, 50)
	for i := range big {
		big[i] = labels.Label{Name: fmt.Sprintf("label_%02d", i), Value: strings.Repeat("v", 30)}
	}
	cases["1KB+ fallback"] = big

	for name, buf := range cases {
		t.Run(name, func(t *testing.T) {
			sortLabelSlice(buf)
			want := labels.StableHash(labels.New(buf...))
			got := h.HashSorted(buf)
			require.Equal(t, want, got)
		})
	}

	t.Run("matches StableHash when shorter and longer label sets alternate on one hasher", func(t *testing.T) {
		h := newHasher()
		long := cases["typical"]
		short := cases["single"]
		sortLabelSlice(long)
		sortLabelSlice(short)

		for i := range 100 {
			buf := long
			if i%3 == 0 {
				buf = short
			}
			require.Equal(t, labels.StableHash(labels.New(buf...)), h.HashSorted(buf))
		}
	})

	t.Run("does not allocate once the hasher has hashed many times", func(t *testing.T) {
		for name, buf := range cases {
			t.Run(name, func(t *testing.T) {
				h := newHasher()
				sortLabelSlice(buf)
				for range 100 {
					h.HashSorted(buf)
				}

				require.Zero(t, testing.AllocsPerRun(100, func() { h.HashSorted(buf) }))
			})
		}
	})
}

func BenchmarkHasher_HashSorted(b *testing.B) {
	sorted := func(n int) []labels.Label {
		buf := make([]labels.Label, n)
		for i := range buf {
			buf[i] = labels.Label{Name: fmt.Sprintf("label_%02d", i), Value: fmt.Sprintf("value-%d", i)}
		}
		return buf
	}

	// In the default build (stringlabels), 55 labels encode to 980 bytes and use the buffer.
	// 100 labels encode to 1790 bytes and use the Write API.
	for _, n := range []int{1, 2, 8, 20, 55, 100} {
		b.Run(fmt.Sprintf("labels=%d", n), func(b *testing.B) {
			buf := sorted(n)
			h := newHasher()

			b.ReportAllocs()
			for b.Loop() {
				h.HashSorted(buf)
			}
		})
	}

	// A builder that serves one log line has a short-lived hasher, so each iteration starts with a new one.
	for _, calls := range []int{1, 4, 8, 16, 32, 64} {
		b.Run(fmt.Sprintf("labels=8 calls=%d on a new hasher", calls), func(b *testing.B) {
			buf := sorted(8)

			b.ReportAllocs()
			for b.Loop() {
				h := newHasher()
				for range calls {
					h.HashSorted(buf)
				}
			}
		})
	}
}

// BenchmarkLabelsBuilder_NewBuilderLabelsResult creates a new base builder for each iteration,
// so the cost of the builder and its hasher counts. The sub-benchmarks change how many times
// the builder hashes. That number is how many calls the hasher serves.
func BenchmarkLabelsBuilder_NewBuilderLabelsResult(b *testing.B) {
	lbs := labels.FromStrings(
		"cluster", "prod-cluster-0",
		"container", "example-querier",
		"instance", "example-ns-1/example-querier-abc",
		"job", "example-ns-1/example-querier",
		"namespace", "example-ns-1",
		"pod", "example-querier-tl8gzfxk7r-2tc4j",
		"service_name", "example-querier",
		"stream", "stderr",
	)

	for _, hashes := range []int{1, 2, 4, 8, 16, 32, 64} {
		b.Run(fmt.Sprintf("hashes=%d", hashes), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				builder := NewBaseLabelsBuilder().ForLabels(lbs, 0)
				for range hashes {
					builder.Reset()
					builder.Del("pod")
					builder.LabelsResult()
				}
			}
		})
	}
}

func TestLabelsBuilder_GroupedLabelsResult(t *testing.T) {
	strs := []string{
		"namespace", "loki",
		"job", "us-central1/loki",
		"cluster", "us-central1",
	}
	lbs := labels.FromStrings(strs...)
	b := NewBaseLabelsBuilderWithGrouping([]string{"namespace"}, nil, false, false).ForLabels(lbs, labels.StableHash(lbs))
	b.Reset()
	assertLabelResult(t, labels.FromStrings("namespace", "loki"), b.GroupedLabels())
	b.SetErr("err", nil)
	assertLabelResult(t, labels.FromStrings("namespace", "loki", logqlerr.ErrorLabel, "err"), b.GroupedLabels())

	b.Reset()
	b.Set(StructuredMetadataLabel, "foo", "bar")
	b.Set(StreamLabel, "namespace", "tempo")
	b.Set(ParsedLabel, "buzz", "fuzz")
	b.Del("job")
	expected := labels.FromStrings("namespace", "tempo")
	assertLabelResult(t, expected, b.GroupedLabels())
	// cached.
	assertLabelResult(t, expected, b.GroupedLabels())

	b = NewBaseLabelsBuilderWithGrouping([]string{"job"}, nil, false, false).ForLabels(lbs, labels.StableHash(lbs))
	assertLabelResult(t, labels.FromStrings("job", "us-central1/loki"), b.GroupedLabels())
	assertLabelResult(t, labels.FromStrings("job", "us-central1/loki"), b.GroupedLabels())
	b.Del("job")
	assertLabelResult(t, labels.EmptyLabels(), b.GroupedLabels())
	b.Reset()
	b.Set(StreamLabel, "namespace", "tempo")
	assertLabelResult(t, labels.FromStrings("job", "us-central1/loki"), b.GroupedLabels())
	require.False(t, b.referencedStructuredMetadata)

	b = NewBaseLabelsBuilderWithGrouping([]string{"foo"}, nil, false, false).ForLabels(lbs, labels.StableHash(lbs))
	b.Set(StructuredMetadataLabel, "foo", "bar")
	assertLabelResult(t, labels.FromStrings("foo", "bar"), b.GroupedLabels())
	require.True(t, b.referencedStructuredMetadata)

	b = NewBaseLabelsBuilderWithGrouping([]string{"job"}, nil, true, false).ForLabels(lbs, labels.StableHash(lbs))
	b.Del("job")
	b.Set(StructuredMetadataLabel, "foo", "bar")
	b.Set(StreamLabel, "job", "something")
	expected = labels.FromStrings(
		"namespace", "loki",
		"cluster", "us-central1",
		"foo", "bar",
	)
	assertLabelResult(t, expected, b.GroupedLabels())
	require.False(t, b.referencedStructuredMetadata)

	b = NewBaseLabelsBuilderWithGrouping([]string{"foo"}, nil, true, false).ForLabels(lbs, labels.StableHash(lbs))
	b.Set(StructuredMetadataLabel, "foo", "bar")
	expected = labels.FromStrings(
		"namespace", "loki",
		"job", "us-central1/loki",
		"cluster", "us-central1",
	)
	assertLabelResult(t, expected, b.GroupedLabels())
	require.True(t, b.referencedStructuredMetadata)

	b = NewBaseLabelsBuilderWithGrouping(nil, nil, false, false).ForLabels(lbs, labels.StableHash(lbs))
	b.Set(StructuredMetadataLabel, "foo", "bar")
	b.Set(StreamLabel, "job", "something")
	expected = labels.FromStrings(
		"namespace", "loki",
		"job", "something",
		"cluster", "us-central1",
		"foo", "bar",
	)
	assertLabelResult(t, expected, b.GroupedLabels())
}

func TestLabelsBuilder_GroupedLabelsResult_PipelineError(t *testing.T) {
	lbs := labels.FromStrings("namespace", "loki", "pod", "p1")

	t.Run("details set without an error keep the grouped labels and report no error label", func(t *testing.T) {
		b := NewBaseLabelsBuilderWithGrouping([]string{"pod"}, nil, false, false).ForLabels(lbs, labels.StableHash(lbs))
		b.Reset()
		b.SetErrorDetails("Malformed JSON error")

		assertLabelResult(t, labels.FromStrings("pod", "p1"), b.GroupedLabels())
	})

	t.Run("noLabels reports the error instead of an empty result", func(t *testing.T) {
		b := NewBaseLabelsBuilderWithGrouping(nil, nil, false, true).ForLabels(lbs, labels.StableHash(lbs))
		b.Reset()
		b.SetErr("JSONParserErr", errors.New("Malformed JSON error"))

		assertLabelResult(t, labels.FromStrings(
			logqlerr.ErrorLabel, "JSONParserErr",
			logqlerr.ErrorDetailsLabel, "Malformed JSON error",
		), b.GroupedLabels())
	})

	t.Run("without() reports each error label once", func(t *testing.T) {
		b := NewBaseLabelsBuilderWithGrouping([]string{"pod"}, nil, true, false).ForLabels(lbs, labels.StableHash(lbs))
		b.Reset()
		b.SetErr("JSONParserErr", nil)

		assertLabelResult(t, labels.FromStrings(
			"namespace", "loki",
			logqlerr.ErrorLabel, "JSONParserErr",
		), b.GroupedLabels())
	})

	t.Run("the builder's details replace a parsed __error_details__", func(t *testing.T) {
		b := NewBaseLabelsBuilderWithGrouping([]string{"pod"}, nil, true, false).ForLabels(lbs, labels.StableHash(lbs))
		b.Reset()
		b.Set(ParsedLabel, logqlerr.ErrorDetailsLabel, "from the line")
		b.SetErr("SampleExtractionErr", errors.New("bad number"))

		assertLabelResult(t, labels.FromStrings(
			"namespace", "loki",
			logqlerr.ErrorLabel, "SampleExtractionErr",
			logqlerr.ErrorDetailsLabel, "bad number",
		), b.GroupedLabels())
	})

	t.Run("an error with no details drops a parsed __error_details__", func(t *testing.T) {
		b := NewBaseLabelsBuilderWithGrouping([]string{"pod"}, nil, true, false).ForLabels(lbs, labels.StableHash(lbs))
		b.Reset()
		b.Set(ParsedLabel, logqlerr.ErrorDetailsLabel, "from the line")
		b.SetErr("SampleExtractionErr", nil)

		assertLabelResult(t, labels.FromStrings(
			"namespace", "loki",
			logqlerr.ErrorLabel, "SampleExtractionErr",
		), b.GroupedLabels())
	})

	t.Run("grouping by __error__ reports the builder's value once", func(t *testing.T) {
		b := NewBaseLabelsBuilderWithGrouping([]string{logqlerr.ErrorLabel}, nil, false, false).ForLabels(lbs, labels.StableHash(lbs))
		b.Reset()
		b.SetErr("JSONParserErr", nil)

		assertLabelResult(t, labels.FromStrings(logqlerr.ErrorLabel, "JSONParserErr"), b.GroupedLabels())
	})

	t.Run("the builder's error replaces a stream label named __error__", func(t *testing.T) {
		base := labels.FromStrings(logqlerr.ErrorLabel, "frombase", "pod", "p1")
		b := NewBaseLabelsBuilderWithGrouping([]string{logqlerr.ErrorLabel}, nil, false, false).ForLabels(base, labels.StableHash(base))
		b.Reset()
		b.SetErr("JSONParserErr", nil)

		assertLabelResult(t, labels.FromStrings(logqlerr.ErrorLabel, "JSONParserErr"), b.GroupedLabels())
	})
}

func TestLabelsBuilder_SetErr(t *testing.T) {
	lbs := labels.FromStrings("pod", "p1")

	newBuilder := func(hints ParserHint) *LabelsBuilder {
		b := NewBaseLabelsBuilderWithGrouping(nil, hints, false, false).ForLabels(lbs, labels.StableHash(lbs))
		b.Reset()
		return b
	}

	t.Run("sets the error and its details together", func(t *testing.T) {
		b := newBuilder(nil)
		b.SetErr("JSONParserErr", errors.New("Malformed JSON error"))

		require.Equal(t, "JSONParserErr", b.GetErr())
		require.Equal(t, "Malformed JSON error", b.GetErrorDetails())
	})

	t.Run("leaves no details when passed a nil error", func(t *testing.T) {
		b := newBuilder(nil)
		b.SetErr("JSONParserErr", nil)

		require.False(t, b.HasErrorDetails())
	})

	t.Run("a replacing error drops the details of the one before it", func(t *testing.T) {
		b := newBuilder(nil)
		b.SetErr("JSONParserErr", errors.New("Malformed JSON error"))
		b.SetErr("SampleExtractionErr", nil)

		require.Equal(t, "SampleExtractionErr", b.GetErr())
		require.False(t, b.HasErrorDetails())
	})
}

// TestLabelsBuilder_PreserveErrorIsAnOrdinaryLabel checks that __preserve_error__ has no special
// meaning to the builder. A line that carries it, from any category, keeps it unchanged even
// when the line errors.
func TestLabelsBuilder_PreserveErrorIsAnOrdinaryLabel(t *testing.T) {
	const preserveErrorLabel = "__preserve_error__"

	buildErrored := func(category LabelCategory, groups []string, without bool) *LabelsBuilder {
		base := labels.FromStrings("pod", "p1")
		if category == StreamLabel {
			base = labels.FromStrings("pod", "p1", preserveErrorLabel, "true")
		}
		b := NewBaseLabelsBuilderWithGrouping(groups, nil, without, false).ForLabels(base, labels.StableHash(base))
		b.Reset()
		if category != StreamLabel {
			b.Set(category, preserveErrorLabel, "true")
		}
		b.SetErr("SampleExtractionErr", nil)
		return b
	}

	t.Run("survives an errored line with no grouping, whichever category it came from", func(t *testing.T) {
		for _, category := range []LabelCategory{StreamLabel, StructuredMetadataLabel, ParsedLabel} {
			b := buildErrored(category, nil, false)
			require.Equal(t, "true", b.LabelsResult().Labels().Get(preserveErrorLabel), "category %v", category)
		}
	})

	t.Run("without(pod) keeps it, whichever category it came from", func(t *testing.T) {
		for _, category := range []LabelCategory{StreamLabel, StructuredMetadataLabel, ParsedLabel} {
			b := buildErrored(category, []string{"pod"}, true)
			require.Equal(t, "true", b.GroupedLabels().Labels().Get(preserveErrorLabel), "category %v", category)
		}
	})

	t.Run("by(pod) drops it like any other label the grouping does not name, whichever category it came from", func(t *testing.T) {
		for _, category := range []LabelCategory{StreamLabel, StructuredMetadataLabel, ParsedLabel} {
			b := buildErrored(category, []string{"pod"}, false)
			require.False(t, b.GroupedLabels().Labels().Has(preserveErrorLabel), "category %v", category)
		}
	})
}

func TestParserFieldCache(t *testing.T) {
	t.Run("lookup resolves a key once while the cache has room", func(t *testing.T) {
		cache := parserFieldCache{}
		calls := 0
		resolve := func() (string, bool) {
			calls++
			return "name", true
		}

		for range 2 {
			labelName, extract := cache.lookup([]byte("key"), resolve)
			require.Equal(t, "name", labelName)
			require.True(t, extract)
		}
		require.Equal(t, 1, calls)
	})

	t.Run("lookup stores at most MaxParserFieldCacheSize keys and resolves the other keys on every call", func(t *testing.T) {
		cache := parserFieldCache{}
		calls := 0
		resolve := func() (string, bool) {
			calls++
			return "name", true
		}
		for i := range MaxParserFieldCacheSize {
			cache.lookup(fmt.Appendf(nil, "key%d", i), resolve)
		}
		require.Len(t, cache, MaxParserFieldCacheSize)

		calls = 0
		cache.lookup([]byte("key0"), resolve)
		require.Equal(t, 0, calls)

		for range 2 {
			cache.lookup([]byte("late"), resolve)
		}
		require.Equal(t, 2, calls)
		require.Len(t, cache, MaxParserFieldCacheSize)
	})

	t.Run("get keeps the first answer when a later call passes other hints", func(t *testing.T) {
		cache := parserFieldCache{}
		sanitize := func() (string, bool) { return "other", true }
		rejecting := NewParserHint(nil, []string{"wanted"}, false, false, "")

		_, extract := cache.get([]byte("other"), rejecting, sanitize)
		require.False(t, extract)

		_, extract = cache.get([]byte("other"), NoParserHints(), sanitize)
		require.False(t, extract)
	})

	t.Run("get extracts a key when the hints require only its name with the duplicate suffix", func(t *testing.T) {
		cache := parserFieldCache{}
		hints := NewParserHint(nil, []string{"foo_extracted_extracted"}, false, false, "")

		labelName, extract := cache.get([]byte("foo"), hints, func() (string, bool) { return "foo", true })
		require.Equal(t, "foo", labelName)
		require.True(t, extract)

		_, extract = cache.get([]byte("bar"), hints, func() (string, bool) { return "bar", true })
		require.False(t, extract)
	})
}

func assertLabelResult(t *testing.T, lbs labels.Labels, res LabelsResult) {
	t.Helper()
	require.Equal(
		t,
		lbs,
		res.Labels(),
	)
	require.Equal(
		t,
		labels.StableHash(lbs),
		res.Hash(),
	)
	require.Equal(
		t,
		lbs.String(),
		res.String(),
	)
}

func mergeLabels(streamLabels, structuredMetadataLabels, parsedLabels labels.Labels) labels.Labels {
	builder := labels.NewBuilder(streamLabels)

	structuredMetadataLabels.Range(func(l labels.Label) {
		builder.Set(l.Name, l.Value)
	})

	parsedLabels.Range(func(l labels.Label) {
		builder.Set(l.Name, l.Value)
	})

	return builder.Labels()
}

// benchmark streamLineSampleExtractor.Process method
func BenchmarkStreamLineSampleExtractor_Process(b *testing.B) {
	// Setup some test data
	baseLabels := labels.FromStrings(
		"namespace", "prod",
		"cluster", "us-east-1",
		"pod", "my-pod-123",
		"container", "main",
		"stream", "stdout",
	)

	structuredMeta := labels.FromStrings(
		"level", "info",
		"caller", "http.go:42",
		"user", "john",
		"trace_id", "abc123",
	)

	testLine := []byte(`{"timestamp":"2024-01-01T00:00:00Z","level":"info","message":"test message","duration_ms":150}`)

	// JSON parsing + filtering + label extraction
	matcher := labels.MustNewMatcher(labels.MatchEqual, "level", "info")
	filter := NewStringLabelFilter(matcher)
	stages := []Stage{
		NewJSONParser(false),
		filter,
	}
	ex, err := NewLineSampleExtractor(CountExtractor, stages, []string{}, false, false)
	require.NoError(b, err)
	streamEx := ex.ForStream(baseLabels)
	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_, _ = streamEx.Process(time.Now().UnixNano(), UnsafeBytes{UnsafeData: testLine}, UnsafeLabels{UnsafeData: structuredMeta})
	}
}

func BenchmarkLabelsBuilder_LabelsResult_CacheHit(b *testing.B) {
	for _, n := range []int{1, 4, 16} {
		b.Run(fmt.Sprintf("parsedLabels=%d", n), func(b *testing.B) {
			base := labels.FromStrings("app", "bench", "namespace", "loki")
			builder := NewBaseLabelsBuilder().ForLabels(base, labels.StableHash(base))

			builder.Reset()
			for j := 0; j < n; j++ {
				builder.Set(ParsedLabel, fmt.Sprintf("key_%d", j), "info")
			}
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = builder.LabelsResult()
			}
		})
	}
}

func BenchmarkLabelsBuilder_Add(b *testing.B) {
	sizes := []int{10, 100, 1000, 10000}

	for _, size := range sizes {
		b.Run(fmt.Sprintf("size_%d", size), func(b *testing.B) {
			// Pre-generate labels that should be added
			newB := labels.NewScratchBuilder(size)
			for i := 0; i < size; i++ {
				newB.Add(fmt.Sprintf("label_%d", i), fmt.Sprintf("value_%d", i))
			}
			newB.Sort()
			newLabels := newB.Labels()

			lbs := labels.FromStrings("already", "in")
			builder := NewBaseLabelsBuilder().ForLabels(lbs, labels.StableHash(lbs))

			b.ResetTimer()
			b.ReportAllocs()

			for i := 0; i < b.N; i++ {
				builder.Reset()
				builder.Add(StructuredMetadataLabel, newLabels)
			}
		})
	}
}

func TestBaseLabelsBuilder_ForLabels_HashCollisionKeepsResultsDistinct(t *testing.T) {
	a, b := collidingLabelPair(t)
	bb := NewBaseLabelsBuilder()

	ra := bb.ForLabels(a, bb.Hash(a)).currentResult
	rb := bb.ForLabels(b, bb.Hash(b)).currentResult
	require.True(t, labels.Equal(a, ra.Stream()))
	require.True(t, labels.Equal(b, rb.Stream()))
}

// collidingLabelPair returns two distinct label sets that collide on labels.StableHash.
func collidingLabelPair(t *testing.T) (labels.Labels, labels.Labels) {
	t.Helper()
	a := labels.FromStrings("cluster", "prod", "namespace", "team", "pod", "39ae2fcfd732c147")
	b := labels.FromStrings("cluster", "prod", "namespace", "team", "pod", "f35246e8ca75a99b")
	require.NotEqual(t, a.String(), b.String())
	require.Equal(t, labels.StableHash(a), labels.StableHash(b), "collision fixture no longer collides on StableHash")
	return a, b
}

func TestBaseLabelsBuilder_ResultCacheIsBounded(t *testing.T) {
	stream := labels.FromStrings("app", "loki")

	resultFor := func(b *BaseLabelsBuilder, id string) LabelsResult {
		lb := b.ForLabels(stream, labels.StableHash(stream))
		lb.Reset()
		lb.Set(StructuredMetadataLabel, "id", id)
		lb.Set(ParsedLabel, "level", "info")
		return lb.GroupedLabels()
	}

	for _, tc := range []struct {
		name    string
		builder *BaseLabelsBuilder
		result  func(b *BaseLabelsBuilder, id string) LabelsResult
	}{
		{
			name:    "streams",
			builder: NewBaseLabelsBuilder(),
			result: func(b *BaseLabelsBuilder, id string) LabelsResult {
				lbs := labels.FromStrings("app", "loki", "id", id)
				return b.ForLabels(lbs, labels.StableHash(lbs)).LabelsResult()
			},
		},
		{
			name:    "no grouping",
			builder: NewBaseLabelsBuilder(),
			result:  resultFor,
		},
		{
			name:    "grouping",
			builder: NewBaseLabelsBuilderWithGrouping([]string{"id"}, nil, false, false),
			result:  resultFor,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Every result holds the value at least twice: in its labels and in their string form.
			const valueSize = 1024
			const fits = maxLabelsResultCacheBytes / (4 * valueSize)
			value := func(i int) string { return fmt.Sprintf("%0*d", valueSize, i) }

			first := tc.result(tc.builder, value(0))
			for i := 1; i <= 4*fits; i++ {
				tc.result(tc.builder, value(i))
				if i == fits {
					require.Same(t, first, tc.result(tc.builder, value(0)), "the cache dropped a result before it was full")
				}
				if i%fits == 0 {
					held := 0
					for _, res := range tc.builder.resultCache.results {
						held += len(res.String()) + len(res.Labels().String())
					}
					require.LessOrEqual(t, held, maxLabelsResultCacheBytes, "after %d label sets", i+1)
				}
			}

			rebuilt := tc.result(tc.builder, value(0))
			require.NotSame(t, first, rebuilt, "the cache still holds the first result")
			require.Equal(t, first, rebuilt)

			tc.result(tc.builder, value(1))
			require.Same(t, rebuilt, tc.result(tc.builder, value(0)), "the cache dropped a result before it was full again")
		})
	}
}

func TestBaseLabelsBuilder_ResultCacheSkipsOversizedResults(t *testing.T) {
	b := NewBaseLabelsBuilder()
	small := labels.FromStrings("app", "loki")
	// A result holds the value at least twice: in its labels and in their string form.
	oversized := labels.FromStrings("app", strings.Repeat("x", maxLabelsResultCacheBytes/2))

	cached := b.ForLabels(small, b.Hash(small)).LabelsResult()
	res := b.ForLabels(oversized, b.Hash(oversized)).LabelsResult()

	require.True(t, labels.Equal(oversized, res.Labels()))
	require.False(t, res == b.ForLabels(oversized, b.Hash(oversized)).LabelsResult(), "the cache kept a result larger than its bound")
	require.Same(t, cached, b.ForLabels(small, b.Hash(small)).LabelsResult(), "an oversized result emptied the cache")
}
