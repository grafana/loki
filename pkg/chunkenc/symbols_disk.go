package chunkenc

import (
	"encoding/binary"
	"math"

	"github.com/cespare/xxhash/v2"
	"github.com/pkg/errors"
	"github.com/prometheus/prometheus/model/labels"
)

// A SymbolStore is a BlockStore that also holds the structured metadata
// symbols of a chunk off the heap, in an area of its own, such as a part of a
// memory-mapped file. A MemChunk whose store is a SymbolStore keeps its
// symbols there (see SetBlockStore).
type SymbolStore interface {
	BlockStore
	// GrowSymbols returns the symbols area with at least n bytes that the
	// chunk may write to, or an error if the store cannot hold them. The area
	// keeps its backing, and what was written to it, for as long as the
	// chunk lives.
	GrowSymbols(n int) ([]byte, error)
}

// errSymbolsFull means a SymbolStore cannot hold the next symbol, so the
// symbolizer moves its symbols to the heap.
var errSymbolsFull = errors.New("the symbol store cannot hold the symbol")

// minSymbolSlots is the size of a diskSymbols' hash table before it grows.
const minSymbolSlots = 64

// diskSymbols holds a symbolizer's labels in a SymbolStore's area, in the
// form that the symbolizer serializes them: each label's length as a uvarint
// and its bytes, in the order of their symbols. So the symbolizer checkpoints
// and serializes the area as it is. The heap keeps only where each label
// starts and a hash table of symbols, which hold no pointers, about 13 bytes
// for each label.
type diskSymbols struct {
	store SymbolStore
	// area is the store's area, or nil until a label is added, and used the
	// bytes of it that the labels take.
	area []byte
	used int
	// offs holds where the label of each symbol starts in the area.
	offs []uint32
	// slots is an open-addressing hash table of the labels, by xxhash, with
	// linear probing: each slot holds a symbol plus one, or 0 when empty.
	slots []uint32
}

// label returns the bytes of the label of symbol id, in the area.
func (d *diskSymbols) label(id uint32) []byte {
	off := d.offs[id]
	n, k := binary.Uvarint(d.area[off:])
	start := int(off) + k
	return d.area[start : start+int(n)]
}

// find returns the symbol of lbl, whose hash is h, or the slot where it goes.
func (d *diskSymbols) find(lbl string, h uint64) (id uint32, slot int, ok bool) {
	mask := uint64(len(d.slots) - 1)
	for i := h & mask; ; i = (i + 1) & mask {
		v := d.slots[i]
		if v == 0 {
			return 0, int(i), false
		}
		if string(d.label(v-1)) == lbl {
			return v - 1, int(i), true
		}
	}
}

// add returns the symbol of lbl, and whether it is new, adding it if it is.
// It returns errSymbolsFull, having changed nothing, if the store cannot hold
// it.
func (d *diskSymbols) add(lbl string) (uint32, bool, error) {
	if len(d.slots) == 0 {
		d.slots = make([]uint32, minSymbolSlots)
	}
	h := xxhash.Sum64String(lbl)
	id, slot, ok := d.find(lbl, h)
	if ok {
		return id, false, nil
	}
	id, err := d.append(lbl)
	if err != nil {
		return 0, false, err
	}
	if len(d.offs)*4 > len(d.slots)*3 {
		d.rehash(len(d.slots) * 2)
	} else {
		d.slots[slot] = id + 1
	}
	return id, true, nil
}

// append writes lbl at the end of the area as the next symbol, without
// adding it to the hash table.
func (d *diskSymbols) append(lbl string) (uint32, error) {
	need := d.used + binary.MaxVarintLen64 + len(lbl)
	if uint64(need) > math.MaxUint32 || uint64(len(d.offs)) >= math.MaxUint32 {
		return 0, errSymbolsFull
	}
	if need > len(d.area) {
		area, err := d.store.GrowSymbols(need)
		if err != nil || len(area) < need {
			return 0, errSymbolsFull
		}
		d.area = area
	}
	off := d.used
	e := binary.AppendUvarint(d.area[off:off], uint64(len(lbl)))
	e = append(e, lbl...)
	d.used += len(e)
	d.offs = append(d.offs, uint32(off))
	return uint32(len(d.offs) - 1), nil
}

// rehash rebuilds the hash table with n slots, reading the labels again from
// the area.
func (d *diskSymbols) rehash(n int) {
	d.slots = make([]uint32, n)
	for id := range d.offs {
		d.insert(uint32(id))
	}
}

// insert adds symbol id, whose label is in the area, to the hash table.
func (d *diskSymbols) insert(id uint32) {
	mask := uint64(len(d.slots) - 1)
	i := xxhash.Sum64(d.label(id)) & mask
	for d.slots[i] != 0 {
		i = (i + 1) & mask
	}
	d.slots[i] = id + 1
}

// moveToDisk moves the labels of s to store, keeping every symbol, and which
// symbol each label resolves to, as they were, so s goes on as it would on
// the heap. It does nothing to a read-only symbolizer or one already in a
// store, and leaves s on the heap if store cannot hold its labels.
func (s *symbolizer) moveToDisk(store SymbolStore) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if s.readOnly || s.disk != nil {
		return nil
	}
	d := &diskSymbols{store: store}
	for _, lbl := range s.labels {
		if _, err := d.append(lbl); err != nil {
			return err
		}
	}
	slots := minSymbolSlots
	for len(d.offs)*4 > slots*3 {
		slots *= 2
	}
	d.slots = make([]uint32, slots)
	for id, lbl := range s.labels {
		// A label that is in the table twice, as positions that a rewrite
		// blanked are, resolves to the symbol that the map holds.
		if s.symbolsMap[lbl] == uint32(id) {
			d.insert(uint32(id))
		}
	}
	s.disk, s.labels, s.symbolsMap = d, nil, nil
	return nil
}

// materializeLocked moves the labels of s back to the heap, as copies, with
// the symbols that they resolve to. It must be called with s's lock held.
func (s *symbolizer) materializeLocked() {
	d := s.disk
	if d == nil {
		return
	}
	s.labels = make([]string, len(d.offs))
	for id := range d.offs {
		s.labels[id] = string(d.label(uint32(id)))
	}
	s.symbolsMap = make(map[string]uint32, len(d.offs))
	for _, v := range d.slots {
		if v != 0 {
			s.symbolsMap[s.labels[v-1]] = v - 1
		}
	}
	s.disk = nil
}

// materialize is materializeLocked for a caller without the lock.
func (s *symbolizer) materialize() {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.materializeLocked()
}

// addAllDisk returns the symbols of lbls from s's store, adding those that are
// new, under one lock, or false if s is not in a store. A store that cannot
// hold a label moves s back to the heap, with the labels added so far, and
// returns false.
func (s *symbolizer) addAllDisk(lbls labels.Labels) (symbols, bool) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if s.disk == nil {
		return nil, false
	}
	syms := make([]symbol, 0, lbls.Len())
	ok := true
	lbls.Range(func(l labels.Label) {
		if !ok {
			return
		}
		var sym symbol
		if sym.Name, ok = s.addDiskLocked(l.Name); ok {
			sym.Value, ok = s.addDiskLocked(l.Value)
		}
		syms = append(syms, sym)
	})
	if !ok {
		s.materializeLocked()
		return nil, false
	}
	return syms, true
}

// addDiskLocked adds lbl to s's store, or returns false if the store cannot
// hold it. It must be called with s's lock held.
func (s *symbolizer) addDiskLocked(lbl string) (uint32, bool) {
	id, added, err := s.disk.add(lbl)
	if err != nil {
		return 0, false
	}
	if added {
		s.size += len(lbl)
	}
	return id, true
}

// addDisk returns the symbol of lbl from s's store, adding it if it is new, or
// false if s is not in a store. A store that cannot hold lbl moves s back to
// the heap, and returns false.
func (s *symbolizer) addDisk(lbl string) (uint32, bool) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if s.disk == nil {
		return 0, false
	}
	id, ok := s.addDiskLocked(lbl)
	if !ok {
		s.materializeLocked()
	}
	return id, ok
}
