package chunkenc

import (
	"fmt"
	"slices"
	"strings"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/prometheus/prometheus/model/labels"
)

type pcMetadataField struct {
	id    uint64
	name  string
	value int
}

// Only the last materialized shape is retained, with at most 64 fields.
// Both slices belong exclusively to one iterator.
type pcMetadataShape struct {
	fields        []pcMetadataField
	order         []uint8
	valid, unique bool
}

func (r *pcRawIterator) readMetadata(skipRow bool) (int, error) {
	r.labels = labels.EmptyLabels()
	r.originalMetadata = r.originalMetadata[:0]
	n := r.metadata.u()
	if r.metadata.err != nil || n > len(r.metadata.b) {
		r.metaShape.valid = false
		return n, fmt.Errorf("invalid metadata count")
	}
	r.scratch.Reset()
	if skipRow || n < 8 || n > 64 {
		if !skipRow {
			r.metaShape.valid = false
		}
		for i := 0; i < n; i++ {
			id, value := r.metadata.u(), r.metadata.u()
			if r.metadata.err != nil || id >= len(r.dictionary) || value >= len(r.dictionary) {
				return n, fmt.Errorf("invalid metadata symbol")
			}
			if skipRow {
				continue
			}
			if r.retainMetadata {
				r.originalMetadata = append(r.originalMetadata, logproto.LabelAdapter{Name: r.dictionary[id], Value: r.dictionary[value]})
			}
			name, err := r.normalizedName(uint64(id))
			if err != nil {
				return n, err
			}
			r.scratch.Add(name, r.dictionary[value])
		}
		if !skipRow {
			r.scratch.Sort()
			r.labels = r.scratch.Labels()
		}
		return n, nil
	}

	s := &r.metaShape
	same := s.valid && len(s.fields) == n
	// A malformed or partially parsed row must not leave a usable permutation.
	s.valid = false
	if cap(s.fields) < n {
		s.fields = make([]pcMetadataField, n)
		s.order = make([]uint8, n)
	} else {
		s.fields = s.fields[:n]
		s.order = s.order[:n]
	}
	for i := 0; i < n; i++ {
		id, value := r.metadata.u(), r.metadata.u()
		if r.metadata.err != nil || id >= len(r.dictionary) || value >= len(r.dictionary) {
			return n, fmt.Errorf("invalid metadata symbol")
		}
		if r.retainMetadata {
			r.originalMetadata = append(r.originalMetadata, logproto.LabelAdapter{Name: r.dictionary[id], Value: r.dictionary[value]})
		}
		f := &s.fields[i]
		if !same || f.id != uint64(id) {
			same = false
			name, err := r.normalizedName(uint64(id))
			if err != nil {
				return n, err
			}
			f.id, f.name = uint64(id), name
		}
		f.value = value
	}
	if !same {
		for i := range s.order {
			s.order[i] = uint8(i)
		}
		slices.SortFunc(s.order, func(a, b uint8) int {
			return strings.Compare(s.fields[a].name, s.fields[b].name)
		})
		s.unique = true
		for i := 1; i < n; i++ {
			if s.fields[s.order[i-1]].name == s.fields[s.order[i]].name {
				s.unique = false
				break
			}
		}
	}
	s.valid = true
	if s.unique {
		for _, i := range s.order {
			f := &s.fields[i]
			r.scratch.Add(f.name, r.dictionary[f.value])
		}
	} else {
		// Preserve the original sorting/tie behavior, including invalid duplicate
		// labels; do not collapse raw IDs whose normalized names collide.
		for _, f := range s.fields {
			r.scratch.Add(f.name, r.dictionary[f.value])
		}
		r.scratch.Sort()
	}
	r.labels = r.scratch.Labels()
	return n, nil
}
