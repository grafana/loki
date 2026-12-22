package chunkenc

// normalizedName caches successful name lookups in the iterator. Symbol IDs are
// immutable for this chunk; values sharing a symbol remain unmodified. The
// shared cache still handles misses so normalization is reused across pages.
// An iterator has a single consumer; separate iterators never share this map.
func (r *pcRawIterator) normalizedName(id uint64) (string, error) {
	if name, ok := r.nameCache[id]; ok {
		return name, nil
	}
	name, err := r.c.normalizedName(id, r.dictionary)
	if err != nil {
		return "", err
	}
	if r.nameCache == nil {
		r.nameCache = make(map[uint64]string)
	}
	if len(r.nameCache) < 64 {
		r.nameCache[id] = name
	}
	return name, nil
}
