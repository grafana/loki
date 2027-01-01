package parquet

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"math/big"
	"math/bits"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/google/uuid"
	"github.com/parquet-go/jsonlite"
	"github.com/parquet-go/parquet-go/deprecated"
	"github.com/parquet-go/parquet-go/format"
	"github.com/parquet-go/parquet-go/internal/memory"
	"github.com/parquet-go/parquet-go/sparse"
	"github.com/twpayne/go-geom"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// isNullValue determines if a reflect.Value represents a null value for parquet encoding.
// This handles various types that can represent null including:
// - Invalid reflect values
// - Nil pointers/interfaces/slices/maps
// - Interfaces holding a nil pointer
// - json.RawMessage containing "null"
// - *jsonlite.Value with Kind == jsonlite.Null
// - *structpb.Value with NullValue kind
// - Zero values for value types (bool, int, float, string, struct, etc.)
func isNullValue(value reflect.Value) bool {
	switch value.Kind() {
	case reflect.Invalid:
		return true

	case reflect.Pointer:
		if value.IsNil() {
			return true
		}
		if value.Kind() == reflect.Interface {
			if e := value.Elem(); e.Kind() == reflect.Pointer && e.IsNil() {
				return true
			}
		}
		switch v := value.Interface().(type) {
		case *jsonlite.Value:
			return v.Kind() == jsonlite.Null
		case *structpb.Value:
			_, isNull := v.GetKind().(*structpb.Value_NullValue)
			return isNull
		}
		return false

	case reflect.Interface:
		if value.IsNil() {
			return true
		}
		// A typed nil pointer is null. This has to happen before the type
		// switch: (*jsonlite.Value)(nil) matches that case and Kind panics.
		elem := value.Elem()
		if elem.Kind() == reflect.Pointer && elem.IsNil() {
			return true
		}
		switch v := value.Interface().(type) {
		case *jsonlite.Value:
			return v.Kind() == jsonlite.Null
		case *structpb.Value:
			_, isNull := v.GetKind().(*structpb.Value_NullValue)
			return isNull
		}
		// map[string]any stores a nil slice as a non-nil interface. The slice
		// itself is still null. json.RawMessage is a slice too: nil and the
		// text "null" are null, same as a RawMessage field.
		switch elem.Kind() {
		case reflect.Map, reflect.Pointer:
			return elem.IsNil()
		case reflect.Slice:
			if elem.Type() == reflect.TypeFor[json.RawMessage]() {
				return isNullValue(elem)
			}
			return elem.IsNil()
		case reflect.Interface:
			return isNullValue(elem)
		default:
			return false
		}

	case reflect.Slice:
		if value.IsNil() {
			return true
		}
		if value.Type() == reflect.TypeFor[json.RawMessage]() {
			return string(value.Bytes()) == "null"
		}
		return false

	case reflect.Map:
		return value.IsNil()

	default:
		return value.IsZero()
	}
}

type anymap interface {
	entries() (keys, values sparse.Array)
}

type fieldWriter struct {
	fieldName  string
	writeValue writeValueFunc
}

type gomap[K cmp.Ordered] struct {
	keys []K
	vals reflect.Value // slice
	swap func(int, int)
	size uintptr
}

func (m *gomap[K]) Len() int { return len(m.keys) }

func (m *gomap[K]) Less(i, j int) bool { return cmp.Compare(m.keys[i], m.keys[j]) < 0 }

func (m *gomap[K]) Swap(i, j int) {
	m.keys[i], m.keys[j] = m.keys[j], m.keys[i]
	m.swap(i, j)
}

func (m *gomap[K]) entries() (keys, values sparse.Array) {
	return makeArrayFromSlice(m.keys), makeArray(m.vals.UnsafePointer(), m.Len(), m.size)
}

type reflectMap struct {
	keys    reflect.Value // slice
	vals    reflect.Value // slice
	numKeys int
	keySize uintptr
	valSize uintptr
}

func (m *reflectMap) entries() (keys, values sparse.Array) {
	return makeArray(m.keys.UnsafePointer(), m.numKeys, m.keySize), makeArray(m.vals.UnsafePointer(), m.numKeys, m.valSize)
}

func makeMapFuncOf(mapType reflect.Type) func(reflect.Value) anymap {
	switch mapType.Key().Kind() {
	case reflect.Int:
		return makeMapFunc[int](mapType)
	case reflect.Int8:
		return makeMapFunc[int8](mapType)
	case reflect.Int16:
		return makeMapFunc[int16](mapType)
	case reflect.Int32:
		return makeMapFunc[int32](mapType)
	case reflect.Int64:
		return makeMapFunc[int64](mapType)
	case reflect.Uint:
		return makeMapFunc[uint](mapType)
	case reflect.Uint8:
		return makeMapFunc[uint8](mapType)
	case reflect.Uint16:
		return makeMapFunc[uint16](mapType)
	case reflect.Uint32:
		return makeMapFunc[uint32](mapType)
	case reflect.Uint64:
		return makeMapFunc[uint64](mapType)
	case reflect.Uintptr:
		return makeMapFunc[uintptr](mapType)
	case reflect.Float32:
		return makeMapFunc[float32](mapType)
	case reflect.Float64:
		return makeMapFunc[float64](mapType)
	case reflect.String:
		return makeMapFunc[string](mapType)
	}

	keyType := mapType.Key()
	valType := mapType.Elem()

	mapBuffer := &reflectMap{
		keySize: keyType.Size(),
		valSize: valType.Size(),
	}

	keySliceType := reflect.SliceOf(keyType)
	valSliceType := reflect.SliceOf(valType)
	return func(mapValue reflect.Value) anymap {
		length := mapValue.Len()

		if !mapBuffer.keys.IsValid() || mapBuffer.keys.Len() < length {
			capacity := 1 << bits.Len(uint(length))
			mapBuffer.keys = reflect.MakeSlice(keySliceType, capacity, capacity)
			mapBuffer.vals = reflect.MakeSlice(valSliceType, capacity, capacity)
		}

		mapBuffer.numKeys = length
		for i, mapIter := 0, mapValue.MapRange(); mapIter.Next(); i++ {
			mapBuffer.keys.Index(i).SetIterKey(mapIter)
			mapBuffer.vals.Index(i).SetIterValue(mapIter)
		}

		return mapBuffer
	}
}

func makeMapFunc[K cmp.Ordered](mapType reflect.Type) func(reflect.Value) anymap {
	keyType := mapType.Key()
	valType := mapType.Elem()
	valSliceType := reflect.SliceOf(valType)
	mapBuffer := &gomap[K]{size: valType.Size()}
	return func(mapValue reflect.Value) anymap {
		length := mapValue.Len()

		if cap(mapBuffer.keys) < length {
			capacity := 1 << bits.Len(uint(length))
			mapBuffer.keys = make([]K, capacity)
			mapBuffer.vals = reflect.MakeSlice(valSliceType, capacity, capacity)
			mapBuffer.swap = reflect.Swapper(mapBuffer.vals.Interface())
		}

		mapBuffer.keys = mapBuffer.keys[:length]
		for i, mapIter := 0, mapValue.MapRange(); mapIter.Next(); i++ {
			reflect.NewAt(keyType, unsafe.Pointer(&mapBuffer.keys[i])).Elem().SetIterKey(mapIter)
			mapBuffer.vals.Index(i).SetIterValue(mapIter)
		}

		sort.Sort(mapBuffer)
		return mapBuffer
	}
}

// writeValueFunc is a function that writes a single reflect.Value to a set of
// column buffers.
// Panics if the value cannot be written (similar to reflect package behavior).
type writeValueFunc func([]ColumnBuffer, columnLevels, reflect.Value)

// timeOfDayNanos returns the nanoseconds since midnight for the given time.
func timeOfDayNanos(t time.Time) int64 {
	m := nearestMidnightLessThan(t)
	return t.Sub(m).Nanoseconds()
}

func writeTime(col ColumnBuffer, levels columnLevels, t time.Time, node Node) {
	typ := node.Type()

	if logicalType := typ.LogicalType(); logicalType != nil {
		switch lt := logicalType.Value.(type) {
		case *format.TimestampType:
			// TIMESTAMP logical type -> write to int64
			unit := lt.Unit
			var val int64
			switch unit.Value.(type) {
			case *format.MilliSeconds:
				val = t.UnixMilli()
			case *format.MicroSeconds:
				val = t.UnixMicro()
			default:
				val = t.UnixNano()
			}
			col.writeInt64(levels, val)
			return

		case *format.DateType:
			// DATE logical type -> write to int32
			col.writeInt32(levels, int32(daysSinceUnixEpoch(t)))
			return

		case *format.TimeType:
			// TIME logical type -> write time of day
			unit := lt.Unit
			nanos := timeOfDayNanos(t)
			switch unit.Value.(type) {
			case *format.MilliSeconds:
				col.writeInt32(levels, int32(nanos/1e6))
			case *format.MicroSeconds:
				col.writeInt64(levels, nanos/1e3)
			default:
				col.writeInt64(levels, nanos)
			}
			return
		}
	}

	// No time logical type - use physical type
	switch typ.Kind() {
	case Int32:
		// int32 without logical type -> days since epoch
		col.writeInt32(levels, int32(daysSinceUnixEpoch(t)))
	case Int64:
		// int64 without logical type -> nanoseconds since epoch
		col.writeInt64(levels, t.UnixNano())
	case Float:
		// float -> fractional seconds since epoch
		col.writeFloat(levels, float32(float64(t.UnixNano())/1e9))
	case Double:
		// double -> fractional seconds since epoch
		col.writeDouble(levels, float64(t.UnixNano())/1e9)
	case ByteArray:
		// byte array -> RFC3339Nano
		s := t.Format(time.RFC3339Nano)
		col.writeByteArray(levels, unsafe.Slice(unsafe.StringData(s), len(s)))
	default:
		panic(fmt.Sprintf("cannot write time.Time to column with physical type %v", typ))
	}
}

func writeDuration(col ColumnBuffer, levels columnLevels, d time.Duration, node Node) {
	typ := node.Type()

	if lt, ok := logicalTypeOf[*format.TimeType](typ.LogicalType()); ok {
		// TIME logical type
		unit := lt.Unit
		switch unit.Value.(type) {
		case *format.MilliSeconds:
			col.writeInt32(levels, int32(d.Milliseconds()))
		case *format.MicroSeconds:
			col.writeInt64(levels, d.Microseconds())
		default:
			col.writeInt64(levels, d.Nanoseconds())
		}
		return
	}

	// No TIME logical type - use physical type
	switch typ.Kind() {
	case Int32:
		panic("cannot write time.Duration to int32 column without TIME logical type")
	case Int64:
		// int64 -> nanoseconds
		col.writeInt64(levels, d.Nanoseconds())
	case Float:
		// float -> seconds
		col.writeFloat(levels, float32(d.Seconds()))
	case Double:
		// double -> seconds
		col.writeDouble(levels, d.Seconds())
	case ByteArray:
		// byte array -> String()
		s := d.String()
		col.writeByteArray(levels, unsafe.Slice(unsafe.StringData(s), len(s)))
	default:
		panic(fmt.Sprintf("cannot write time.Duration to column with physical type %v", typ))
	}
}

// writeValueFuncOf constructs a function that writes reflect.Values to column buffers.
// It follows the deconstructFuncOf pattern, recursively building functions for the schema tree.
// Returns (nextColumnIndex, writeFunc).
func writeValueFuncOf(columnIndex uint16, node Node) (uint16, writeValueFunc) {
	switch {
	case node.Optional():
		return writeValueFuncOfOptional(columnIndex, node)
	case node.Repeated():
		return writeValueFuncOfRepeated(columnIndex, Required(node))
	case isList(node):
		return writeValueFuncOfList(columnIndex, node)
	case isMap(node):
		return writeValueFuncOfMap(columnIndex, node)
	case isVariant(node):
		return writeValueFuncOfVariant(columnIndex, node)
	default:
		return writeValueFuncOfRequired(columnIndex, node)
	}
}

func writeValueFuncOfOptional(columnIndex uint16, node Node) (uint16, writeValueFunc) {
	nextColumnIndex, writeValue := writeValueFuncOf(columnIndex, Required(node))
	return nextColumnIndex, func(columns []ColumnBuffer, levels columnLevels, value reflect.Value) {
		if isNullValue(value) {
			// An invalid value makes every writer below write a null at this
			// level, which some of them do not do for the values isNullValue
			// accepts.
			writeValue(columns, levels, reflect.Value{})
		} else {
			levels.definitionLevel++
			writeValue(columns, levels, value)
		}
	}
}

func writeValueFuncOfRepeated(columnIndex uint16, node Node) (uint16, writeValueFunc) {
	nextColumnIndex, writeValue := writeValueFuncOf(columnIndex, node)
	return nextColumnIndex, func(columns []ColumnBuffer, levels columnLevels, value reflect.Value) {
	writeRepatedValue:
		if !value.IsValid() {
			writeValue(columns, levels, reflect.Value{})
			return
		}

		switch msg := value.Interface().(type) {
		case *jsonlite.Value:
			writeJSONToRepeated(columns, levels, msg, writeValue)
			return

		case json.RawMessage:
			val, err := jsonParse(msg)
			if err != nil {
				panic(fmt.Errorf("failed to parse JSON: %w", err))
			}
			writeJSONToRepeated(columns, levels, val, writeValue)
			return

		case *structpb.Struct:
			if msg == nil {
				writeValue(columns, levels, reflect.Value{})
				return
			}
			levels.repetitionDepth++
			levels.definitionLevel++
			writeValue(columns, levels, value)
			return

		case *structpb.ListValue:
			n := len(msg.GetValues())
			if n == 0 {
				writeValue(columns, levels, reflect.Value{})
				return
			}

			levels.repetitionDepth++
			levels.definitionLevel++

			for _, v := range msg.GetValues() {
				writeValue(columns, levels, structpbValueToReflectValue(v))
				levels.repetitionLevel = levels.repetitionDepth
			}
			return

		case protoreflect.List:
			n := msg.Len()
			if n == 0 {
				writeValue(columns, levels, reflect.Value{})
				return
			}

			levels.repetitionDepth++
			levels.definitionLevel++

			for i := range n {
				var e = msg.Get(i)
				var v reflect.Value
				if e.IsValid() {
					v = reflect.ValueOf(e.Interface())
				}
				writeValue(columns, levels, v)
				levels.repetitionLevel = levels.repetitionDepth
			}
			return
		}

		switch value.Kind() {
		case reflect.Interface, reflect.Pointer:
			if value.IsNil() {
				writeValue(columns, levels, reflect.Value{})
				return
			}
			value = value.Elem()
			goto writeRepatedValue

		case reflect.Slice, reflect.Array:
			n := value.Len()
			if n == 0 {
				writeValue(columns, levels, reflect.Value{})
				return
			}

			levels.repetitionDepth++
			levels.definitionLevel++

			for i := range n {
				writeValue(columns, levels, value.Index(i))
				levels.repetitionLevel = levels.repetitionDepth
			}

		default:
			levels.repetitionDepth++
			levels.definitionLevel++

			// If this is a repeated group with a single field, and the value is a scalar,
			// wrap the scalar into a struct with that field name.
			if !node.Leaf() && value.IsValid() && value.Kind() != reflect.Struct && value.Kind() != reflect.Map {
				fields := Required(node).Fields()
				if len(fields) == 1 {
					field := fields[0]
					fieldType := field.GoType()
					fieldName := field.Name()

					if value.Type().AssignableTo(fieldType) || value.Type().ConvertibleTo(fieldType) {
						structType := reflect.StructOf([]reflect.StructField{
							{Name: fieldName, Type: fieldType},
						})
						wrappedValue := reflect.New(structType).Elem()

						if value.Type().AssignableTo(fieldType) {
							wrappedValue.Field(0).Set(value)
						} else {
							wrappedValue.Field(0).Set(value.Convert(fieldType))
						}

						value = wrappedValue
					}
				}
			}

			writeValue(columns, levels, value)
		}
	}
}

func writeValueFuncOfRequired(columnIndex uint16, node Node) (uint16, writeValueFunc) {
	switch {
	case node.Leaf():
		return writeValueFuncOfLeaf(columnIndex, node)
	default:
		return writeValueFuncOfGroup(columnIndex, node)
	}
}

func writeValueFuncOfList(columnIndex uint16, node Node) (uint16, writeValueFunc) {
	elem := listElementOf(node)
	// Preserve optionality of list elements when writing via reflection paths.
	var next uint16
	var writeValue writeValueFunc
	if elem.Optional() {
		next, writeValue = writeValueFuncOfRepeated(columnIndex, elem)
	} else {
		next, writeValue = writeValueFuncOf(columnIndex, Repeated(elem))
	}
	_, writeGroup := writeValueFuncOfGroup(columnIndex, node)
	return next, func(columns []ColumnBuffer, levels columnLevels, value reflect.Value) {
		// Same shapes as deconstruct: a schema LIST is a struct, and a slice
		// is the untyped list.
		if listValueIsStruct(value) {
			writeGroup(columns, levels, value)
			return
		}
		writeValue(columns, levels, value)
	}
}

func writeValueFuncOfMap(columnIndex uint16, node Node) (uint16, writeValueFunc) {
	keyValue, keyOnly := mapKeyValueOf(node)
	if keyOnly {
		return writeValueFuncOfRepeated(columnIndex, fieldByName(keyValue, "key"))
	}
	keyValueType := keyValue.GoType()
	keyValueElem := keyValueType.Elem()
	// Same node as deconstruct. schemaOf drops DATE and TIMESTAMP, so a
	// time.Time map value is written as Unix nanoseconds.
	nextColumnIndex, writeValue := writeValueFuncOf(columnIndex, mapEntryNode(keyValue))
	zeroKeyValue := reflect.Zero(keyValueElem)

	return nextColumnIndex, func(columns []ColumnBuffer, levels columnLevels, mapValue reflect.Value) {
		// A map stored in an interface, or a pointer to a map stored there,
		// has no Len until it is unwrapped. json.RawMessage is handled below.
		mapValue = unwrapMapValue(mapValue)
		if !mapValue.IsValid() {
			writeValue(columns, levels, zeroKeyValue)
			return
		}

		switch m := mapValue.Interface().(type) {
		case json.RawMessage:
			val, err := jsonParse(m)
			if err != nil {
				panic(fmt.Errorf("failed to parse JSON: %w", err))
			}
			writeJSONToMap(columns, levels, val, writeValue, zeroKeyValue, &jsonMapScratchPool)
			return
		case *jsonlite.Value:
			writeJSONToMap(columns, levels, m, writeValue, zeroKeyValue, &jsonMapScratchPool)
			return
		case protoreflect.Map:
			if m == nil {
				writeValue(columns, levels, zeroKeyValue)
				return
			}
			n := m.Len()
			if n == 0 {
				writeValue(columns, levels, zeroKeyValue)
				return
			}

			levels.repetitionDepth++
			levels.definitionLevel++

			// Determine the key-value struct type once, using the first
			// element to discover the actual key/value Go types.
			var kvType reflect.Type
			for mapKey, mapVal := range m.Range {
				kvType = makeKeyValueType(keyValueElem, reflect.TypeOf(mapKey.Interface()), reflect.TypeOf(mapVal.Interface()), false)
				break
			}
			if kvType == nil {
				kvType = keyValueElem
			}

			elem := reflect.New(kvType).Elem()
			k := elem.Field(0)
			v := elem.Field(1)

			for mapKey, mapVal := range m.Range {
				k.Set(reflect.ValueOf(mapKey.Interface()).Convert(k.Type()))
				v.Set(reflect.ValueOf(mapVal.Interface()).Convert(v.Type()))
				writeValue(columns, levels, elem)
				levels.repetitionLevel = levels.repetitionDepth
			}
			return
		}

		if mapValue.Kind() != reflect.Map {
			panic(fmt.Sprintf("cannot write value of type %s to map column", mapValue.Type()))
		}
		if mapValue.IsNil() || mapValue.Len() == 0 {
			writeValue(columns, levels, zeroKeyValue)
			return
		}

		levels.repetitionDepth++
		levels.definitionLevel++

		mapType := mapValue.Type()
		mapKey := reflect.New(mapType.Key()).Elem()
		mapElem := reflect.New(mapType.Elem()).Elem()

		elem := reflect.New(makeKeyValueType(keyValueElem, mapType.Key(), mapType.Elem(), false)).Elem()
		k := elem.Field(0)
		v := elem.Field(1)

		for it := mapValue.MapRange(); it.Next(); {
			mapKey.SetIterKey(it)
			mapElem.SetIterValue(it)
			// Interface and pointer entries are stored in map[string]any.
			// Convert does not unwrap them.
			k.Set(mapValueForDeconstruct(mapKey, k.Type()))
			v.Set(mapValueForDeconstruct(mapElem, v.Type()))
			writeValue(columns, levels, elem)
			levels.repetitionLevel = levels.repetitionDepth
		}
	}
}

// unwrapMapValue exposes the map or JSON value stored in an interface or
// pointer. A nil interface or pointer is invalid. *jsonlite.Value and
// protoreflect.Map stay as they are: a proto map is a pointer, and
// dereferencing it drops the interface the writer type-switches on.
func unwrapMapValue(value reflect.Value) reflect.Value {
	for value.IsValid() {
		if value.CanInterface() {
			if _, ok := reflect.TypeAssert[*jsonlite.Value](value); ok {
				return value
			}
			if _, ok := reflect.TypeAssert[json.RawMessage](value); ok {
				return value
			}
			// A proto map is *impl.mapReflect. Dereferencing it drops the
			// interface the writer type-switches on.
			if _, ok := reflect.TypeAssert[protoreflect.Map](value); ok {
				return value
			}
		}
		switch value.Kind() {
		case reflect.Interface, reflect.Pointer:
			if value.IsNil() {
				return reflect.Value{}
			}
			value = value.Elem()
		default:
			return value
		}
	}
	return value
}

var structFieldsCache atomic.Value // map[reflect.Type]map[string][]int

// writeAdaptedSingleField writes value as the only field of a group when the
// value is that field rather than the group struct. This is how a Go slice is
// stored in List(Repeated(T)).
func writeAdaptedSingleField(columns []ColumnBuffer, levels columnLevels, fields []Field, writers []fieldWriter, value reflect.Value) bool {
	if len(fields) != 1 || len(writers) != 1 || !value.IsValid() {
		return false
	}
	adapted, ok := adaptSingleFieldValue(fields[0].GoType(), value)
	if !ok {
		return false
	}
	writers[0].writeValue(columns, levels, adapted)
	return true
}

func writeValueFuncOfGroup(columnIndex uint16, node Node) (uint16, writeValueFunc) {
	fields := node.Fields()
	writers := make([]fieldWriter, len(fields))
	for i, field := range fields {
		writers[i].fieldName = field.Name()
		columnIndex, writers[i].writeValue = writeValueFuncOf(columnIndex, field)
	}

	return columnIndex, func(columns []ColumnBuffer, levels columnLevels, value reflect.Value) {
	writeGroupValue:
		if !value.IsValid() {
			for i := range writers {
				w := &writers[i]
				w.writeValue(columns, levels, reflect.Value{})
			}
			return
		}

		switch t := value.Type(); t.Kind() {
		case reflect.Map:
			switch {
			case t.ConvertibleTo(reflect.TypeFor[map[string]string]()):
				m := value.Convert(reflect.TypeFor[map[string]string]()).Interface().(map[string]string)
				v := new(string)
				for i := range writers {
					w := &writers[i]
					*v = m[w.fieldName]
					w.writeValue(columns, levels, reflect.ValueOf(v).Elem())
				}

			case t.ConvertibleTo(reflect.TypeFor[map[string]any]()):
				m := value.Convert(reflect.TypeFor[map[string]any]()).Interface().(map[string]any)
				for i := range writers {
					w := &writers[i]
					v := m[w.fieldName]
					w.writeValue(columns, levels, reflect.ValueOf(v))
				}

			default:
				for i := range writers {
					w := &writers[i]
					fieldName := reflect.ValueOf(&w.fieldName).Elem()
					fieldValue := value.MapIndex(fieldName)
					w.writeValue(columns, levels, fieldValue)
				}
			}

		case reflect.Struct:
			cachedFields, _ := structFieldsCache.Load().(map[reflect.Type]map[string][]int)
			structFields, ok := cachedFields[t]
			if !ok {
				visibleStructFields := reflect.VisibleFields(t)
				cachedFieldsBefore := cachedFields
				structFields = make(map[string][]int, len(visibleStructFields))
				cachedFields = make(map[reflect.Type]map[string][]int, len(cachedFieldsBefore)+1)
				cachedFields[t] = structFields
				maps.Copy(cachedFields, cachedFieldsBefore)

				for _, visibleStructField := range visibleStructFields {
					name := visibleStructField.Name
					if tag, ok := visibleStructField.Tag.Lookup("parquet"); ok {
						if tagName, _, _ := strings.Cut(tag, ","); tagName != "" {
							name = tagName
						}
					}
					structFields[name] = visibleStructField.Index
				}

				structFieldsCache.Store(cachedFields)
			}

			for i := range writers {
				w := &writers[i]
				fieldValue := reflect.Value{}
				fieldIndex, ok := structFields[w.fieldName]
				if ok {
					if len(fieldIndex) == 1 {
						fieldValue = value.Field(fieldIndex[0])
					} else {
						fieldValue, _ = value.FieldByIndexErr(fieldIndex)
					}
				}
				w.writeValue(columns, levels, fieldValue)
			}

		case reflect.Pointer, reflect.Interface:
			if value.IsNil() {
				value = reflect.Value{}
				goto writeGroupValue
			}

			switch msg := value.Interface().(type) {
			case *jsonlite.Value:
				writeJSONToGroup(columns, levels, msg, node, writers)
			case *structpb.Struct:
				var fields map[string]*structpb.Value
				if msg != nil {
					fields = msg.Fields
				}
				for i := range writers {
					w := &writers[i]
					v := structpbValueToReflectValue(fields[w.fieldName])
					w.writeValue(columns, levels, v)
				}
			case *anypb.Any:
				if writeProtoAnyToGroup(msg, columns, levels, writers, node, &value) {
					return
				}
				goto writeGroupValue
			case proto.Message:
				writeProtoMessageToGroup(msg, columns, levels, writers)
			default:
				value = value.Elem()
				goto writeGroupValue
			}

		case reflect.Slice:
			if t == reflect.TypeFor[json.RawMessage]() {
				val, err := jsonParse(value.Bytes())
				if err != nil {
					panic(fmt.Errorf("failed to parse JSON: %w", err))
				}
				writeJSONToGroup(columns, levels, val, node, writers)
				return
			}
			if writeAdaptedSingleField(columns, levels, fields, writers, value) {
				return
			}
			value = reflect.Value{}
			goto writeGroupValue

		default:
			if writeAdaptedSingleField(columns, levels, fields, writers, value) {
				return
			}
			value = reflect.Value{}
			goto writeGroupValue
		}
	}
}

func writeValueFuncOfLeaf(columnIndex uint16, node Node) (uint16, writeValueFunc) {
	if columnIndex > MaxColumnIndex {
		panic("row cannot be written because it has too many columns")
	}
	// Fixed-length byte arrays keep the four-byte representation: widening
	// the write itself would reject columns shorter than eight bytes.
	isFixedLenByteArray := node.Type().Kind() == FixedLenByteArray
	return columnIndex + 1, func(columns []ColumnBuffer, levels columnLevels, value reflect.Value) {
		col := columns[columnIndex]
	writeValue:
		switch value.Kind() {
		case reflect.Invalid:
			col.writeNull(levels)
			return

		case reflect.Pointer, reflect.Interface:
			if value.IsNil() {
				col.writeNull(levels)
				return
			}
			switch msg := value.Interface().(type) {
			case *jsonlite.Value:
				writeJSONToLeaf(col, levels, msg, node)
			case *json.Number:
				writeJSONNumber(col, levels, *msg, node)
			case *time.Time:
				writeTime(col, levels, *msg, node)
			case *time.Duration:
				writeDuration(col, levels, *msg, node)
			case *timestamppb.Timestamp:
				writeProtoTimestamp(col, levels, msg, node)
			case *durationpb.Duration:
				writeProtoDuration(col, levels, msg, node)
			case *wrapperspb.BoolValue:
				col.writeBoolean(levels, msg.GetValue())
			case *wrapperspb.Int32Value:
				col.writeInt32(levels, msg.GetValue())
			case *wrapperspb.Int64Value:
				col.writeInt64(levels, msg.GetValue())
			case *wrapperspb.UInt32Value:
				if isFixedLenByteArray {
					col.writeInt32(levels, int32(msg.GetValue()))
				} else {
					col.writeInt64(levels, int64(msg.GetValue()))
				}
			case *wrapperspb.UInt64Value:
				col.writeInt64(levels, int64(msg.GetValue()))
			case *wrapperspb.FloatValue:
				col.writeFloat(levels, msg.GetValue())
			case *wrapperspb.DoubleValue:
				col.writeDouble(levels, msg.GetValue())
			case *wrapperspb.StringValue:
				col.writeByteArray(levels, unsafeByteArrayFromString(msg.GetValue()))
			case *wrapperspb.BytesValue:
				col.writeByteArray(levels, msg.GetValue())
			case *structpb.Struct:
				writeProtoStruct(col, levels, msg, node)
			case *structpb.ListValue:
				writeProtoList(col, levels, msg, node)
			case *anypb.Any:
				writeProtoAny(col, levels, msg, node)
			case geom.T:
				writeGeometry(col, levels, msg, node)
			case *big.Float:
				writeBigFloat(col, levels, msg, node.Type())
			default:
				value = value.Elem()
				goto writeValue
			}
			return

		case reflect.Bool:
			col.writeBoolean(levels, value.Bool())
			return

		case reflect.Int8, reflect.Int16, reflect.Int32:
			col.writeInt32(levels, int32(value.Int()))
			return

		case reflect.Int:
			col.writeInt64(levels, value.Int())
			return

		case reflect.Int64:
			if value.Type() == reflect.TypeFor[time.Duration]() {
				writeDuration(col, levels, time.Duration(value.Int()), node)
			} else {
				col.writeInt64(levels, value.Int())
			}
			return

		case reflect.Uint8, reflect.Uint16:
			col.writeInt32(levels, int32(value.Uint()))
			return

		case reflect.Uint32:
			if isFixedLenByteArray {
				col.writeInt32(levels, int32(value.Uint()))
			} else {
				col.writeInt64(levels, int64(value.Uint()))
			}
			return

		case reflect.Uint, reflect.Uint64:
			col.writeInt64(levels, int64(value.Uint()))
			return

		case reflect.Float32:
			typ := node.Type()
			if decimal, ok := logicalTypeOf[*format.DecimalType](typ.LogicalType()); ok {
				decimalValue(col, levels, typ, value, decimal.Scale)
				return
			}
			col.writeFloat(levels, float32(value.Float()))
			return

		case reflect.Float64:
			typ := node.Type()
			if decimal, ok := logicalTypeOf[*format.DecimalType](typ.LogicalType()); ok {
				decimalValue(col, levels, typ, value, decimal.Scale)
				return
			}

			col.writeDouble(levels, value.Float())
			return

		case reflect.String:
			v := value.String()
			switch value.Type() {
			case reflect.TypeFor[json.Number]():
				writeJSONNumber(col, levels, json.Number(v), node)
			default:
				typ := node.Type()
				if logicalTypeIs[*format.UUIDType](typ.LogicalType()) {
					writeUUID(col, levels, v, typ)
					return
				}
				col.writeByteArray(levels, unsafeByteArrayFromString(v))
			}
			return

		case reflect.Slice:
			if t := value.Type(); t.Elem().Kind() == reflect.Uint8 {
				switch t {
				case reflect.TypeFor[json.RawMessage]():
					val, err := jsonParse(value.Bytes())
					if err != nil {
						panic(fmt.Errorf("failed to parse JSON: %w", err))
					}
					writeJSONToLeaf(col, levels, val, node)
				default:
					col.writeByteArray(levels, value.Bytes())
				}
				return
			}

		case reflect.Array:
			// reflect.Value.Bytes panics on unaddressable arrays; values
			// extracted from an interface or a map are never addressable,
			// so they must be copied to an addressable value first.
			if !value.CanAddr() {
				u := reflect.New(value.Type()).Elem()
				u.Set(value)
				value = u
			}
			col.writeByteArray(levels, value.Bytes())
			return

		case reflect.Struct:
			switch v := value.Interface().(type) {
			case time.Time:
				writeTime(col, levels, v, node)
				return
			case deprecated.Int96:
				col.writeInt96(levels, v)
				return
			case Interval:
				writeInterval(col, levels, v)
				return
			}
		}

		if node.Type().Kind() != ByteArray {
			panic(fmt.Sprintf("cannot write value of type %s to leaf column", value.Type()))
		}

		if node.Optional() && isNullValue(value) {
			col.writeNull(levels)
			return
		}

		b := memory.SliceBuffer[byte]{}
		w := memory.SliceWriter{Buffer: &b}
		defer b.Reset()

		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)

		if err := enc.Encode(value.Interface()); err != nil {
			panic(err)
		}

		data := b.Slice()
		col.writeByteArray(levels, data[:len(data)-1])
	}
}

func structpbValueToReflectValue(v *structpb.Value) reflect.Value {
	switch kind := v.GetKind().(type) {
	case nil:
		return reflect.Value{}
	case *structpb.Value_NullValue:
		return reflect.Value{}
	case *structpb.Value_NumberValue:
		return reflect.ValueOf(&kind.NumberValue)
	case *structpb.Value_StringValue:
		return reflect.ValueOf(&kind.StringValue)
	case *structpb.Value_BoolValue:
		return reflect.ValueOf(&kind.BoolValue)
	case *structpb.Value_StructValue:
		return reflect.ValueOf(kind.StructValue)
	case *structpb.Value_ListValue:
		return reflect.ValueOf(kind.ListValue)
	default:
		panic(fmt.Sprintf("unsupported structpb.Value kind: %T", kind))
	}
}

func unsafeByteArrayFromString(s string) []byte {
	return unsafe.Slice(unsafe.StringData(s), len(s))
}

func writeUUID(col ColumnBuffer, levels columnLevels, str string, typ Type) {
	if typ.Kind() != FixedLenByteArray || typ.Length() != 16 {
		panic(fmt.Errorf("cannot write UUID string to non-FIXED_LEN_BYTE_ARRAY(16) column: %q", str))
	}
	parsedUUID, err := uuid.Parse(str)
	if err != nil {
		panic(fmt.Errorf("cannot parse string %q as UUID: %w", str, err))
	}
	buf := memory.SliceBuffer[byte]{}
	buf.Grow(16)
	buf.Append(parsedUUID[:]...)
	col.writeByteArray(levels, buf.Slice())
	buf.Reset()
}

func writeInterval(col ColumnBuffer, levels columnLevels, iv Interval) {
	var buf [12]byte
	binary.LittleEndian.PutUint32(buf[0:4], iv.Months)
	binary.LittleEndian.PutUint32(buf[4:8], iv.Days)
	binary.LittleEndian.PutUint32(buf[8:12], iv.Milliseconds)
	col.writeByteArray(levels, buf[:])
}

func decimalValue(col ColumnBuffer, levels columnLevels, typ Type, value reflect.Value, scale int32) {
	f := value.Float()
	if typ.Kind() == FixedLenByteArray {
		// Fixed-length columns scale with big.Float so integers wider than
		// int64 keep their low digits. The int64 conversion below is unused
		// on this path.
		if math.IsNaN(f) || math.IsInf(f, 0) {
			// SetFloat64 panics on NaN, and Float.Int returns nil for
			// infinities. The int32, int64, and byte-array paths store
			// floatToDecimalInt64 instead, which is MinInt64 for every
			// non-finite input where that conversion yields the indefinite
			// integer.
			writeFixedWidthInt64(col, levels, typ.Length(), floatToDecimalInt64(f, scale))
			return
		}
		s := borrowDecimalFloatScratch()
		defer decimalFloatScratchPool.Put(s)
		// A fresh Float has precision 0, and SetFloat64 then selects 53.
		// Clear a reused scratch so it takes that same path.
		s.input.SetPrec(0)
		s.input.SetFloat64(f)
		encodeBigFloat(col, levels, &s.input, typ, s)
		return
	}
	val := floatToDecimalInt64(f, scale)
	switch typ.Kind() {
	case Int32:
		col.writeInt32(levels, int32(val))
	case Int64:
		col.writeInt64(levels, val)
	case ByteArray:
		col.writeByteArray(levels, numberToByteArray(val))
	}
}

func floatToDecimalInt64(f float64, scale int32) int64 {
	return int64(math.Round(f * math.Pow10(int(scale))))
}

func numberToByteArray(data any) []byte {
	var buf bytes.Buffer
	err := binary.Write(&buf, binary.BigEndian, data)
	if err != nil {
		panic(err)
	}
	return buf.Bytes()
}

type decimalFloatScratch struct {
	input    big.Float
	scale    big.Float
	scaled   big.Float
	half     big.Float
	ten      big.Int
	exp      big.Int
	pow      big.Int
	unscaled big.Int
	raw      []byte
	fixed    []byte
}

var decimalFloatScratchPool sync.Pool

func borrowDecimalFloatScratch() *decimalFloatScratch {
	if v := decimalFloatScratchPool.Get(); v != nil {
		return v.(*decimalFloatScratch)
	}
	return &decimalFloatScratch{}
}

func writeBigFloat(col ColumnBuffer, levels columnLevels, f *big.Float, typ Type) {
	if typ.Kind() == FixedLenByteArray && f.IsInf() {
		sign := 1
		if f.Sign() < 0 {
			sign = -1
		}
		// Same integer the float64 path stores for an infinity of this sign.
		writeFixedWidthInt64(col, levels, typ.Length(), int64(math.Inf(sign)))
		return
	}
	s := borrowDecimalFloatScratch()
	defer decimalFloatScratchPool.Put(s)
	encodeBigFloat(col, levels, f, typ, s)
}

func encodeBigFloat(col ColumnBuffer, levels columnLevels, f *big.Float, typ Type, s *decimalFloatScratch) {
	decimal, ok := logicalTypeOf[*format.DecimalType](typ.LogicalType())
	if !ok {
		panic("writeBigFloat requires a decimal logical type")
	}

	scale := int(decimal.Scale)
	// Compute minimum precision needed: decimal precision * log2(10) ≈ precision * 3.32
	// We use precision * 4 + 64 for safety margin
	minPrec := uint(decimal.Precision)*4 + 64
	prec := max(f.Prec(), minPrec)
	s.ten.SetInt64(10)
	s.exp.SetInt64(int64(scale))
	s.pow.Exp(&s.ten, &s.exp, nil)
	s.scale.SetPrec(prec)
	s.scale.SetInt(&s.pow)
	s.scaled.SetPrec(prec).SetMode(big.ToNearestEven)
	kind := typ.Kind()
	if kind == Int32 || kind == Int64 {
		// Scaling must not move a magnitude below a half-integer up to the tie.
		s.scaled.SetMode(big.ToZero)
	}
	s.scaled.Mul(f, &s.scale)
	switch kind {
	case Int32, Int64:
		if s.scaled.IsInf() {
			panic("writeBigFloat: non-finite decimal value")
		}
		value := int64(0)
		if exp := s.scaled.MantExp(nil); exp > 0 {
			// Round to an integer without increasing the working precision.
			s.scaled.SetMode(big.ToNearestAway).SetPrec(min(prec, uint(exp)))
			value, _ = s.scaled.Int64()
		} else if exp == 0 {
			value = int64(s.scaled.Sign())
		}
		if !decimal64FitsPrecision(value, decimal.Precision) {
			panic("writeBigFloat: decimal value exceeds precision")
		}
		col.writeInt64(levels, value)
		return
	}
	// Round to nearest integer (add 0.5 and truncate for positive, subtract 0.5 for negative)
	s.half.SetPrec(prec)
	s.half.SetFloat64(0.5)
	if s.scaled.Sign() >= 0 {
		s.scaled.Add(&s.scaled, &s.half)
	} else {
		s.scaled.Sub(&s.scaled, &s.half)
	}
	unscaled, _ := s.scaled.Int(&s.unscaled)
	if unscaled == nil {
		if typ.Kind() == FixedLenByteArray {
			sign := 1
			if s.scaled.Sign() < 0 {
				sign = -1
			}
			writeFixedWidthInt64(col, levels, typ.Length(), int64(math.Inf(sign)))
			return
		}
		panic("writeBigFloat: non-finite decimal value")
	}

	b := bigIntToByteArray(s.raw, unscaled)
	s.raw = b
	if typ.Kind() == FixedLenByteArray {
		out := padToFixedLen(s.fixed, b, typ.Length(), unscaled.Sign() < 0)
		if len(b) != typ.Length() {
			s.fixed = out
		}
		b = out
	}
	col.writeByteArray(levels, b)
}

// writeFixedWidthInt64 stores value as big-endian two's complement of exactly
// width bytes. Wider columns are sign-extended. Narrower columns keep the low
// bytes, matching int32(value) when width is 4.
func writeFixedWidthInt64(col ColumnBuffer, levels columnLevels, width int, value int64) {
	var stack [16]byte
	var buf []byte
	if width > len(stack) {
		buf = make([]byte, width)
	} else {
		buf = stack[:width]
	}
	if width > 8 && value < 0 {
		for i := range width - 8 {
			buf[i] = 0xFF
		}
	}
	var tmp [8]byte
	binary.BigEndian.PutUint64(tmp[:], uint64(value))
	if width >= 8 {
		copy(buf[width-8:], tmp[:])
	} else {
		copy(buf, tmp[8-width:])
	}
	col.writeByteArray(levels, buf)
}

func bigIntToByteArray(dst []byte, i *big.Int) []byte {
	if i.Sign() >= 0 {
		if i.BitLen() == 0 {
			return dst[:0]
		}
		n := (i.BitLen() + 7) / 8
		// A bit length that is a multiple of 8 means the high bit is set.
		// A leading zero keeps the value from being read as negative.
		extra := 0
		if i.BitLen()%8 == 0 {
			extra = 1
		}
		dst = growBytes(dst, n+extra)
		i.FillBytes(dst[extra : extra+n])
		if extra == 1 {
			dst[0] = 0
		}
		return dst[:n+extra]
	}
	// Negative: two's complement of the absolute value. A leading zero is
	// added when the high bit is set so the inverted form stays negative,
	// except where padToFixedLen drops that byte as redundant sign extension.
	n := (i.BitLen() + 7) / 8
	dst = growBytes(dst, n+1)
	i.FillBytes(dst[1 : 1+n])
	b := dst[1 : 1+n]
	if b[0]&0x80 != 0 {
		dst[0] = 0
		b = dst[:1+n]
	}
	for j := range b {
		b[j] = ^b[j]
	}
	carry := byte(1)
	for j := len(b) - 1; j >= 0 && carry > 0; j-- {
		sum := b[j] + carry
		b[j] = sum
		if sum != 0 {
			carry = 0
		}
	}
	if len(b) > 0 && &b[0] != &dst[0] {
		copy(dst, b)
	}
	return dst[:len(b)]
}

func padToFixedLen(dst, b []byte, length int, negative bool) []byte {
	// Drop redundant sign extension before deciding the value does not fit.
	// -2^(8*k-1) is encoded with an extra 0xFF, but its minimal form is k
	// bytes starting with 0x80 and does fit a column of that width.
	origLen := len(b)
	for len(b) > length {
		if len(b) > 1 && ((b[0] == 0xFF && b[1]&0x80 != 0) || (b[0] == 0x00 && b[1]&0x80 == 0)) {
			b = b[1:]
			continue
		}
		panic(fmt.Sprintf("decimal value requires %d bytes but fixed length is %d", len(b), length))
	}
	if len(b) == length && origLen == length {
		return b
	}
	dst = growBytes(dst, length)
	padByte := byte(0x00)
	if negative {
		padByte = 0xFF
	}
	padding := length - len(b)
	for i := range padding {
		dst[i] = padByte
	}
	copy(dst[padding:], b)
	return dst
}

func growBytes(b []byte, n int) []byte {
	if cap(b) < n {
		return make([]byte, n)
	}
	return b[:n]
}
