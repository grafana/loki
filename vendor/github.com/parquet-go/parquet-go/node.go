package parquet

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/parquet-go/parquet-go/compress"
	"github.com/parquet-go/parquet-go/deprecated"
	"github.com/parquet-go/parquet-go/encoding"
	"github.com/parquet-go/parquet-go/encoding/thrift"
	"github.com/parquet-go/parquet-go/format"
)

// Node values represent nodes of a parquet schema.
//
// Nodes carry the type of values, as well as properties like whether the values
// are optional or repeat. Nodes with one or more children represent parquet
// groups and therefore do not have a logical type.
//
// Nodes are immutable values and therefore safe to use concurrently from
// multiple goroutines.
type Node interface {
	// The id of this node in its parent node. Zero value is treated as id is not
	// set. ID only needs to be unique within its parent context.
	//
	// This is the same as parquet field_id
	ID() int

	// Returns a human-readable representation of the parquet node.
	String() string

	// For leaf nodes, returns the type of values of the parquet column.
	//
	// Calling this method on non-leaf nodes will panic.
	Type() Type

	// Returns whether the parquet column is optional.
	Optional() bool

	// Returns whether the parquet column is repeated.
	Repeated() bool

	// Returns whether the parquet column is required.
	Required() bool

	// Returns true if this a leaf node.
	Leaf() bool

	// Returns a mapping of the node's fields.
	//
	// As an optimization, the same slices may be returned by multiple calls to
	// this method, programs must treat the returned values as immutable.
	//
	// This method returns an empty mapping when called on leaf nodes.
	Fields() []Field

	// Returns the encoding used by the node.
	//
	// The method may return nil to indicate that no specific encoding was
	// configured on the node, in which case a default encoding might be used.
	Encoding() encoding.Encoding

	// Returns compression codec used by the node.
	//
	// The method may return nil to indicate that no specific compression codec
	// was configured on the node, in which case a default compression might be
	// used.
	Compression() compress.Codec

	// Returns the Go type that best represents the parquet node.
	//
	// For leaf nodes, this will be one of bool, int32, int64, deprecated.Int96,
	// float32, float64, string, []byte, or [N]byte.
	//
	// For groups, the method returns a struct type.
	//
	// If the method is called on a repeated node, the method returns a slice of
	// the underlying type.
	//
	// For optional nodes, the method returns a pointer of the underlying type.
	//
	// For nodes that were constructed from Go values (e.g. using SchemaOf), the
	// method returns the original Go type.
	GoType() reflect.Type
}

// Field instances represent fields of a parquet node, which associate a node to
// their name in their parent node.
type Field interface {
	Node

	// Returns the name of this field in its parent node.
	Name() string

	// Given a reference to the Go value matching the structure of the parent
	// node, returns the Go value of the field.
	Value(base reflect.Value) reflect.Value
}

// Encoded wraps the node passed as argument to use the given encoding.
//
// The function panics if it is called on a non-leaf node, or if the
// encoding does not support the node type.
func Encoded(node Node, encoding encoding.Encoding) Node {
	if !node.Leaf() {
		panic("cannot add encoding to a non-leaf node")
	}
	if encoding != nil {
		kind := node.Type().Kind()
		if !canEncode(encoding, kind) {
			panic("cannot apply " + encoding.Encoding().String() + " to node of type " + kind.String())
		}
	}
	return &encodedNode{
		Node:     node,
		encoding: encoding,
	}
}

type encodedNode struct {
	Node
	encoding encoding.Encoding
}

func (n *encodedNode) Encoding() encoding.Encoding {
	return n.encoding
}

// Compressed wraps the node passed as argument to use the given compression
// codec.
//
// If the codec is nil, the node's compression is left unchanged.
//
// The function panics if it is called on a non-leaf node.
func Compressed(node Node, codec compress.Codec) Node {
	if !node.Leaf() {
		panic("cannot add compression codec to a non-leaf node")
	}
	return &compressedNode{
		Node:  node,
		codec: codec,
	}
}

type compressedNode struct {
	Node
	codec compress.Codec
}

func (n *compressedNode) Compression() compress.Codec {
	return n.codec
}

// Optional wraps the given node to make it optional.
func Optional(node Node) Node { return &optionalNode{node} }

type optionalNode struct{ Node }

func (opt *optionalNode) Optional() bool       { return true }
func (opt *optionalNode) Repeated() bool       { return false }
func (opt *optionalNode) Required() bool       { return false }
func (opt *optionalNode) GoType() reflect.Type { return reflect.PointerTo(opt.Node.GoType()) }

// FieldID wraps a node to provide node field id
func FieldID(node Node, id int) Node { return &fieldIDNode{Node: node, id: id} }

type fieldIDNode struct {
	Node
	id int
}

func (f *fieldIDNode) ID() int { return f.id }

// Repeated wraps the given node to make it repeated.
func Repeated(node Node) Node { return &repeatedNode{node} }

type repeatedNode struct{ Node }

func (rep *repeatedNode) Optional() bool       { return false }
func (rep *repeatedNode) Repeated() bool       { return true }
func (rep *repeatedNode) Required() bool       { return false }
func (rep *repeatedNode) GoType() reflect.Type { return reflect.SliceOf(rep.Node.GoType()) }

// Required wraps the given node to make it required.
func Required(node Node) Node { return &requiredNode{node} }

type requiredNode struct{ Node }

func (req *requiredNode) Optional() bool       { return false }
func (req *requiredNode) Repeated() bool       { return false }
func (req *requiredNode) Required() bool       { return true }
func (req *requiredNode) GoType() reflect.Type { return req.Node.GoType() }

type node struct{}

// Leaf returns a leaf node of the given type.
func Leaf(typ Type) Node {
	return &leafNode{typ: typ}
}

type leafNode struct{ typ Type }

func (n *leafNode) ID() int { return 0 }

func (n *leafNode) String() string { return sprint("", n) }

func (n *leafNode) Type() Type { return n.typ }

func (n *leafNode) Optional() bool { return false }

func (n *leafNode) Repeated() bool { return false }

func (n *leafNode) Required() bool { return true }

func (n *leafNode) Leaf() bool { return true }

func (n *leafNode) Fields() []Field { return nil }

func (n *leafNode) Encoding() encoding.Encoding { return nil }

func (n *leafNode) Compression() compress.Codec { return nil }

func (n *leafNode) GoType() reflect.Type { return goTypeOfLeaf(n) }

func fieldRepetitionTypeNullOf(node Node) thrift.Null[format.FieldRepetitionType] {
	switch {
	case node.Required():
		return thrift.New(format.Required)
	case node.Optional():
		return thrift.New(format.Optional)
	case node.Repeated():
		return thrift.New(format.Repeated)
	default:
		return thrift.Null[format.FieldRepetitionType]{}
	}
}

func fieldRepetitionTypeOf(node Node) format.FieldRepetitionType {
	switch {
	case node.Optional():
		return format.Optional
	case node.Repeated():
		return format.Repeated
	default:
		return format.Required
	}
}

func applyFieldRepetitionType(t format.FieldRepetitionType, repetitionLevel, definitionLevel byte) (byte, byte) {
	switch t {
	case format.Optional:
		definitionLevel++
	case format.Repeated:
		repetitionLevel++
		definitionLevel++
	}
	return repetitionLevel, definitionLevel
}

type Group map[string]Node

func (g Group) ID() int { return 0 }

func (g Group) String() string { return sprint("", g) }

func (g Group) Type() Type { return groupType{} }

func (g Group) Optional() bool { return false }

func (g Group) Repeated() bool { return false }

func (g Group) Required() bool { return true }

func (g Group) Leaf() bool { return false }

func (g Group) Fields() []Field {
	groupFields := make([]groupField, 0, len(g))
	for name, node := range g {
		groupFields = append(groupFields, groupField{
			Node: node,
			name: name,
		})
	}
	slices.SortFunc(groupFields, func(a, b groupField) int {
		return strings.Compare(a.name, b.name)
	})
	fields := make([]Field, len(groupFields))
	for i := range groupFields {
		fields[i] = &groupFields[i]
	}
	return fields
}

func (g Group) Encoding() encoding.Encoding { return nil }

func (g Group) Compression() compress.Codec { return nil }

func (g Group) GoType() reflect.Type { return goTypeOfGroup(g) }

type groupField struct {
	Node
	name string
}

func (f *groupField) Name() string { return f.name }

func (f *groupField) Value(base reflect.Value) reflect.Value {
	if base.Kind() == reflect.Interface {
		if base.IsNil() {
			return reflect.ValueOf(nil)
		}
		if base = base.Elem(); base.Kind() == reflect.Pointer && base.IsNil() {
			return reflect.ValueOf(nil)
		}
	}
	switch base.Kind() {
	case reflect.Struct:
		return groupFieldByName(base, f.name)
	case reflect.Pointer:
		if base.IsNil() {
			base.Set(reflect.New(base.Type().Elem()))
		}
		return groupFieldByName(base.Elem(), f.name)
	default:
		return base.MapIndex(reflect.ValueOf(&f.name).Elem())
	}
}

// groupFieldByName looks up a struct field by its parquet tag name,
// falling back to matching the Go field name directly.
func groupFieldByName(base reflect.Value, name string) reflect.Value {
	t := base.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		if tag := f.Tag.Get("parquet"); tag != "" {
			fieldName, _ := split(tag)
			if fieldName == name {
				return base.Field(i)
			}
		}
		if f.Name == name {
			return base.Field(i)
		}
	}
	return reflect.Value{}
}

func goTypeOf(node Node) reflect.Type {
	switch {
	case node.Optional():
		return goTypeOfOptional(node)
	case node.Repeated():
		return goTypeOfRepeated(node)
	default:
		return goTypeOfRequired(node)
	}
}

func goTypeOfOptional(node Node) reflect.Type {
	return reflect.PointerTo(goTypeOfRequired(node))
}

func goTypeOfRepeated(node Node) reflect.Type {
	return reflect.SliceOf(goTypeOfRequired(node))
}

func goTypeOfRequired(node Node) reflect.Type {
	if node.Leaf() {
		return goTypeOfLeaf(node)
	} else {
		return goTypeOfGroup(node)
	}
}

func goTypeOfLeaf(node Node) reflect.Type {
	t := node.Type()
	if convertibleType, ok := t.(interface{ GoType() reflect.Type }); ok {
		return convertibleType.GoType()
	}
	// Wrappers that only forward LogicalType still need a Go type. NULL has
	// no physical kind, so the switch below cannot name one.
	if logicalTypeIs[*format.NullType](t.LogicalType()) {
		return reflect.TypeFor[any]()
	}
	switch t.Kind() {
	case Boolean:
		return reflect.TypeOf(false)
	case Int32:
		return reflect.TypeFor[int32]()
	case Int64:
		return reflect.TypeFor[int64]()
	case Int96:
		return reflect.TypeFor[deprecated.Int96]()
	case Float:
		return reflect.TypeFor[float32]()
	case Double:
		return reflect.TypeFor[float64]()
	case ByteArray:
		return reflect.TypeFor[[]byte]()
	case FixedLenByteArray:
		return reflect.ArrayOf(t.Length(), reflect.TypeFor[byte]())
	default:
		panic("BUG: parquet type returned an unsupported kind")
	}
}

func goTypeOfGroup(node Node) reflect.Type {
	fields := node.Fields()
	structFields := make([]reflect.StructField, len(fields))
	names := make(map[string]struct{}, len(fields))
	for i, field := range fields {
		if strings.IndexByte(field.Name(), ',') != -1 {
			// Ruh-roh! We cannot create a valid Go identifier, but neither can we
			// create a valid Go struct tag for mapping a synthetic field name.
			panic(fmt.Sprintf("schema node contains an invalid name %q: fields must not have commas in their name", field.Name()))
		}
		name := exportedStructFieldName(field.Name())
		for {
			if _, alreadyUsed := names[name]; !alreadyUsed {
				break
			}
			name += "_" // add suffix to fix collision
		}
		names[name] = struct{}{}
		structFields[i].Name = name
		structFields[i].Type = field.GoType()
		structFields[i].Tag = reflect.StructTag(`parquet:` + strconv.Quote(field.Name()))
	}
	return reflect.StructOf(structFields)
}

func exportedStructFieldName(name string) string {
	firstRune, size := utf8.DecodeRuneInString(name)
	if unicode.IsUpper(firstRune) {
		return sanitize(name)
	}
	upperFirstRune := unicode.ToUpper(firstRune)
	if upperFirstRune == firstRune {
		// First character was not a letter, so just trying to upper-case the first
		// character won't export the field. We need to add an upper-case prefix instead.
		return "X" + sanitize(name)
	}
	return string([]rune{upperFirstRune}) + sanitize(name[size:])
}

// sanitize replaces any character that are invalid in a Go identifier with "_".
func sanitize(name string) string {
	if isSanitized(name) {
		// Fast path: name is fine, no need to allocate or compute anything.
		return name
	}
	var newName strings.Builder
	for _, r := range name {
		if isValidInGoIdent(r) {
			newName.WriteRune(r)
		} else {
			newName.WriteByte('_')
		}
	}
	return newName.String()
}

func isSanitized(name string) bool {
	for _, r := range name {
		if !isValidInGoIdent(r) {
			return false
		}
	}
	return true
}

func isValidInGoIdent(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func isList(node Node) bool {
	logicalType := node.Type().LogicalType()
	return logicalTypeIs[*format.ListType](logicalType)
}

func isMap(node Node) bool {
	logicalType := node.Type().LogicalType()
	return logicalTypeIs[*format.MapType](logicalType)
}

func isVariant(node Node) bool {
	logicalType := node.Type().LogicalType()
	return logicalTypeIs[*format.VariantType](logicalType)
}

func numLeafColumnsOf(node Node) uint16 {
	return makeColumnIndex(numLeafColumns(node, 0))
}

func numLeafColumns(node Node, columnIndex int) int {
	if node.Leaf() {
		return columnIndex + 1
	}
	for _, field := range node.Fields() {
		columnIndex = numLeafColumns(field, columnIndex)
	}
	return columnIndex
}

func listElementOf(node Node) Node {
	name := ""
	if field, ok := node.(Field); ok {
		name = field.Name()
	}
	elem, _, ok := listLogicalElement(node, name)
	if !ok {
		panic("node with logical type LIST does not match a supported list shape")
	}
	return elem
}

// invalidMapShape is the panic text kept for writers and deconstructors.
// Readers return errInvalidMapShape instead of panicking.
const invalidMapShape = "node with logical type MAP is not composed of a repeated .key_value group (or .map group) with a required key field and a required, optional, or absent value field"

// errInvalidMapShape is returned when a MAP-annotated group does not have a
// supported key/value shape and rows are reconstructed from it.
var errInvalidMapShape = errors.New("malformed schema: " + invalidMapShape)

// mapKeyValue reports the repeated key/value group of a MAP node.
// ok is false when that group is missing or its fields are not a supported
// map shape: a required key, plus a required, optional, or absent value.
func mapKeyValue(node Node) (keyValue Node, keyOnly bool, ok bool) {
	if !node.Leaf() && (node.Required() || node.Optional()) {
		for _, kvName := range []string{"key_value", "map"} {
			if keyValue := fieldByName(node, kvName); keyValue != nil && !keyValue.Leaf() && keyValue.Repeated() {
				k := fieldByName(keyValue, "key")
				v := fieldByName(keyValue, "value")
				if k != nil && k.Required() && (v != nil || len(keyValue.Fields()) == 1) {
					return keyValue, v == nil, true
				}
			}
		}
	}
	return nil, false, false
}

// mapEntryForRead is the repeated key/value group used when reconstructing a
// MAP. Standard key_value and map groups come from mapKeyValue unchanged, so
// a file that already reads keeps the same node. Other single repeated groups
// are accepted with the first field as the key and the optional second field
// as the value, which is the backward-compatibility rule for misnamed fields.
// The returned node names those fields key and value. Column order is unchanged.
//
// A group whose fields are already named key and value, but with the value
// column first, is left rejected. Identifying those by position would swap
// the columns, and writers that emit the standard names put key first.
func mapEntryForRead(node Node) (keyValue Node, keyOnly bool, ok bool) {
	if keyValue, keyOnly, ok = mapKeyValue(node); ok {
		return keyValue, keyOnly, true
	}
	if node == nil || node.Leaf() || node.Repeated() || (!node.Required() && !node.Optional()) {
		return nil, false, false
	}
	fields := node.Fields()
	if len(fields) != 1 || fields[0].Leaf() || !fields[0].Repeated() {
		return nil, false, false
	}
	return mapEntryByPosition(fields[0])
}

func mapEntryByPosition(repeated Node) (keyValue Node, keyOnly bool, ok bool) {
	children := repeated.Fields()
	switch len(children) {
	case 1:
		if !children[0].Required() {
			return nil, false, false
		}
		if children[0].Name() == "key" {
			return repeated, true, true
		}
		return &mapEntryView{Node: repeated, fields: []Field{mapEntryField("key", children[0])}}, true, true
	case 2:
		key, value := children[0], children[1]
		if fieldByName(repeated, "key") != nil && fieldByName(repeated, "value") != nil {
			if key.Name() != "key" || value.Name() != "value" || !key.Required() || value.Repeated() {
				return nil, false, false
			}
			return repeated, false, true
		}
		if !key.Required() || value.Repeated() {
			return nil, false, false
		}
		return &mapEntryView{
			Node:   repeated,
			fields: []Field{mapEntryField("key", key), mapEntryField("value", value)},
		}, false, true
	default:
		return nil, false, false
	}
}

// mapEntryView is a repeated map entry group with fields named key and value.
// It exists so reconstruction can use the standard field names without
// reordering leaves.
type mapEntryView struct {
	Node
	fields []Field
}

func (n *mapEntryView) Fields() []Field { return n.fields }

func (n *mapEntryView) GoType() reflect.Type { return goTypeOf(n) }

// mapEntryField renames one map entry field. A DATE, TIMESTAMP, or JSON leaf
// is reconstructed from the schema node, which looks the field up in the
// entry struct. namedNode.Value cannot do that lookup.
func mapEntryField(name string, node Node) Field {
	if field, ok := node.(Field); ok && field.Name() == name {
		return field
	}
	return renamedField{Node: node, name: name}
}

type renamedField struct {
	Node
	name string
}

func (f renamedField) Name() string { return f.name }

func (f renamedField) Value(base reflect.Value) reflect.Value {
	field := groupField{Node: f.Node, name: f.name}
	return field.Value(base)
}

func mapKeyValueOf(node Node) (keyValue Node, keyOnly bool) {
	keyValue, keyOnly, ok := mapKeyValue(node)
	if !ok {
		panic(invalidMapShape)
	}
	return keyValue, keyOnly
}

func encodingOf(node Node, defaultEncodings map[Kind]encoding.Encoding) encoding.Encoding {
	encoding := node.Encoding()
	kind := node.Type().Kind()
	// A custom ALP decoder may not implement the write side.
	if encoding != nil && encoding.Encoding() == format.ALP && !canEncode(encoding, kind) {
		encoding = nil
	}
	if encoding == nil && defaultEncodings != nil {
		encoding = defaultEncodings[kind]
	}
	// The parquet-format documentation states that the
	// DELTA_LENGTH_BYTE_ARRAY is always preferred to PLAIN when
	// encoding BYTE_ARRAY values. We apply it as a default if
	// none were explicitly specified, which gives the application
	// the opportunity to override this behavior if needed.
	//
	// https://github.com/apache/parquet-format/blob/master/Encodings.md#delta-length-byte-array-delta_length_byte_array--6
	if kind == ByteArray && encoding == nil {
		encoding = &DeltaLengthByteArray
	}
	if encoding == nil {
		encoding = &Plain
	}
	return encoding
}

func forEachNodeOf(name string, node Node, do func(string, Node)) {
	do(name, node)

	for _, f := range node.Fields() {
		forEachNodeOf(f.Name(), f, do)
	}
}

func fieldByName(node Node, name string) Field {
	for _, f := range node.Fields() {
		if f.Name() == name {
			return f
		}
	}
	return nil
}

// findByPath navigates the node tree to find the node at the given path.
// Returns nil if the path doesn't exist.
// The path is a sequence of field names to traverse.
func findByPath(node Node, path []string) Node {
	for _, name := range path {
		field := fieldByName(node, name)
		if field == nil {
			return nil
		}
		node = field
	}
	return node
}

// EqualNodes returns true if node1 and node2 are equal.
//
// Nodes that are not of the same repetition type (optional, required, repeated)
// or of the same hierarchical type (leaf, group) are considered not equal.
// Leaf nodes are considered equal if they are of the same data type.
//
// Groups are compared recursively, taking the order of fields into account
// (because it influences the column index of each leaf node), and comparing
// their logical types: for example, a MAP node is not equal to a GROUP node
// with the same fields, because MAP nodes have a specific logical type.
//
// Note that the encoding and compression of the nodes are not considered by this
// function.
func EqualNodes(node1, node2 Node) bool {
	if node1.Leaf() {
		return node2.Leaf() && leafNodesAreEqual(node1, node2)
	} else {
		return !node2.Leaf() && groupNodesAreEqual(node1, node2)
	}
}

// SameNodes returns true if node1 and node2 are equivalent, ignoring field order.
//
// Unlike EqualNodes, this function considers nodes with the same fields in different
// orders as equivalent. This is useful when comparing schemas that may have been
// reordered by operations like MergeNodes.
//
// For leaf nodes, this behaves identically to EqualNodes.
// For group nodes, this compares fields by name rather than position.
func SameNodes(node1, node2 Node) bool {
	if node1.Leaf() {
		return node2.Leaf() && leafNodesAreEqual(node1, node2)
	} else {
		return !node2.Leaf() && groupNodesAreSame(node1, node2)
	}
}

func repetitionsAreEqual(node1, node2 Node) bool {
	return node1.Optional() == node2.Optional() && node1.Repeated() == node2.Repeated()
}

func leafNodesAreEqual(node1, node2 Node) bool {
	return EqualTypes(node1.Type(), node2.Type()) && repetitionsAreEqual(node1, node2)
}

func groupNodesAreEqual(node1, node2 Node) bool {
	fields1 := node1.Fields()
	fields2 := node2.Fields()
	if len(fields1) != len(fields2) {
		return false
	}
	if !repetitionsAreEqual(node1, node2) {
		return false
	}
	if !fieldsAreEqual(fields1, fields2, EqualNodes) {
		return false
	}
	return equalLogicalTypes(node1.Type(), node2.Type())
}

func groupNodesAreSame(node1, node2 Node) bool {
	fields1 := node1.Fields()
	fields2 := node2.Fields()
	if len(fields1) != len(fields2) {
		return false
	}
	if !repetitionsAreEqual(node1, node2) {
		return false
	}
	if !fieldsAreSorted(fields1) {
		fields1 = slices.Clone(fields1)
		sortFields(fields1)
	}
	if !fieldsAreSorted(fields2) {
		fields2 = slices.Clone(fields2)
		sortFields(fields2)
	}
	if !fieldsAreEqual(fields1, fields2, SameNodes) {
		return false
	}
	return equalLogicalTypes(node1.Type(), node2.Type())
}

func fieldsAreEqual(fields1, fields2 []Field, equal func(Node, Node) bool) bool {
	if len(fields1) != len(fields2) {
		return false
	}
	for i := range fields1 {
		if fields1[i].Name() != fields2[i].Name() {
			return false
		}
	}
	for i := range fields1 {
		if !equal(fields1[i], fields2[i]) {
			return false
		}
	}
	return true
}

func fieldsAreSorted(fields []Field) bool {
	return slices.IsSortedFunc(fields, compareFields)
}

func sortFields(fields []Field) {
	slices.SortFunc(fields, compareFields)
}

func compareFields(a, b Field) int {
	return strings.Compare(a.Name(), b.Name())
}
