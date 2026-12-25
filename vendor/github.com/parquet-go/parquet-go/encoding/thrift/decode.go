package thrift

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"sync/atomic"
	"unsafe"
)

// Unmarshal deserializes the thrift data from b to v using to the protocol p.
//
// The function errors if the data in b does not match the type of v.
//
// The function panics if v cannot be converted to a thrift representation.
//
// As an optimization, the value passed in v may be reused across multiple calls
// to Unmarshal, allowing the function to reuse objects referenced by pointer
// fields of struct values: non-nil pointer fields present in the input have
// their pointed-to value zeroed and decoded in place, and pointer fields
// absent from the input are set to nil. When reusing objects, the application
// remains responsible for resetting non-pointer state of v (scalars, strings,
// and slice lengths) before calling Unmarshal again.
func Unmarshal(p Protocol, b []byte, v any) error {
	pr := p.NewReaderFromBytes(slices.Clone(b))

	if err := NewDecoder(pr).Decode(v); err != nil {
		return err
	}

	if n := len(b) - pr.BytesRead(); n != 0 {
		return fmt.Errorf("unexpected trailing bytes at the end of thrift input: %d", n)
	}

	return nil
}

type Decoder struct {
	r Reader
	f Flags
}

func NewDecoder(r Reader) *Decoder {
	return &Decoder{r: r, f: decoderFlags(r)}
}

func (d *Decoder) Decode(v any) error {
	t := reflect.TypeOf(v)
	p := reflect.ValueOf(v)

	if t.Kind() != reflect.Pointer {
		panic("thrift.(*Decoder).Decode: expected pointer type but got " + t.String())
	}

	t = t.Elem()
	p = p.Elem()

	cache, _ := decoderCache.Load().(map[typeID]DecodeFunc)
	decode, _ := cache[makeTypeID(t)]

	if decode == nil {
		decode = DecodeFuncOf(t, make(DecodeFuncCache))

		newCache := make(map[typeID]DecodeFunc, len(cache)+1)
		newCache[makeTypeID(t)] = decode
		maps.Copy(newCache, cache)

		decoderCache.Store(newCache)
	}

	return decode(d.r, p, d.f)
}

func (d *Decoder) Reset(r Reader) {
	d.r = r
	d.f = d.f.Without(protocolFlags).With(decoderFlags(r))
}

func (d *Decoder) SetStrict(enabled bool) {
	if enabled {
		d.f = d.f.With(Strict)
	} else {
		d.f = d.f.Without(Strict)
	}
}

func decoderFlags(r Reader) Flags {
	return Flags(r.Protocol().Features() << featuresBitOffset)
}

var decoderCache atomic.Value // map[typeID]DecodeFunc

// DecodeFunc is a function that decodes a value from a thrift reader.
type DecodeFunc func(Reader, reflect.Value, Flags) error

// DecodeFuncCache is a cache for decode functions.
type DecodeFuncCache map[reflect.Type]DecodeFunc

// DecodeFuncFor returns the decode function for type T.
// This is a convenience wrapper around DecodeFuncOf using reflect.TypeFor.
func DecodeFuncFor[T any](cache DecodeFuncCache) DecodeFunc {
	return DecodeFuncOf(reflect.TypeFor[T](), cache)
}

// DecodeFuncOf returns the decode function for the given type.
func DecodeFuncOf(t reflect.Type, seen DecodeFuncCache) DecodeFunc {
	f := seen[t]
	if f != nil {
		return f
	}

	if isUnion(t) {
		return decodeFuncUnionOf(t, seen)
	}

	// Check if type implements Value interface first
	if t.Implements(valueType) {
		zv := reflect.Zero(t).Interface().(Value)
		f = zv.DecodeFunc(seen)
		seen[t] = f
		return f
	}

	switch t.Kind() {
	case reflect.Bool:
		f = decodeBool
	case reflect.Int8:
		f = decodeInt8
	case reflect.Int16:
		f = decodeInt16
	case reflect.Int32:
		f = decodeInt32
	case reflect.Int64, reflect.Int:
		f = decodeInt64
	case reflect.Float32, reflect.Float64:
		f = decodeFloat64
	case reflect.String:
		f = decodeString
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 { // []byte
			f = decodeBytes
		} else {
			f = decodeFuncSliceOf(t, seen)
		}
	case reflect.Map:
		f = decodeFuncMapOf(t, seen)
	case reflect.Struct:
		f = decodeFuncStructOf(t, seen)
	case reflect.Pointer:
		f = decodeFuncPtrOf(t, seen)
	default:
		panic("type cannot be decoded in thrift: " + t.String())
	}
	seen[t] = f
	return f
}

func decodeBool(r Reader, v reflect.Value, _ Flags) error {
	b, err := r.ReadBool()
	if err != nil {
		return err
	}
	v.SetBool(b)
	return nil
}

func decodeInt8(r Reader, v reflect.Value, _ Flags) error {
	i, err := r.ReadInt8()
	if err != nil {
		return err
	}
	v.SetInt(int64(i))
	return nil
}

func decodeInt16(r Reader, v reflect.Value, _ Flags) error {
	i, err := r.ReadInt16()
	if err != nil {
		return err
	}
	v.SetInt(int64(i))
	return nil
}

func decodeInt32(r Reader, v reflect.Value, _ Flags) error {
	i, err := r.ReadInt32()
	if err != nil {
		return err
	}
	v.SetInt(int64(i))
	return nil
}

func decodeInt64(r Reader, v reflect.Value, _ Flags) error {
	i, err := r.ReadInt64()
	if err != nil {
		return err
	}
	v.SetInt(int64(i))
	return nil
}

func decodeFloat64(r Reader, v reflect.Value, _ Flags) error {
	f, err := r.ReadFloat64()
	if err != nil {
		return err
	}
	v.SetFloat(f)
	return nil
}

func decodeString(r Reader, v reflect.Value, _ Flags) error {
	s, err := r.ReadString()
	if err != nil {
		return err
	}
	v.SetString(s)
	return nil
}

func decodeBytes(r Reader, v reflect.Value, _ Flags) error {
	b, err := r.ReadBytes()
	if err != nil {
		return err
	}
	v.SetBytes(b)
	return nil
}

func decodeFuncSliceOf(t reflect.Type, seen DecodeFuncCache) DecodeFunc {
	elem := t.Elem()
	typ := TypeOf(elem)
	dec := DecodeFuncOf(elem, seen)

	return func(r Reader, v reflect.Value, flags Flags) error {
		l, err := r.ReadList()
		if err != nil {
			return err
		}

		// Sometimes the list type is set to TRUE when the list contains only
		// TRUE values. Thrift does not seem to optimize the encoding by
		// omitting the boolean values that are known to all be TRUE, we still
		// need to decode them.
		switch l.Type {
		case TRUE:
			l.Type = BOOL
		}

		size := int(l.Size)
		if err := checkCount(r, "list size", size, 1); err != nil {
			return err
		}

		// TODO: implement type conversions?
		if typ != l.Type {
			if flags.Have(Strict) {
				return &TypeMismatch{item: "list item", Expect: typ, Found: l.Type}
			}
			return skipListItems(r, l)
		}

		flags = flags.Only(decodeFlags)
		if size <= maxContainerPrealloc || v.Cap() >= size {
			if v.IsNil() {
				v.Set(reflect.MakeSlice(t, size, size))
			} else if v.Cap() >= size {
				v.SetLen(size)
			} else {
				v.Grow(size - v.Len())
				v.SetLen(size)
			}
			for i := range size {
				if err := dec(r, v.Index(i), flags); err != nil {
					return with(dontExpectEOF(err), &decodeErrorList{cause: l, index: i})
				}
			}
			return nil
		}

		hint := maxContainerPrealloc
		if v.Cap() > hint {
			hint = v.Cap()
		}
		if v.IsNil() || v.Cap() < hint {
			v.Set(reflect.MakeSlice(t, 0, hint))
		} else {
			v.SetLen(0)
		}
		for i := range size {
			if v.Len() == v.Cap() {
				extra := max(v.Cap(), 1)
				v.Grow(extra)
			}
			v.SetLen(v.Len() + 1)
			if err := dec(r, v.Index(i), flags); err != nil {
				return with(dontExpectEOF(err), &decodeErrorList{cause: l, index: i})
			}
		}
		return nil
	}
}

func decodeFuncMapOf(t reflect.Type, seen DecodeFuncCache) DecodeFunc {
	key, elem := t.Key(), t.Elem()
	if elem.Size() == 0 { // map[?]struct{}
		return decodeFuncMapAsSetOf(t, seen)
	}

	mapType := reflect.MapOf(key, elem)
	keyZero := reflect.Zero(key)
	elemZero := reflect.Zero(elem)
	keyType := TypeOf(key)
	elemType := TypeOf(elem)
	decodeKey := DecodeFuncOf(key, seen)
	decodeElem := DecodeFuncOf(elem, seen)

	return func(r Reader, v reflect.Value, flags Flags) error {
		m, err := r.ReadMap()
		if err != nil {
			return err
		}

		size := int(m.Size)
		if err := checkCount(r, "map size", size, 2); err != nil {
			return err
		}
		hint := min(size, maxContainerPrealloc)
		v.Set(reflect.MakeMapWithSize(mapType, hint))

		if size == 0 { // empty map
			return nil
		}

		// TODO: implement type conversions?
		if keyType != m.Key {
			if flags.Have(Strict) {
				return &TypeMismatch{item: "map key", Expect: keyType, Found: m.Key}
			}
			return skipMapItems(r, m)
		}

		if elemType != m.Value {
			if flags.Have(Strict) {
				return &TypeMismatch{item: "map value", Expect: elemType, Found: m.Value}
			}
			return skipMapItems(r, m)
		}

		tmpKey := reflect.New(key).Elem()
		tmpElem := reflect.New(elem).Elem()
		flags = flags.Only(decodeFlags)

		for i := range size {
			if err := decodeKey(r, tmpKey, flags); err != nil {
				return with(dontExpectEOF(err), &decodeErrorMap{cause: m, index: i})
			}
			if err := decodeElem(r, tmpElem, flags); err != nil {
				return with(dontExpectEOF(err), &decodeErrorMap{cause: m, index: i})
			}
			v.SetMapIndex(tmpKey, tmpElem)
			tmpKey.Set(keyZero)
			tmpElem.Set(elemZero)
		}

		return nil
	}
}

func decodeFuncMapAsSetOf(t reflect.Type, seen DecodeFuncCache) DecodeFunc {
	key, elem := t.Key(), t.Elem()
	keyZero := reflect.Zero(key)
	elemZero := reflect.Zero(elem)
	typ := TypeOf(key)
	dec := DecodeFuncOf(key, seen)

	return func(r Reader, v reflect.Value, flags Flags) error {
		s, err := r.ReadSet()
		if err != nil {
			return err
		}

		// See decodeFuncSliceOf for details about why this type conversion
		// needs to be done.
		switch s.Type {
		case TRUE:
			s.Type = BOOL
		}

		size := int(s.Size)
		if err := checkCount(r, "set size", size, 1); err != nil {
			return err
		}
		hint := min(size, maxContainerPrealloc)
		v.Set(reflect.MakeMapWithSize(t, hint))

		if size == 0 {
			return nil
		}

		// TODO: implement type conversions?
		if typ != s.Type {
			if flags.Have(Strict) {
				return &TypeMismatch{item: "list item", Expect: typ, Found: s.Type}
			}
			return skipSetItems(r, s)
		}

		tmp := reflect.New(key).Elem()
		flags = flags.Only(decodeFlags)

		for i := range size {
			if err := dec(r, tmp, flags); err != nil {
				return with(dontExpectEOF(err), &decodeErrorSet{cause: s, index: i})
			}
			v.SetMapIndex(tmp, elemZero)
			tmp.Set(keyZero)
		}

		return nil
	}
}

type structDecoder struct {
	fields   []structDecoderField
	minID    int16
	required []uint64
	// clears contains the indices (into fields) of pointer-typed and
	// union-typed fields. Such fields absent from the input are zeroed
	// after decoding, so that reusing a previously decoded value as the
	// decode target produces the same result as decoding into a fresh
	// value. Without this, stale pointers (or stale union members) from a
	// previous decode would survive, which is invisible for regular
	// optional fields but corrupts values where "which member is non-nil"
	// carries meaning.
	clears []int
	// nested contains value-struct fields that have pointer, union, or
	// embedded pointer descendants to clear when the field is absent.
	nested []structDecoderNested
	// embedded contains anonymous pointer struct embeddings that promote
	// at least one Thrift field, ordered outermost to innermost. An
	// embedding is nilled when none of its promoted fields is decoded.
	embedded []structDecoderEmbedded
}

type structDecoderEmbedded struct {
	index  []int
	parent int
}

type structDecoderNested struct {
	field  int
	direct bool
	plan   clearPlan
}

type ptrSpan struct {
	offset uintptr
	count  uintptr
}

type unionClear struct {
	offset uintptr
	typ    reflect.Type
}

type clearPlan struct {
	ptrs   []ptrSpan
	unions []unionClear
}

const ptrSize = unsafe.Sizeof(unsafe.Pointer(nil))

var structDecodePC = reflect.ValueOf((&structDecoder{}).decode).Pointer()

func (p clearPlan) empty() bool {
	return len(p.ptrs) == 0 && len(p.unions) == 0
}

func (p clearPlan) shift(delta uintptr) clearPlan {
	if delta == 0 {
		return p
	}
	shifted := clearPlan{
		ptrs:   make([]ptrSpan, len(p.ptrs)),
		unions: make([]unionClear, len(p.unions)),
	}
	for i, s := range p.ptrs {
		shifted.ptrs[i] = ptrSpan{offset: s.offset + delta, count: s.count}
	}
	for i, u := range p.unions {
		shifted.unions[i] = unionClear{offset: u.offset + delta, typ: u.typ}
	}
	return shifted
}

func (p *clearPlan) clearBase(base unsafe.Pointer) {
	for _, span := range p.ptrs {
		ptrs := unsafe.Slice((*unsafe.Pointer)(unsafe.Add(base, span.offset)), span.count)
		for i := range ptrs {
			if ptrs[i] != nil {
				ptrs[i] = nil
			}
		}
	}
	for _, u := range p.unions {
		ptr := unsafe.Add(base, u.offset)
		if u.typ.Size() == 2*ptrSize {
			if *(*[2]uintptr)(ptr) != [2]uintptr{} {
				reflect.NewAt(u.typ, ptr).Elem().SetZero()
			}
		} else {
			x := reflect.NewAt(u.typ, ptr).Elem()
			if !x.IsZero() {
				x.SetZero()
			}
		}
	}
}

func settableValue(v reflect.Value) reflect.Value {
	if !v.CanSet() && v.CanAddr() {
		return reflect.NewAt(v.Type(), v.Addr().UnsafePointer()).Elem()
	}
	return v
}

func (dec *structDecoder) markEmbedded(seen []uint64, j int) {
	for ; j >= 0; j = dec.embedded[j].parent {
		k := len(dec.fields) + j
		seen[k/64] |= 1 << (k % 64)
	}
}

func (dec *structDecoder) clearEmbedded(v reflect.Value, seen []uint64) {
clearEmbedded:
	for j, embedded := range dec.embedded {
		i := len(dec.fields) + j
		if seen[i/64]&(1<<(i%64)) != 0 {
			continue
		}
		x := v
		for _, idx := range embedded.index {
			if x.Kind() == reflect.Pointer {
				if x.IsNil() {
					continue clearEmbedded
				}
				x = x.Elem()
			}
			x = x.Field(idx)
		}
		if !x.IsNil() {
			settableValue(x).SetZero()
		}
	}
}

func (dec *structDecoder) clearNested(v reflect.Value, seen []uint64) {
	var base unsafe.Pointer
	if v.CanAddr() {
		base = v.Addr().UnsafePointer()
	}
clearNested:
	for _, nested := range dec.nested {
		i := nested.field
		if seen[i/64]&(1<<(i%64)) != 0 {
			continue
		}
		if nested.direct {
			if base != nil {
				nested.plan.clearBase(base)
			}
			continue
		}
		x := v
		for _, j := range dec.fields[i].index {
			if x.Kind() == reflect.Pointer {
				if x.IsNil() {
					continue clearNested
				}
				x = x.Elem()
			}
			x = x.Field(j)
		}
		if x.CanAddr() {
			nested.plan.clearBase(x.Addr().UnsafePointer())
		}
	}
}

func (dec *structDecoder) decode(r Reader, v reflect.Value, flags Flags) error {
	flags = flags.Only(decodeFlags)
	coalesceBool := flags.Have(coalesceBoolFields)

	// seen tracks which of the (sparse, id-indexed) fields were observed
	// in the input; required is sized to the same word count.
	var seenBuf [4]uint64
	seen := seenBuf[:]
	if n := len(dec.required); n > len(seenBuf) {
		seen = make([]uint64, n)
	}

	// Inlined readStruct loop to avoid closure overhead
	lastFieldID := int16(0)
	numFields := 0

decodeFields:
	for {
		f, err := r.ReadField()
		if err != nil {
			if numFields > 0 {
				err = dontExpectEOF(err)
			}
			return err
		}

		if f.Type == STOP {
			break
		}

		if f.Delta {
			f.ID += lastFieldID
			f.Delta = false
		}

		i := int(f.ID) - int(dec.minID)
		var field *structDecoderField
		if i >= 0 && i < len(dec.fields) && dec.fields[i].decode != nil {
			field = &dec.fields[i]
		}
		// Unknown fields and (in non-strict mode) type-mismatched fields
		// are consumed so the stream stays aligned, and left unseen: they
		// were not decoded, so they must not satisfy the required check nor
		// protect a stale pointer from the clearUnseen pass below.
		// TODO: implement type conversions?
		if field == nil || (f.Type != field.typ && !(f.Type == TRUE && field.typ == BOOL)) {
			if field != nil && flags.Have(Strict) {
				return &TypeMismatch{item: "field value", Expect: field.typ, Found: f.Type}
			}
			if err := skip(r, f.Type); err != nil {
				return with(dontExpectEOF(err), &decodeErrorField{cause: f})
			}
			lastFieldID = f.ID
			numFields++
			continue decodeFields
		}
		seen[i/64] |= 1 << (i % 64)
		if field.embedded != 0 {
			dec.markEmbedded(seen, int(field.embedded)-1)
		}

		x := v
		for depth, idx := range field.index {
			if x.Kind() == reflect.Pointer {
				x = x.Elem()
			}
			if x = x.Field(idx); x.Kind() == reflect.Pointer {
				if x.IsNil() {
					if depth+1 < len(field.index) {
						x = settableValue(x)
					}
					x.Set(reflect.New(x.Type().Elem()))
				}
			}
		}

		if coalesceBool && (f.Type == TRUE || f.Type == FALSE) {
			for x.Kind() == reflect.Pointer {
				if x.IsNil() {
					x.Set(reflect.New(x.Type().Elem()))
				}
				x = x.Elem()
			}
			// Handle BoolValue types (like Null[bool])
			if x.Type().Implements(boolValueType) {
				x.FieldByName("V").SetBool(f.Type == TRUE)
				x.FieldByName("Valid").SetBool(true)
			} else {
				x.SetBool(f.Type == TRUE)
			}
			lastFieldID = f.ID
			numFields++
			continue decodeFields
		}

		if err := field.decode(r, x, flags.With(field.flags)); err != nil {
			return with(dontExpectEOF(err), &decodeErrorField{cause: f})
		}

		lastFieldID = f.ID
		numFields++
	}

	for i, required := range dec.required {
		if mask := required & seen[i]; mask != required {
			missing := required &^ seen[i]
			i *= 64
			for (missing & 1) == 0 {
				missing >>= 1
				i++
			}
			field := &dec.fields[i]
			return &MissingField{Field: Field{ID: field.id, Type: field.typ}}
		}
	}

	if len(dec.embedded) != 0 {
		dec.clearEmbedded(v, seen)
	}

clearUnseen:
	for _, i := range dec.clears {
		if seen[i/64]&(1<<(i%64)) != 0 {
			continue
		}
		x := v
		for _, j := range dec.fields[i].index {
			if x.Kind() == reflect.Pointer {
				if x.IsNil() {
					continue clearUnseen
				}
				x = x.Elem()
			}
			x = x.Field(j)
		}
		// x is either a pointer field or a union struct; zeroing a union
		// nils its member interface, marking the union unset.
		if x.Kind() == reflect.Pointer {
			if !x.IsNil() {
				settableValue(x).SetZero()
			}
		} else if !x.IsZero() {
			settableValue(x).SetZero()
		}
	}

	if len(dec.nested) != 0 {
		dec.clearNested(v, seen)
	}

	return nil
}

type structDecoderField struct {
	index    []int
	decode   DecodeFunc
	id       int16
	flags    Flags
	embedded uint16
	typ      Type
}

func decodeFuncStructOf(t reflect.Type, seen DecodeFuncCache) DecodeFunc {
	dec := &structDecoder{}
	decode := dec.decode
	seen[t] = decode

	type fieldInfo struct {
		structDecoderField
		goType reflect.Type
	}
	fields := make([]fieldInfo, 0, t.NumField())
	forEachStructField(t, nil, func(f structField) {
		fields = append(fields, fieldInfo{
			structDecoderField: structDecoderField{
				index:  f.index,
				id:     f.id,
				flags:  f.flags,
				typ:    TypeOf(f.typ),
				decode: decodeFuncStructFieldOf(f, seen),
			},
			goType: f.typ,
		})
	})

	minID := int16(0)
	maxID := int16(0)

	for _, f := range fields {
		if f.id < minID || minID == 0 {
			minID = f.id
		}
		if f.id > maxID {
			maxID = f.id
		}
	}

	dec.fields = make([]structDecoderField, (maxID-minID)+1)
	dec.minID = minID

	var plans map[reflect.Type]clearPlan
	for _, f := range fields {
		i := int(f.id - minID)
		p := dec.fields[i]
		if p.decode != nil {
			panic(fmt.Errorf("thrift struct field id %d is present multiple times in %s with types %s and %s", f.id, t, p.typ, f.typ))
		}

		// Record any pointer embeddings along f.index, outermost first, so
		// decoding a promoted field keeps its enclosing embeddings alive and
		// absent embeddings are detached before clearing promoted fields.
		parent := t
		embedding := -1
		for n, j := range f.index[:len(f.index)-1] {
			parent = parent.Field(j).Type
			if parent.Kind() == reflect.Pointer {
				parent = parent.Elem()
				index := f.index[:n+1]
				k := -1
				for idx := range dec.embedded {
					if slices.Equal(dec.embedded[idx].index, index) {
						k = idx
						break
					}
				}
				if k < 0 {
					k = len(dec.embedded)
					dec.embedded = append(dec.embedded, structDecoderEmbedded{
						index:  index,
						parent: embedding,
					})
				}
				embedding = k
			}
		}
		f.embedded = uint16(embedding + 1)
		dec.fields[i] = f.structDecoderField

		if f.goType.Kind() == reflect.Pointer || f.flags.Have(UnionType) {
			dec.clears = append(dec.clears, i)
		} else if f.goType.Kind() == reflect.Struct && !f.flags.Have(ValueType) && reflect.ValueOf(f.decode).Pointer() == structDecodePC {
			if plans == nil {
				plans = make(map[reflect.Type]clearPlan)
			}
			if plan := clearPlanOf(f.goType, seen, plans); !plan.empty() {
				direct := embedding < 0
				if direct {
					var offset uintptr
					cur := t
					for _, idx := range f.index {
						sf := cur.Field(idx)
						offset += sf.Offset
						cur = sf.Type
					}
					plan = plan.shift(offset)
				}
				dec.nested = append(dec.nested, structDecoderNested{
					field:  i,
					direct: direct,
					plan:   plan,
				})
			}
		}
	}

	dec.required = make([]uint64, (len(dec.fields)+len(dec.embedded)+63)/64)
	for _, f := range fields {
		if f.flags.Have(Required) {
			i := int(f.id - minID)
			dec.required[i/64] |= 1 << (i % 64)
		}
	}

	return decode
}

// clearPlanOf builds a flat byte-offset plan for clearing pointer, union, and
// embedded-pointer descendants of an absent value-struct field. It stops at
// every pointer indirection (so recursive types terminate without following
// pointers) and skips Value types and caller-supplied DecodeFuncCache entries.
func clearPlanOf(t reflect.Type, seen DecodeFuncCache, plans map[reflect.Type]clearPlan) clearPlan {
	if plan, ok := plans[t]; ok {
		return plan
	}

	var ptrs []ptrSpan
	var unions []unionClear

	forEachStructField(t, nil, func(f structField) {
		cur := t
		var offset uintptr
		for _, idx := range f.index {
			sf := cur.Field(idx)
			offset += sf.Offset
			cur = sf.Type
			if cur.Kind() == reflect.Pointer {
				ptrs = append(ptrs, ptrSpan{offset: offset, count: 1})
				return
			}
		}
		if isUnion(cur) {
			unions = append(unions, unionClear{offset: offset, typ: cur})
			return
		}
		if cur.Kind() != reflect.Struct || cur.Implements(valueType) {
			return
		}
		if df := seen[cur]; df == nil || reflect.ValueOf(df).Pointer() != structDecodePC {
			return
		}
		sub := clearPlanOf(cur, seen, plans)
		for _, span := range sub.ptrs {
			ptrs = append(ptrs, ptrSpan{offset: offset + span.offset, count: span.count})
		}
		for _, u := range sub.unions {
			unions = append(unions, unionClear{offset: offset + u.offset, typ: u.typ})
		}
	})

	plan := clearPlan{
		ptrs:   compactPtrSpans(ptrs),
		unions: compactUnionClears(unions),
	}
	plans[t] = plan
	return plan
}

func compactPtrSpans(spans []ptrSpan) []ptrSpan {
	if len(spans) <= 1 {
		return spans
	}
	slices.SortFunc(spans, func(a, b ptrSpan) int {
		return cmp.Compare(a.offset, b.offset)
	})
	out := spans[:1]
	for _, s := range spans[1:] {
		last := &out[len(out)-1]
		lastEnd := last.offset + last.count*ptrSize
		sEnd := s.offset + s.count*ptrSize
		if s.offset <= lastEnd {
			if sEnd > lastEnd {
				last.count = (sEnd - last.offset) / ptrSize
			}
			continue
		}
		out = append(out, s)
	}
	return out
}

func compactUnionClears(unions []unionClear) []unionClear {
	if len(unions) <= 1 {
		return unions
	}
	slices.SortFunc(unions, func(a, b unionClear) int {
		return cmp.Compare(a.offset, b.offset)
	})
	return slices.CompactFunc(unions, func(a, b unionClear) bool {
		return a.offset == b.offset
	})
}

func decodeFuncStructFieldOf(f structField, seen DecodeFuncCache) DecodeFunc {
	if f.flags.Have(Enum) {
		switch f.typ.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return decodeInt32
		}
	}
	return DecodeFuncOf(f.typ, seen)
}

func decodeFuncPtrOf(t reflect.Type, seen DecodeFuncCache) DecodeFunc {
	elem := t.Elem()
	decode := DecodeFuncOf(t.Elem(), seen)
	return func(r Reader, v reflect.Value, f Flags) error {
		if v.IsNil() {
			v.Set(reflect.New(elem))
		} else {
			// Reuse the allocation but not the contents: optional fields
			// of the pointed-to value that are absent from the input must
			// not survive from a previous decode.
			v.Elem().SetZero()
		}
		return decode(r, v.Elem(), f)
	}
}

func readBinary(r Reader, f func(io.Reader) error) error {
	n, err := r.ReadLength()
	if err != nil {
		return err
	}
	if rem := remainingOf(r); rem >= 0 && n > rem {
		return io.ErrUnexpectedEOF
	}
	return dontExpectEOF(f(io.LimitReader(r.Reader(), int64(n))))
}

func skip(r Reader, t Type) error {
	var err error
	switch t {
	case TRUE, FALSE:
		// When CoalesceBoolFields is advertised, boolean field values are encoded in the field
		// type (TRUE/FALSE) with no additional data bytes. ReadBool() would
		// consume a byte that belongs to the next field, misaligning the reader.
		// So, only read a byte for protocols that don't coalesce bool fields.
		// Related test file: binary_min_val_exact.parquet
		if r.Protocol().Features()&CoalesceBoolFields == 0 {
			_, err = r.ReadBool()
		}
	case I8:
		_, err = r.ReadInt8()
	case I16:
		_, err = r.ReadInt16()
	case I32:
		_, err = r.ReadInt32()
	case I64:
		_, err = r.ReadInt64()
	case DOUBLE:
		_, err = r.ReadFloat64()
	case BINARY:
		err = skipBinary(r)
	case LIST:
		err = skipList(r)
	case SET:
		err = skipSet(r)
	case MAP:
		err = skipMap(r)
	case STRUCT:
		err = skipStruct(r)
	case UUID:
		// UUID is 16 bytes (fixed size) in compact protocol. ReadFloat64 is
		// used because it reads exactly 8 raw bytes in compact encoding,
		// unlike ReadInt64 which reads a variable-length zigzag varint.
		_, err = r.ReadFloat64()
		if err == nil {
			_, err = r.ReadFloat64()
		}
	default:
		return fmt.Errorf("skipping unsupported thrift type %d", t)
	}
	return err
}

func skipBinary(r Reader) error {
	n, err := r.ReadLength()
	if err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	if rem := remainingOf(r); rem >= 0 && n > rem {
		return io.ErrUnexpectedEOF
	}
	_, err = discard(r, int(n))
	return dontExpectEOF(err)
}

type discarder interface{ Discard(int) (int, error) }

// discard advances r past n bytes. The bytes-backed readers implement
// Discard themselves; their Reader() method returns a throwaway view that
// does not advance the read offset, so discarding through it would silently
// desynchronize the stream. Streaming readers discard through the
// underlying io.Reader when it supports it (*bufio.Reader does).
func discard(r Reader, n int) (int, error) {
	if d, ok := r.(discarder); ok {
		return d.Discard(n)
	}
	return discardUnderlying(r, n)
}

func discardUnderlying(r Reader, n int) (int, error) {
	if d, ok := r.Reader().(discarder); ok {
		return d.Discard(n)
	}
	c, err := io.CopyN(io.Discard, r.Reader(), int64(n))
	return int(c), err
}

func skipList(r Reader) error {
	l, err := r.ReadList()
	if err != nil {
		return err
	}
	return skipListItems(r, l)
}

func skipSet(r Reader) error {
	s, err := r.ReadSet()
	if err != nil {
		return err
	}
	return skipSetItems(r, s)
}

func skipMap(r Reader) error {
	m, err := r.ReadMap()
	if err != nil {
		return err
	}
	return skipMapItems(r, m)
}

// skipItem consumes one container element of the given type. Unlike bool
// fields, whose value compact-protocol encoders coalesce into the field
// type, bool container elements always occupy one byte.
func skipItem(r Reader, t Type) error {
	switch t {
	case TRUE, FALSE:
		_, err := r.ReadBool()
		return err
	default:
		return skip(r, t)
	}
}

// skipListItems, skipSetItems, and skipMapItems consume the elements of a
// container whose header has already been read. They are used both by the
// skip functions above and by the decoders when the elements cannot be
// decoded into the target type: the payload must still be consumed, or the
// reader would desynchronize from the stream.

func skipListItems(r Reader, l List) error {
	if err := checkCount(r, "list size", int(l.Size), 1); err != nil {
		return err
	}
	for i := range int(l.Size) {
		if err := skipItem(r, l.Type); err != nil {
			return with(dontExpectEOF(err), &decodeErrorList{cause: l, index: i})
		}
	}
	return nil
}

func skipSetItems(r Reader, s Set) error {
	if err := checkCount(r, "set size", int(s.Size), 1); err != nil {
		return err
	}
	for i := range int(s.Size) {
		if err := skipItem(r, s.Type); err != nil {
			return with(dontExpectEOF(err), &decodeErrorSet{cause: s, index: i})
		}
	}
	return nil
}

func skipMapItems(r Reader, m Map) error {
	if err := checkCount(r, "map size", int(m.Size), 2); err != nil {
		return err
	}
	for i := range int(m.Size) {
		if err := skipItem(r, m.Key); err != nil {
			return with(dontExpectEOF(err), &decodeErrorMap{cause: m, index: i})
		}
		if err := skipItem(r, m.Value); err != nil {
			return with(dontExpectEOF(err), &decodeErrorMap{cause: m, index: i})
		}
	}
	return nil
}

func skipStruct(r Reader) error {
	lastFieldID := int16(0)
	numFields := 0

	for {
		f, err := r.ReadField()
		if err != nil {
			if numFields > 0 {
				err = dontExpectEOF(err)
			}
			return err
		}

		if f.Type == STOP {
			return nil
		}

		if f.Delta {
			f.ID += lastFieldID
			f.Delta = false
		}

		if err := skip(r, f.Type); err != nil {
			return with(dontExpectEOF(err), &decodeErrorField{cause: f})
		}

		lastFieldID = f.ID
		numFields++
	}
}
