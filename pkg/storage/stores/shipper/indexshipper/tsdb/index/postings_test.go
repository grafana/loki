// Copyright 2017 The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package index

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
)

func TestMemPostings_addFor(t *testing.T) {
	p := NewMemPostings()
	p.m[allPostingsKey.Name] = map[string][]storage.SeriesRef{}
	p.m[allPostingsKey.Name][allPostingsKey.Value] = []storage.SeriesRef{1, 2, 3, 4, 6, 7, 8}

	p.addFor(5, allPostingsKey)

	require.Equal(t, []storage.SeriesRef{1, 2, 3, 4, 5, 6, 7, 8}, p.m[allPostingsKey.Name][allPostingsKey.Value])
}

func TestMemPostings_ensureOrder(t *testing.T) {
	p := NewUnorderedMemPostings()
	p.m["a"] = map[string][]storage.SeriesRef{}

	for i := 0; i < 100; i++ {
		l := make([]storage.SeriesRef, 100)
		for j := range l {
			l[j] = storage.SeriesRef(rand.Uint64())
		}
		v := fmt.Sprintf("%d", i)

		p.m["a"][v] = l
	}

	p.EnsureOrder()

	for _, e := range p.m {
		for _, l := range e {
			ok := sort.SliceIsSorted(l, func(i, j int) bool {
				return l[i] < l[j]
			})
			if !ok {
				t.Fatalf("postings list %v is not sorted", l)
			}
		}
	}
}

func BenchmarkMemPostings_ensureOrder(b *testing.B) {
	tests := map[string]struct {
		numLabels         int
		numValuesPerLabel int
		numRefsPerValue   int
	}{
		"many values per label": {
			numLabels:         100,
			numValuesPerLabel: 10000,
			numRefsPerValue:   100,
		},
		"few values per label": {
			numLabels:         1000000,
			numValuesPerLabel: 1,
			numRefsPerValue:   100,
		},
		"few refs per label value": {
			numLabels:         1000,
			numValuesPerLabel: 1000,
			numRefsPerValue:   10,
		},
	}

	for testName, testData := range tests {
		b.Run(testName, func(b *testing.B) {
			p := NewUnorderedMemPostings()

			// Generate postings.
			for l := 0; l < testData.numLabels; l++ {
				labelName := strconv.Itoa(l)
				p.m[labelName] = map[string][]storage.SeriesRef{}

				for v := 0; v < testData.numValuesPerLabel; v++ {
					refs := make([]storage.SeriesRef, testData.numRefsPerValue)
					for j := range refs {
						refs[j] = storage.SeriesRef(rand.Uint64())
					}

					labelValue := strconv.Itoa(v)
					p.m[labelName][labelValue] = refs
				}
			}

			b.ResetTimer()

			for n := 0; n < b.N; n++ {
				p.EnsureOrder()
				p.ordered = false
			}
		})
	}
}

func TestIntersect(t *testing.T) {
	a := newListPostings(1, 2, 3)
	b := newListPostings(2, 3, 4)

	cases := []struct {
		in []Postings

		res Postings
	}{
		{
			in:  []Postings{},
			res: EmptyPostings(),
		},
		{
			in:  []Postings{a, b, EmptyPostings()},
			res: EmptyPostings(),
		},
		{
			in:  []Postings{b, a, EmptyPostings()},
			res: EmptyPostings(),
		},
		{
			in:  []Postings{EmptyPostings(), b, a},
			res: EmptyPostings(),
		},
		{
			in:  []Postings{EmptyPostings(), a, b},
			res: EmptyPostings(),
		},
		{
			in:  []Postings{a, EmptyPostings(), b},
			res: EmptyPostings(),
		},
		{
			in:  []Postings{b, EmptyPostings(), a},
			res: EmptyPostings(),
		},
		{
			in:  []Postings{b, EmptyPostings(), a, a, b, a, a, a},
			res: EmptyPostings(),
		},
		{
			in: []Postings{
				newListPostings(1, 2, 3, 4, 5),
				newListPostings(6, 7, 8, 9, 10),
			},
			res: newListPostings(),
		},
		{
			in: []Postings{
				newListPostings(1, 2, 3, 4, 5),
				newListPostings(4, 5, 6, 7, 8),
			},
			res: newListPostings(4, 5),
		},
		{
			in: []Postings{
				newListPostings(1, 2, 3, 4, 9, 10),
				newListPostings(1, 4, 5, 6, 7, 8, 10, 11),
			},
			res: newListPostings(1, 4, 10),
		},
		{
			in: []Postings{
				newListPostings(1),
				newListPostings(0, 1),
			},
			res: newListPostings(1),
		},
		{
			in: []Postings{
				newListPostings(1),
			},
			res: newListPostings(1),
		},
		{
			in: []Postings{
				newListPostings(1),
				newListPostings(),
			},
			res: newListPostings(),
		},
		{
			in: []Postings{
				newListPostings(),
				newListPostings(),
			},
			res: newListPostings(),
		},
	}

	for _, c := range cases {
		t.Run("", func(t *testing.T) {
			if c.res == nil {
				t.Fatal("intersect result expectancy cannot be nil")
			}

			expected, err := ExpandPostings(c.res)
			require.NoError(t, err)

			i := Intersect(c.in...)

			if c.res == EmptyPostings() {
				require.Equal(t, EmptyPostings(), i)
				return
			}

			if i == EmptyPostings() {
				t.Fatal("intersect unexpected result: EmptyPostings sentinel")
			}

			res, err := ExpandPostings(i)
			require.NoError(t, err)
			require.Equal(t, expected, res)
		})
	}
}

func TestMultiIntersect(t *testing.T) {
	cases := []struct {
		p   [][]storage.SeriesRef
		res []storage.SeriesRef
	}{
		{
			p: [][]storage.SeriesRef{
				{1, 2, 3, 4, 5, 6, 1000, 1001},
				{2, 4, 5, 6, 7, 8, 999, 1001},
				{1, 2, 5, 6, 7, 8, 1001, 1200},
			},
			res: []storage.SeriesRef{2, 5, 6, 1001},
		},
		// One of the reproducible cases for:
		// https://github.com/prometheus/prometheus/issues/2616
		// The initialisation of intersectPostings was moving the iterator forward
		// prematurely making us miss some postings.
		{
			p: [][]storage.SeriesRef{
				{1, 2},
				{1, 2},
				{1, 2},
				{2},
			},
			res: []storage.SeriesRef{2},
		},
	}

	for _, c := range cases {
		ps := make([]Postings, 0, len(c.p))
		for _, postings := range c.p {
			ps = append(ps, newListPostings(postings...))
		}

		res, err := ExpandPostings(Intersect(ps...))

		require.NoError(t, err)
		require.Equal(t, c.res, res)
	}
}

func BenchmarkIntersect(t *testing.B) {
	t.Run("LongPostings1", func(bench *testing.B) {
		var a, b, c, d []storage.SeriesRef

		for i := 0; i < 10000000; i += 2 {
			a = append(a, storage.SeriesRef(i))
		}
		for i := 5000000; i < 5000100; i += 4 {
			b = append(b, storage.SeriesRef(i))
		}
		for i := 5090000; i < 5090600; i += 4 {
			b = append(b, storage.SeriesRef(i))
		}
		for i := 4990000; i < 5100000; i++ {
			c = append(c, storage.SeriesRef(i))
		}
		for i := 4000000; i < 6000000; i++ {
			d = append(d, storage.SeriesRef(i))
		}

		i1 := newListPostings(a...)
		i2 := newListPostings(b...)
		i3 := newListPostings(c...)
		i4 := newListPostings(d...)

		bench.ResetTimer()
		bench.ReportAllocs()
		for i := 0; i < bench.N; i++ {
			if _, err := ExpandPostings(Intersect(i1, i2, i3, i4)); err != nil {
				bench.Fatal(err)
			}
		}
	})

	t.Run("LongPostings2", func(bench *testing.B) {
		var a, b, c, d []storage.SeriesRef

		for i := 0; i < 12500000; i++ {
			a = append(a, storage.SeriesRef(i))
		}
		for i := 7500000; i < 12500000; i++ {
			b = append(b, storage.SeriesRef(i))
		}
		for i := 9000000; i < 20000000; i++ {
			c = append(c, storage.SeriesRef(i))
		}
		for i := 10000000; i < 12000000; i++ {
			d = append(d, storage.SeriesRef(i))
		}

		i1 := newListPostings(a...)
		i2 := newListPostings(b...)
		i3 := newListPostings(c...)
		i4 := newListPostings(d...)

		bench.ResetTimer()
		bench.ReportAllocs()
		for i := 0; i < bench.N; i++ {
			if _, err := ExpandPostings(Intersect(i1, i2, i3, i4)); err != nil {
				bench.Fatal(err)
			}
		}
	})

	// Many matchers(k >> n).
	t.Run("ManyPostings", func(bench *testing.B) {
		var its []Postings

		// 100000 matchers(k=100000).
		for i := 0; i < 100000; i++ {
			var temp []storage.SeriesRef
			for j := storage.SeriesRef(1); j < 100; j++ {
				temp = append(temp, j)
			}
			its = append(its, newListPostings(temp...))
		}

		bench.ResetTimer()
		bench.ReportAllocs()
		for i := 0; i < bench.N; i++ {
			if _, err := ExpandPostings(Intersect(its...)); err != nil {
				bench.Fatal(err)
			}
		}
	})
}

func TestMultiMerge(t *testing.T) {
	i1 := newListPostings(1, 2, 3, 4, 5, 6, 1000, 1001)
	i2 := newListPostings(2, 4, 5, 6, 7, 8, 999, 1001)
	i3 := newListPostings(1, 2, 5, 6, 7, 8, 1001, 1200)

	res, err := ExpandPostings(Merge(i1, i2, i3))
	require.NoError(t, err)
	require.Equal(t, []storage.SeriesRef{1, 2, 3, 4, 5, 6, 7, 8, 999, 1000, 1001, 1200}, res)
}

func TestMergedPostings(t *testing.T) {
	cases := []struct {
		in []Postings

		res Postings
	}{
		{
			in:  []Postings{},
			res: EmptyPostings(),
		},
		{
			in: []Postings{
				newListPostings(),
				newListPostings(),
			},
			res: EmptyPostings(),
		},
		{
			in: []Postings{
				newListPostings(),
			},
			res: newListPostings(),
		},
		{
			in: []Postings{
				EmptyPostings(),
				EmptyPostings(),
				EmptyPostings(),
				EmptyPostings(),
			},
			res: EmptyPostings(),
		},
		{
			in: []Postings{
				newListPostings(1, 2, 3, 4, 5),
				newListPostings(6, 7, 8, 9, 10),
			},
			res: newListPostings(1, 2, 3, 4, 5, 6, 7, 8, 9, 10),
		},
		{
			in: []Postings{
				newListPostings(1, 2, 3, 4, 5),
				newListPostings(4, 5, 6, 7, 8),
			},
			res: newListPostings(1, 2, 3, 4, 5, 6, 7, 8),
		},
		{
			in: []Postings{
				newListPostings(1, 2, 3, 4, 9, 10),
				newListPostings(1, 4, 5, 6, 7, 8, 10, 11),
			},
			res: newListPostings(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11),
		},
		{
			in: []Postings{
				newListPostings(1, 2, 3, 4, 9, 10),
				EmptyPostings(),
				newListPostings(1, 4, 5, 6, 7, 8, 10, 11),
			},
			res: newListPostings(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11),
		},
		{
			in: []Postings{
				newListPostings(1, 2),
				newListPostings(),
			},
			res: newListPostings(1, 2),
		},
		{
			in: []Postings{
				newListPostings(1, 2),
				EmptyPostings(),
			},
			res: newListPostings(1, 2),
		},
	}

	for _, c := range cases {
		t.Run("", func(t *testing.T) {
			if c.res == nil {
				t.Fatal("merge result expectancy cannot be nil")
			}

			expected, err := ExpandPostings(c.res)
			require.NoError(t, err)

			m := Merge(c.in...)

			if c.res == EmptyPostings() {
				require.Equal(t, EmptyPostings(), m)
				return
			}

			if m == EmptyPostings() {
				t.Fatal("merge unexpected result: EmptyPostings sentinel")
			}

			res, err := ExpandPostings(m)
			require.NoError(t, err)
			require.Equal(t, expected, res)
		})
	}
}

func TestMergedPostingsKeepsErrorWhenAllInputsFail(t *testing.T) {
	errFail := errors.New("fail")
	p := Merge(ErrPostings(errFail), ErrPostings(errFail))
	require.False(t, p.Next())
	require.ErrorIs(t, p.Err(), errFail)
}

// failingPostings returns the given refs and then fails with err, rather than
// reporting that it's exhausted.
type failingPostings struct {
	*ListPostings
	err    error
	failed bool
}

func newFailingPostings(err error, refs ...storage.SeriesRef) *failingPostings {
	return &failingPostings{ListPostings: newListPostings(refs...), err: err}
}

func (p *failingPostings) Next() bool {
	ok := p.ListPostings.Next()
	p.failed = p.failed || !ok
	return ok
}

func (p *failingPostings) Seek(v storage.SeriesRef) bool {
	ok := p.ListPostings.Seek(v)
	p.failed = p.failed || !ok
	return ok
}

func (p *failingPostings) Err() error {
	if p.failed {
		return p.err
	}
	return nil
}

func TestMergedPostingsStopsOnInputError(t *testing.T) {
	errFail := errors.New("fail")

	t.Run("Next", func(t *testing.T) {
		p := Merge(
			newFailingPostings(errFail, 1, 3),
			newListPostings(2, 4, 5, 6),
		)
		var got []storage.SeriesRef
		for p.Next() {
			got = append(got, p.At())
		}
		require.Equal(t, []storage.SeriesRef{1, 2, 3}, got)
		require.ErrorIs(t, p.Err(), errFail)
		require.False(t, p.Next())
		require.False(t, p.Seek(6))
	})

	t.Run("Seek", func(t *testing.T) {
		p := Merge(
			newFailingPostings(errFail, 1, 3),
			newListPostings(2, 4, 5, 6),
		)
		require.False(t, p.Seek(5))
		require.ErrorIs(t, p.Err(), errFail)
		require.False(t, p.Next())
	})
}

// Without can yield a value while its exclusion iterator reports an error. The
// merge must report that error rather than silently ignore the exclusion.
func TestMergedPostingsReportsErrorFromSuccessfulAdvance(t *testing.T) {
	errFail := errors.New("fail")
	failing := func() Postings { return Without(newListPostings(1, 3), ErrPostings(errFail)) }

	t.Run("first input", func(t *testing.T) {
		p := Merge(failing(), newListPostings(2, 4))
		defer p.Close()
		require.ErrorIs(t, p.Err(), errFail)
		require.False(t, p.Next())
	})

	t.Run("later input, Next", func(t *testing.T) {
		p := Merge(newListPostings(2, 4), failing())
		defer p.Close()
		require.False(t, p.Next())
		require.ErrorIs(t, p.Err(), errFail)
	})

	t.Run("later input, Seek", func(t *testing.T) {
		p := Merge(newListPostings(2, 4), failing())
		defer p.Close()
		require.False(t, p.Seek(3))
		require.ErrorIs(t, p.Err(), errFail)
	})
}

func TestMergedPostingsAllInputsEmpty(t *testing.T) {
	inputs := func() []Postings {
		exhausted := newListPostings(1, 2)
		for exhausted.Next() {
		}
		return []Postings{newListPostings(), exhausted, EmptyPostings()}
	}

	t.Run("Next", func(t *testing.T) {
		p := Merge(inputs()...)
		require.False(t, p.Next())
		require.NoError(t, p.Err())
	})

	t.Run("Seek", func(t *testing.T) {
		p := Merge(inputs()...)
		require.False(t, p.Seek(0))
		require.NoError(t, p.Err())
	})
}

func TestMergedPostingsSeek(t *testing.T) {
	cases := []struct {
		a, b []storage.SeriesRef

		seek    storage.SeriesRef
		success bool
		res     []storage.SeriesRef
	}{
		{
			a: []storage.SeriesRef{2, 3, 4, 5},
			b: []storage.SeriesRef{6, 7, 8, 9, 10},

			seek:    1,
			success: true,
			res:     []storage.SeriesRef{2, 3, 4, 5, 6, 7, 8, 9, 10},
		},
		{
			a: []storage.SeriesRef{1, 2, 3, 4, 5},
			b: []storage.SeriesRef{6, 7, 8, 9, 10},

			seek:    2,
			success: true,
			res:     []storage.SeriesRef{2, 3, 4, 5, 6, 7, 8, 9, 10},
		},
		{
			a: []storage.SeriesRef{1, 2, 3, 4, 5},
			b: []storage.SeriesRef{4, 5, 6, 7, 8},

			seek:    9,
			success: false,
			res:     nil,
		},
		{
			a: []storage.SeriesRef{1, 2, 3, 4, 9, 10},
			b: []storage.SeriesRef{1, 4, 5, 6, 7, 8, 10, 11},

			seek:    10,
			success: true,
			res:     []storage.SeriesRef{10, 11},
		},
	}

	for _, c := range cases {
		a := newListPostings(c.a...)
		b := newListPostings(c.b...)

		p := Merge(a, b)

		require.Equal(t, c.success, p.Seek(c.seek))

		// After Seek(), At() should be called.
		if c.success {
			start := p.At()
			lst, err := ExpandPostings(p)
			require.NoError(t, err)

			lst = append([]storage.SeriesRef{start}, lst...)
			require.Equal(t, c.res, lst)
		}
	}
}

func TestRemovedPostings(t *testing.T) {
	cases := []struct {
		a, b []storage.SeriesRef
		res  []storage.SeriesRef
	}{
		{
			a:   nil,
			b:   nil,
			res: []storage.SeriesRef(nil),
		},
		{
			a:   []storage.SeriesRef{1, 2, 3, 4},
			b:   nil,
			res: []storage.SeriesRef{1, 2, 3, 4},
		},
		{
			a:   nil,
			b:   []storage.SeriesRef{1, 2, 3, 4},
			res: []storage.SeriesRef(nil),
		},
		{
			a:   []storage.SeriesRef{1, 2, 3, 4, 5},
			b:   []storage.SeriesRef{6, 7, 8, 9, 10},
			res: []storage.SeriesRef{1, 2, 3, 4, 5},
		},
		{
			a:   []storage.SeriesRef{1, 2, 3, 4, 5},
			b:   []storage.SeriesRef{4, 5, 6, 7, 8},
			res: []storage.SeriesRef{1, 2, 3},
		},
		{
			a:   []storage.SeriesRef{1, 2, 3, 4, 9, 10},
			b:   []storage.SeriesRef{1, 4, 5, 6, 7, 8, 10, 11},
			res: []storage.SeriesRef{2, 3, 9},
		},
		{
			a:   []storage.SeriesRef{1, 2, 3, 4, 9, 10},
			b:   []storage.SeriesRef{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11},
			res: []storage.SeriesRef(nil),
		},
	}

	for _, c := range cases {
		a := newListPostings(c.a...)
		b := newListPostings(c.b...)

		res, err := ExpandPostings(newRemovedPostings(a, b))
		require.NoError(t, err)
		require.Equal(t, c.res, res)
	}
}

func TestRemovedNextStackoverflow(t *testing.T) {
	var full []storage.SeriesRef
	var remove []storage.SeriesRef

	var i storage.SeriesRef
	for i = 0; i < 1e7; i++ {
		full = append(full, i)
		remove = append(remove, i)
	}

	flp := newListPostings(full...)
	rlp := newListPostings(remove...)
	rp := newRemovedPostings(flp, rlp)
	gotElem := false
	for rp.Next() {
		gotElem = true
	}

	require.NoError(t, rp.Err())
	require.False(t, gotElem)
}

func TestRemovedPostingsSeek(t *testing.T) {
	cases := []struct {
		a, b []storage.SeriesRef

		seek    storage.SeriesRef
		success bool
		res     []storage.SeriesRef
	}{
		{
			a: []storage.SeriesRef{2, 3, 4, 5},
			b: []storage.SeriesRef{6, 7, 8, 9, 10},

			seek:    1,
			success: true,
			res:     []storage.SeriesRef{2, 3, 4, 5},
		},
		{
			a: []storage.SeriesRef{1, 2, 3, 4, 5},
			b: []storage.SeriesRef{6, 7, 8, 9, 10},

			seek:    2,
			success: true,
			res:     []storage.SeriesRef{2, 3, 4, 5},
		},
		{
			a: []storage.SeriesRef{1, 2, 3, 4, 5},
			b: []storage.SeriesRef{4, 5, 6, 7, 8},

			seek:    9,
			success: false,
			res:     nil,
		},
		{
			a: []storage.SeriesRef{1, 2, 3, 4, 9, 10},
			b: []storage.SeriesRef{1, 4, 5, 6, 7, 8, 10, 11},

			seek:    10,
			success: false,
			res:     nil,
		},
		{
			a: []storage.SeriesRef{1, 2, 3, 4, 9, 10},
			b: []storage.SeriesRef{1, 4, 5, 6, 7, 8, 11},

			seek:    4,
			success: true,
			res:     []storage.SeriesRef{9, 10},
		},
		{
			a: []storage.SeriesRef{1, 2, 3, 4, 9, 10},
			b: []storage.SeriesRef{1, 4, 5, 6, 7, 8, 11},

			seek:    5,
			success: true,
			res:     []storage.SeriesRef{9, 10},
		},
		{
			a: []storage.SeriesRef{1, 2, 3, 4, 9, 10},
			b: []storage.SeriesRef{1, 4, 5, 6, 7, 8, 11},

			seek:    10,
			success: true,
			res:     []storage.SeriesRef{10},
		},
	}

	for _, c := range cases {
		a := newListPostings(c.a...)
		b := newListPostings(c.b...)

		p := newRemovedPostings(a, b)

		require.Equal(t, c.success, p.Seek(c.seek))

		// After Seek(), At() should be called.
		if c.success {
			start := p.At()
			lst, err := ExpandPostings(p)
			require.NoError(t, err)

			lst = append([]storage.SeriesRef{start}, lst...)
			require.Equal(t, c.res, lst)
		}
	}
}

func TestBigEndian(t *testing.T) {
	num := 1000
	// mock a list as postings
	ls := make([]uint32, num)
	ls[0] = 2
	for i := 1; i < num; i++ {
		ls[i] = ls[i-1] + uint32(rand.Int31n(25)) + 2
	}

	beLst := make([]byte, num*4)
	for i := 0; i < num; i++ {
		b := beLst[i*4 : i*4+4]
		binary.BigEndian.PutUint32(b, ls[i])
	}

	t.Run("Iteration", func(t *testing.T) {
		bep := NewBigEndianPostings(beLst)
		for i := 0; i < num; i++ {
			require.True(t, bep.Next())
			require.Equal(t, storage.SeriesRef(ls[i]), bep.At())
		}

		require.False(t, bep.Next())
		require.NoError(t, bep.Err())
	})

	t.Run("Seek", func(t *testing.T) {
		table := []struct {
			seek  uint32
			val   uint32
			found bool
		}{
			{
				ls[0] - 1, ls[0], true,
			},
			{
				ls[4], ls[4], true,
			},
			{
				ls[500] - 1, ls[500], true,
			},
			{
				ls[600] + 1, ls[601], true,
			},
			{
				ls[600] + 1, ls[601], true,
			},
			{
				ls[600] + 1, ls[601], true,
			},
			{
				ls[0], ls[601], true,
			},
			{
				ls[600], ls[601], true,
			},
			{
				ls[999], ls[999], true,
			},
			{
				ls[999] + 10, ls[999], false,
			},
		}

		bep := NewBigEndianPostings(beLst)

		for _, v := range table {
			require.Equal(t, v.found, bep.Seek(storage.SeriesRef(v.seek)))
			require.Equal(t, storage.SeriesRef(v.val), bep.At())
			require.NoError(t, bep.Err())
		}
	})
}

func TestIntersectWithMerge(t *testing.T) {
	// One of the reproducible cases for:
	// https://github.com/prometheus/prometheus/issues/2616
	a := newListPostings(21, 22, 23, 24, 25, 30)

	b := Merge(
		newListPostings(10, 20, 30),
		newListPostings(15, 26, 30),
	)

	p := Intersect(a, b)
	res, err := ExpandPostings(p)

	require.NoError(t, err)
	require.Equal(t, []storage.SeriesRef{30}, res)
}

func TestWithoutPostings(t *testing.T) {
	cases := []struct {
		base Postings
		drop Postings

		res Postings
	}{
		{
			base: EmptyPostings(),
			drop: EmptyPostings(),

			res: EmptyPostings(),
		},
		{
			base: EmptyPostings(),
			drop: newListPostings(1, 2),

			res: EmptyPostings(),
		},
		{
			base: newListPostings(1, 2),
			drop: EmptyPostings(),

			res: newListPostings(1, 2),
		},
		{
			base: newListPostings(),
			drop: newListPostings(),

			res: newListPostings(),
		},
		{
			base: newListPostings(1, 2, 3),
			drop: newListPostings(),

			res: newListPostings(1, 2, 3),
		},
		{
			base: newListPostings(1, 2, 3),
			drop: newListPostings(4, 5, 6),

			res: newListPostings(1, 2, 3),
		},
		{
			base: newListPostings(1, 2, 3),
			drop: newListPostings(3, 4, 5),

			res: newListPostings(1, 2),
		},
	}

	for _, c := range cases {
		t.Run("", func(t *testing.T) {
			if c.res == nil {
				t.Fatal("without result expectancy cannot be nil")
			}

			expected, err := ExpandPostings(c.res)
			require.NoError(t, err)

			w := Without(c.base, c.drop)

			if c.res == EmptyPostings() {
				require.Equal(t, EmptyPostings(), w)
				return
			}

			if w == EmptyPostings() {
				t.Fatal("without unexpected result: EmptyPostings sentinel")
			}

			res, err := ExpandPostings(w)
			require.NoError(t, err)
			require.Equal(t, expected, res)
		})
	}
}

func BenchmarkPostings_Stats(b *testing.B) {
	p := NewMemPostings()

	var seriesID storage.SeriesRef

	createPostingsLabelValues := func(name, valuePrefix string, count int) {
		for n := 1; n < count; n++ {
			value := fmt.Sprintf("%s-%d", valuePrefix, n)
			p.Add(seriesID, labels.FromStrings(name, value))
			seriesID++
		}
	}
	createPostingsLabelValues("__name__", "metrics_name_can_be_very_big_and_bad", 1e3)
	for i := 0; i < 20; i++ {
		createPostingsLabelValues(fmt.Sprintf("host-%d", i), "metrics_name_can_be_very_big_and_bad", 1e3)
		createPostingsLabelValues(fmt.Sprintf("instance-%d", i), "10.0.IP.", 1e3)
		createPostingsLabelValues(fmt.Sprintf("job-%d", i), "Small_Job_name", 1e3)
		createPostingsLabelValues(fmt.Sprintf("err-%d", i), "avg_namespace-", 1e3)
		createPostingsLabelValues(fmt.Sprintf("team-%d", i), "team-", 1e3)
		createPostingsLabelValues(fmt.Sprintf("container_name-%d", i), "pod-", 1e3)
		createPostingsLabelValues(fmt.Sprintf("cluster-%d", i), "newcluster-", 1e3)
		createPostingsLabelValues(fmt.Sprintf("uid-%d", i), "123412312312312311-", 1e3)
		createPostingsLabelValues(fmt.Sprintf("area-%d", i), "new_area_of_work-", 1e3)
		createPostingsLabelValues(fmt.Sprintf("request_id-%d", i), "owner_name_work-", 1e3)
	}
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		p.Stats("__name__")
	}
}

func TestMemPostings_Delete(t *testing.T) {
	p := NewMemPostings()
	p.Add(1, labels.FromStrings("lbl1", "a"))
	p.Add(2, labels.FromStrings("lbl1", "b"))
	p.Add(3, labels.FromStrings("lbl2", "a"))

	before := p.Get(allPostingsKey.Name, allPostingsKey.Value)
	p.Delete(map[storage.SeriesRef]struct{}{
		2: {},
	})
	after := p.Get(allPostingsKey.Name, allPostingsKey.Value)

	// Make sure postings gotten before the delete have the old data when
	// iterated over.
	expanded, err := ExpandPostings(before)
	require.NoError(t, err)
	require.Equal(t, []storage.SeriesRef{1, 2, 3}, expanded)

	// Make sure postings gotten after the delete have the new data when
	// iterated over.
	expanded, err = ExpandPostings(after)
	require.NoError(t, err)
	require.Equal(t, []storage.SeriesRef{1, 3}, expanded)

	deleted := p.Get("lbl1", "b")
	expanded, err = ExpandPostings(deleted)
	require.NoError(t, err)
	require.Equal(t, 0, len(expanded), "expected empty postings, got %v", expanded)
}

func TestShardedPostings(t *testing.T) {
	offsets := FingerprintOffsets{
		{0, 0},
		{5, 0b1 << 62},
		{10, 0b1 << 63},
		{15, 0b11 << 62},
	}
	shard := NewShard(0, 2)
	var refs []storage.SeriesRef
	for i := 0; i < 20; i++ {
		refs = append(refs, storage.SeriesRef(i))
	}
	ps := newListPostings(refs...)
	shardedPostings := NewShardedPostings(ps, shard, offsets)

	for i := 0; i < 10; i++ {
		require.Equal(t, true, shardedPostings.Next())
		require.Equal(t, storage.SeriesRef(i), shardedPostings.At())
	}
	require.Equal(t, false, shardedPostings.Next())
}

func TestNewShardedPostingsKeepsEmptyPostings(t *testing.T) {
	p := NewShardedPostings(EmptyPostings(), NewShard(0, 2), FingerprintOffsets{{0, 0}})
	require.True(t, IsEmptyPostingsType(p))
	require.False(t, IsEmptyPostingsType(NewShardedPostings(NewListPostings([]storage.SeriesRef{1}), NewShard(0, 2), FingerprintOffsets{{0, 0}})))
}

func newShardBoundaryPostings(refs []storage.SeriesRef) Postings {
	return NewShardedPostings(NewListPostings(refs), NewShard(1, 4), FingerprintOffsets{
		{0, 0}, {5, 1 << 62}, {10, 1 << 63}, {15, 3 << 62},
	})
}

func TestShardedPostingsSeekDoesNotEscapeShard(t *testing.T) {
	for _, tc := range []struct {
		name string
		refs []storage.SeriesRef
	}{
		{name: "past upper bound", refs: []storage.SeriesRef{20}},
		{name: "gap across upper bound", refs: []storage.SeriesRef{1, 20}},
		{name: "at exclusive upper bound", refs: []storage.SeriesRef{10}},
		{name: "empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newShardBoundaryPostings(tc.refs)
			// Seeking inside the candidate range must fail if the next ref is outside it.
			require.False(t, p.Seek(5))
			require.NoError(t, p.Err())
		})
	}
}

func TestShardedPostingsNextDoesNotEscapeShard(t *testing.T) {
	for _, tc := range []struct {
		name string
		refs []storage.SeriesRef
		want []storage.SeriesRef
	}{
		{name: "starts past upper bound", refs: []storage.SeriesRef{20}},
		{name: "stops at gap", refs: []storage.SeriesRef{1, 20}, want: []storage.SeriesRef{1}},
		{name: "starts at exclusive upper bound", refs: []storage.SeriesRef{10}},
		{name: "empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Next uses Seek during initialization, so even its first result must be bounded.
			got, err := ExpandPostings(newShardBoundaryPostings(tc.refs))
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestNewMergedPostingsNoInputs(t *testing.T) {
	for _, in := range [][]Postings{nil, {}} {
		var p Postings
		require.NotPanics(t, func() { p = newMergedPostings(in) })
		require.Equal(t, EmptyPostings(), p)
	}
}

// pooledRange returns pooled postings over the refs from..to-1.
func pooledRange(from, to uint32) *pooledBigEndianPostings {
	buf := getPostingsListBuffer(4 * int(to-from))
	for i := range to - from {
		binary.BigEndian.PutUint32(buf[4*i:], from+i)
	}
	return newPooledBigEndianPostings(buf)
}

func TestClosePostingsReleasesEveryLeaf(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(a, b *pooledBigEndianPostings) Postings
		steps int // Next calls before Close; -1 to drain.
	}{
		// a ends first, so intersect and without stop with b part-read.
		{name: "intersect", steps: -1, build: func(a, b *pooledBigEndianPostings) Postings { return Intersect(a, b) }},
		{name: "without", steps: -1, build: func(a, b *pooledBigEndianPostings) Postings { return Without(a, b) }},
		{name: "merge", steps: 1, build: func(a, b *pooledBigEndianPostings) Postings { return Merge(a, b) }},
		{name: "sharded", steps: -1, build: func(a, b *pooledBigEndianPostings) Postings {
			return &ShardedPostings{p: Merge(a, b), maxOffset: 120}
		}},
		{name: "intersect with empty", build: func(a, b *pooledBigEndianPostings) Postings {
			return Intersect(a, EmptyPostings(), b)
		}},
		{name: "without from empty", build: func(a, b *pooledBigEndianPostings) Postings {
			b.Close()
			return Without(EmptyPostings(), a)
		}},
		{name: "merge with error", build: func(a, b *pooledBigEndianPostings) Postings {
			return Merge(a, ErrPostings(errors.New("failed")), b)
		}},
		// The intersection is empty but leaves b part-read, so the merge
		// must close it when it drops it.
		{name: "merge with empty leading input", build: func(a, b *pooledBigEndianPostings) Postings {
			return Merge(Intersect(newListPostings(10), b), a)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := pooledRange(0, 100), pooledRange(50, 200)
			p := tc.build(a, b)
			for i := 0; i != tc.steps; i++ {
				if !p.Next() {
					break
				}
			}
			if tc.steps != 0 {
				// Iteration has stopped, but b was abandoned part-read, so only
				// Close can release it.
				require.True(t, b.pooled, "b released before Close")
			}
			p.Close()
			require.False(t, a.pooled, "a not released")
			require.False(t, b.pooled, "b not released")
		})
	}
}

func TestPooledPostingsUnusableAfterClose(t *testing.T) {
	p := pooledRange(0, 100)
	require.True(t, p.Next())
	require.True(t, p.Next())
	p.Close()
	require.False(t, p.pooled)
	require.Nil(t, p.buf)

	// The buffer may already be someone else's: p must not read it.
	require.False(t, p.Next())
	require.False(t, p.Seek(50))
	require.Equal(t, storage.SeriesRef(1), p.At())

	// A second close is a no-op: the buffer has already gone back.
	p.Close()
	require.Nil(t, p.buf)
}

// BenchmarkMergedPostings measures building a merge of n postings lists and
// then using it in a few ways, from not at all to reading every value.
func BenchmarkMergedPostings(b *testing.B) {
	const perInput = 64

	for _, n := range []int{2, 16, 256, 2048} {
		// Input i holds i, i+n, i+2n, ..., so the inputs interleave.
		lists := make([][]byte, n)
		for i := range lists {
			buf := make([]byte, 0, 4*perInput)
			for j := range perInput {
				buf = binary.BigEndian.AppendUint32(buf, uint32(i+j*n))
			}
			lists[i] = buf
		}
		total := storage.SeriesRef(n * perInput)

		modes := []struct {
			name string
			use  func(Postings) int
		}{
			// The merge is built but never read, like a merge inside an
			// intersection that stops early.
			{"build", func(Postings) int { return 0 }},
			// The merge is read once.
			{"next", func(p Postings) int {
				if p.Next() {
					return 1
				}
				return 0
			}},
			// The merge is first sought to a value half-way through.
			{"seek", func(p Postings) int {
				if p.Seek(total / 2) {
					return 1
				}
				return 0
			}},
			// The merge is read to the end.
			{"all", func(p Postings) int {
				c := 0
				for p.Next() {
					c++
				}
				return c
			}},
		}

		for _, mode := range modes {
			b.Run(fmt.Sprintf("n=%d/%s", n, mode.name), func(b *testing.B) {
				ps := make([]BigEndianPostings, n)
				its := make([]Postings, n)
				b.ReportAllocs()
				for b.Loop() {
					for i, l := range lists {
						ps[i] = BigEndianPostings{list: l}
						its[i] = &ps[i]
					}
					mode.use(Merge(its...))
				}
			})
		}
	}
}

func TestMemPostings_LabelValuesFiltered(t *testing.T) {
	p := NewMemPostings()
	for i := 1; i <= 100; i++ {
		p.Add(storage.SeriesRef(i), labels.FromStrings("a", strconv.Itoa(i)))
	}

	got := p.LabelValuesFiltered("a", func(v string) bool { return len(v) == 1 })
	sort.Strings(got)
	require.Equal(t, []string{"1", "2", "3", "4", "5", "6", "7", "8", "9"}, got)
	require.Empty(t, p.LabelValuesFiltered("missing", func(string) bool { return true }))
}
