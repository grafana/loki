package log

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
	"unsafe"

	logqlerr "github.com/grafana/loki/v3/pkg/logql/errors"
	"github.com/grafana/loki/v3/pkg/logql/log/jsonexpr"
	"github.com/grafana/loki/v3/pkg/logql/log/logfmt"
	"github.com/grafana/loki/v3/pkg/logql/log/pattern"

	"github.com/buger/jsonparser"
	"github.com/grafana/regexp"
	jsoniter "github.com/json-iterator/go"
	"github.com/prometheus/common/model"
)

const (
	jsonSpacer = '_'

	// DuplicateSuffix is appended to a label whose name is already taken, so both reach the
	// output. A stream label always takes its name. The parsers also count a structured-metadata
	// key as taking its name, for the labels they extract.
	//
	// A rename appends the suffix once, but a renamed name can clash and be renamed again. A
	// nested json key can also leave extra underscores before the suffix. A key can end with the
	// suffix by itself. A reader cannot tell it from a renamed key. So read each name that
	// trimming the suffix gives, then each name that trimming trailing underscores gives.
	DuplicateSuffix = "_extracted"
	trueString      = "true"
	falseString     = "false"
	// How much stack space to allocate for unescaping JSON strings; if a string longer
	// than this needs to be escaped, it will result in a heap allocation
	unescapeStackBufSize = 64
)

var (
	_ Stage = &JSONParser{}
	_ Stage = &RegexpParser{}
	_ Stage = &LogfmtParser{}

	trueBytes = []byte("true")

	errUnexpectedJSONObject = fmt.Errorf("expecting json object(%d), but it is not", jsoniter.ObjectValue)
	errMissingCapture       = errors.New("at least one named capture must be supplied")
	errFoundAllLabels       = errors.New("found all required labels")
	errLabelDoesNotMatch    = errors.New("found a label with a matcher that didn't match")

	// the rune error replacement is rejected by Prometheus hence replacing them with space.
	removeInvalidUtf = func(r rune) rune {
		if r == utf8.RuneError {
			return 32 // rune value for space
		}
		return r
	}
)

type JSONParser struct {
	prefixBuffer    [][]byte // buffer used to build json keys
	lbs             *LabelsBuilder
	captureJSONPath bool

	// The caches are separate because an empty root key is invalid, while an empty nested path is valid.
	rootKeys              parserFieldCache // keyed by the raw key of a top-level field
	pathKeys              parserFieldCache // keyed by the sanitized path of a nested field
	parserHints           ParserHint
	sanitizedPrefixBuffer []byte
}

// NewJSONParser creates a log stage that can parse a json log line and add properties as labels.
//
// When captureJSONPath is true, the labels builder also retains the JSON path of each label. The
// paths of nested labels alias the line, so the caller must not overwrite the line while it reads
// them. The builder retains the paths across calls, so they retain the line until the same label
// sets a new path. This is the one exception to the rule that a stage must not retain the line.
func NewJSONParser(captureJSONPath bool) *JSONParser {
	return &JSONParser{
		prefixBuffer:          [][]byte{},
		rootKeys:              parserFieldCache{},
		pathKeys:              parserFieldCache{},
		captureJSONPath:       captureJSONPath,
		sanitizedPrefixBuffer: make([]byte, 0, 64),
	}
}

func (j *JSONParser) Process(_ int64, line UnsafeBytes, lbs *LabelsBuilder) (UnsafeBytes, bool) {
	parserHints := lbs.ParserLabelHints()
	if parserHints.NoLabels() {
		return line, true
	}
	if !lbs.LabelFilterHints().ShouldParseLine(line, lbs) {
		return line, false
	}

	// reset the state.
	j.prefixBuffer = j.prefixBuffer[:0]
	j.lbs = lbs
	j.parserHints = parserHints
	// prefixBuffer holds sub-slices of the line. Clear it, so the parser retains no reference to
	// the line. The closure reads the field when Process returns, because append can replace the
	// array. It clears the whole capacity, because entries past the length can point into the line.
	defer func() { clear(j.prefixBuffer[:cap(j.prefixBuffer)]) }()

	if err := jsonparser.ObjectEach(line.UnsafeData, j.parseObject); err != nil {
		if errors.Is(err, errFoundAllLabels) {
			// Short-circuited
			return line, true
		}

		if errors.Is(err, errLabelDoesNotMatch) {
			// one of the label matchers does not match. The whole line can be thrown away
			return line, false
		}

		lbs.SetErr(errJSON, err)

		return line, true
	}
	return line, true
}

func (j *JSONParser) parseObject(key, value []byte, dataType jsonparser.ValueType, _ int) error {
	var err error
	switch dataType {
	case jsonparser.String, jsonparser.Number, jsonparser.Boolean:
		err = j.parseLabelValue(key, value, dataType)
	case jsonparser.Object:
		prefixLen := len(j.prefixBuffer)
		if ok := j.nextKeyPrefix(key); ok {
			err = jsonparser.ObjectEach(value, j.parseObject)
		}
		// rollback the prefix as we exit the current object.
		j.prefixBuffer = j.prefixBuffer[:prefixLen]
		return err
	}

	if j.parserHints.AllRequiredExtracted() {
		// Not actually an error. Parsing can be short-circuited
		// and this tells jsonparser to stop parsing
		return errFoundAllLabels
	}

	return err
}

// nextKeyPrefix load the next prefix in the buffer and tells if it should be processed based on hints.
func (j *JSONParser) nextKeyPrefix(key []byte) bool {
	j.prefixBuffer = append(j.prefixBuffer, key)

	sanitized := j.buildSanitizedPrefixFromBuffer()
	return j.lbs.ParserLabelHints().ShouldExtractPrefix(
		string(sanitized),
	)
}

func (j *JSONParser) parseLabelValue(key, value []byte, dataType jsonparser.ValueType) error {
	// the first time we use the field as label key.
	if len(j.prefixBuffer) == 0 {
		sanitizedKey, shouldExtract := j.rootKeys.get(key, j.parserHints, func() (string, bool) {
			field := sanitizeLabelKey(string(key))
			return field, len(field) > 0
		})
		if !shouldExtract {
			return nil
		}

		if j.lbs.BaseHas(sanitizedKey) || j.lbs.HasInCategory(sanitizedKey, StructuredMetadataLabel) {
			sanitizedKey = sanitizedKey + DuplicateSuffix
			// A parsed value never replaces a label that has the final name.
			if j.lbs.BaseHas(sanitizedKey) || j.lbs.HasInCategory(sanitizedKey, StructuredMetadataLabel) {
				return nil
			}
		}

		if !j.lbs.ParserLabelHints().ShouldExtract(sanitizedKey) || j.lbs.ParserLabelHints().Extracted(sanitizedKey) {
			return nil
		}

		j.lbs.Set(ParsedLabel, sanitizedKey, readValue(value, dataType))
		if j.captureJSONPath {
			j.lbs.SetJSONPath(sanitizedKey, []string{string(key)})
		}

		if !j.lbs.LabelFilterHints().ShouldContinueParsingLine(sanitizedKey, j.lbs) {
			return errLabelDoesNotMatch
		}
		return nil

	}
	// otherwise we build the label key using the buffer

	// snapshot the current prefix position
	prefixLen := len(j.prefixBuffer)
	j.prefixBuffer = append(j.prefixBuffer, key)

	sanitized := j.buildSanitizedPrefixFromBuffer()
	keyString, shouldExtract := j.pathKeys.get(sanitized, j.parserHints, func() (string, bool) {
		return string(sanitized), true
	})
	// The rename below trims the whitespace around key and DuplicateSuffix together. For an empty key
	// or a key with whitespace around it, the renamed path is not the cached path plus the suffix.
	// So the cache can rule out only a key without outer whitespace.
	if !shouldExtract && len(key) > 0 && len(bytes.TrimSpace(key)) == len(key) {
		j.prefixBuffer = j.prefixBuffer[:prefixLen]
		return nil
	}

	if j.lbs.BaseHas(keyString) || j.lbs.HasInCategory(keyString, StructuredMetadataLabel) {
		j.prefixBuffer[prefixLen] = make([]byte, 0, len(key)+len(DuplicateSuffix))
		j.prefixBuffer[prefixLen] = append(j.prefixBuffer[prefixLen], key...)
		j.prefixBuffer[prefixLen] = append(j.prefixBuffer[prefixLen], DuplicateSuffix...)

		keyString = string(j.buildSanitizedPrefixFromBuffer())

		// A parsed value never replaces a label that has the final name.
		if j.lbs.BaseHas(keyString) || j.lbs.HasInCategory(keyString, StructuredMetadataLabel) {
			// reset the prefix position
			j.prefixBuffer = j.prefixBuffer[:prefixLen]
			return nil
		}
	}

	if !j.parserHints.ShouldExtract(keyString) || j.parserHints.Extracted(keyString) {
		// reset the prefix position
		j.prefixBuffer = j.prefixBuffer[:prefixLen]
		return nil
	}

	if j.captureJSONPath {
		if jsonPath := j.buildJSONPathFromPrefixBuffer(); len(jsonPath) > 0 {
			j.lbs.SetJSONPath(keyString, jsonPath)
		}
	}

	// reset the prefix position
	j.prefixBuffer = j.prefixBuffer[:prefixLen]

	j.lbs.Set(ParsedLabel, keyString, readValue(value, dataType))

	if !j.lbs.LabelFilterHints().ShouldContinueParsingLine(keyString, j.lbs) {
		return errLabelDoesNotMatch
	}
	return nil
}

func (j *JSONParser) buildSanitizedPrefixFromBuffer() []byte {
	j.sanitizedPrefixBuffer = j.sanitizedPrefixBuffer[:0]

	for i, part := range j.prefixBuffer {
		if len(bytes.TrimSpace(part)) == 0 {
			continue
		}

		if i > 0 && len(j.sanitizedPrefixBuffer) > 0 {
			j.sanitizedPrefixBuffer = append(j.sanitizedPrefixBuffer, byte(jsonSpacer))
		}
		j.sanitizedPrefixBuffer = appendSanitized(j.sanitizedPrefixBuffer, part)
	}

	return j.sanitizedPrefixBuffer
}

// buildJSONPathFromPrefixBuffer constructs the JSON path from the accumulated prefix buffer.
// It returns a slice of strings representing each segment of the JSON path.
// If the prefix buffer is empty, it returns nil.
// The function also removes any "_extracted" suffix from "duplicate" fields.
func (j *JSONParser) buildJSONPathFromPrefixBuffer() []string {
	if len(j.prefixBuffer) == 0 {
		return nil
	}

	jsonPath := make([]string, 0, len(j.prefixBuffer))
	for _, part := range j.prefixBuffer {
		partStr := unsafe.String(unsafe.SliceData(part), len(part)) // #nosec G103 -- we know the string is not mutated -- nosemgrep: use-of-unsafe-block
		partStr = strings.TrimSuffix(partStr, DuplicateSuffix)
		jsonPath = append(jsonPath, partStr)
	}

	return jsonPath
}

// Hints implements Stage.
func (j *JSONParser) Hints() StageHints {
	return StageHints{
		CanModifyLabels:      true,
		CanModifyLine:        false,
		ReadsLine:            true,
		ReadsArbitraryLabels: false,
	}
}

func (j *JSONParser) RequiredLabelNames() []string { return []string{} }

func readValue(v []byte, dataType jsonparser.ValueType) string {
	switch dataType {
	case jsonparser.String:
		return unescapeJSONString(v)
	case jsonparser.Null:
		return ""
	case jsonparser.Number:
		return string(v)
	case jsonparser.Boolean:
		if bytes.Equal(v, trueBytes) {
			return trueString
		}
		return falseString
	default:
		return ""
	}
}

// unescapeJSONString returns the unescaped form of b as a new string.
func unescapeJSONString(b []byte) string {
	var stackbuf [unescapeStackBufSize]byte // stack-allocated array for allocation-free unescaping of small strings
	bU, err := jsonparser.Unescape(b, stackbuf[:])
	if err != nil {
		return ""
	}

	// The copy in string(bU) is required. jsonparser.Unescape returns its input when it holds no
	// backslash, so bU can alias b, and b can alias the log line. A string that aliases the line must
	// not reach a label, because the caller can overwrite the line after Process returns.
	res := string(bU)

	if strings.ContainsRune(res, utf8.RuneError) {
		res = strings.Map(removeInvalidUtf, res)
	}

	return res
}

type RegexpParser struct {
	regex     *regexp.Regexp
	nameIndex map[int]string

	keys parserFieldCache
}

// NewRegexpParser creates a new log stage that can extract labels from a log line using a regex expression.
// The regex expression must contains at least one named match. If the regex doesn't match the line is not filtered out.
func NewRegexpParser(re string) (*RegexpParser, error) {
	regex, err := regexp.Compile(re)
	if err != nil {
		return nil, err
	}
	if regex.NumSubexp() == 0 {
		return nil, errMissingCapture
	}
	nameIndex := map[int]string{}
	uniqueNames := map[string]struct{}{}
	for i, n := range regex.SubexpNames() {
		if n != "" {
			if !model.UTF8Validation.IsValidLabelName(n) {
				return nil, fmt.Errorf("invalid extracted label name '%s'", n)
			}
			if _, ok := uniqueNames[n]; ok {
				return nil, fmt.Errorf("duplicate extracted label name '%s'", n)
			}
			nameIndex[i] = n
			uniqueNames[n] = struct{}{}
		}
	}
	if len(nameIndex) == 0 {
		return nil, errMissingCapture
	}
	return &RegexpParser{
		regex:     regex,
		nameIndex: nameIndex,
		keys:      parserFieldCache{},
	}, nil
}

func (r *RegexpParser) Process(_ int64, line UnsafeBytes, lbs *LabelsBuilder) (UnsafeBytes, bool) {
	parserHints := lbs.ParserLabelHints()
	labelFilterHints := lbs.LabelFilterHints()
	if parserHints.NoLabels() {
		return line, true
	}
	if !labelFilterHints.ShouldParseLine(line, lbs) {
		return line, false
	}

	for i, value := range r.regex.FindSubmatch(line.UnsafeData) {
		if name, ok := r.nameIndex[i]; ok {
			key, shouldExtract := r.keys.get(unsafeGetBytes(name), parserHints, func() (string, bool) {
				sanitized := sanitizeLabelKey(name)
				return sanitized, len(sanitized) > 0
			})
			if !shouldExtract {
				continue
			}

			if lbs.BaseHas(key) || lbs.HasInCategory(key, StructuredMetadataLabel) {
				key = fmt.Sprintf("%s%s", key, DuplicateSuffix)
				// A parsed value never replaces a label that has the final name.
				if lbs.BaseHas(key) || lbs.HasInCategory(key, StructuredMetadataLabel) {
					continue
				}
			}

			if !parserHints.ShouldExtract(key) || parserHints.Extracted(key) {
				continue
			}

			lbs.Set(ParsedLabel, key, string(value))
			if !labelFilterHints.ShouldContinueParsingLine(key, lbs) {
				return line, false
			}
		}
	}
	return line, true
}

// Hints implements Stage.
func (r *RegexpParser) Hints() StageHints {
	return StageHints{
		CanModifyLabels:      true,
		CanModifyLine:        false,
		ReadsLine:            true,
		ReadsArbitraryLabels: false,
	}
}

func (r *RegexpParser) RequiredLabelNames() []string { return []string{} }

type LogfmtParser struct {
	strict    bool
	keepEmpty bool
	dec       *logfmt.Decoder
	keys      parserFieldCache
}

// NewLogfmtParser creates a parser that can extract labels from a logfmt log line.
// Each keyval is extracted into a respective label.
func NewLogfmtParser(strict, keepEmpty bool) *LogfmtParser {
	return &LogfmtParser{
		strict:    strict,
		keepEmpty: keepEmpty,
		dec:       logfmt.NewDecoder(nil),
		keys:      parserFieldCache{},
	}
}

func (l *LogfmtParser) Process(_ int64, line UnsafeBytes, lbs *LabelsBuilder) (UnsafeBytes, bool) {
	parserHints := lbs.ParserLabelHints()
	labelFilterHints := lbs.LabelFilterHints()
	if parserHints.NoLabels() {
		return line, true
	}
	if !labelFilterHints.ShouldParseLine(line, lbs) {
		return line, false
	}

	l.dec.Reset(line.UnsafeData)
	// The decoder retains the line until the next Reset. Reset(nil) drops it, so the parser retains no
	// reference to the line.
	defer l.dec.Reset(nil)
	for !l.dec.EOL() {
		ok := l.dec.ScanKeyval()
		if !ok {
			// for strict parsing, do not continue on errs
			if l.strict {
				break
			}

			continue
		}

		key, shouldExtract := l.keys.get(l.dec.Key(), parserHints, func() (string, bool) {
			sanitized := sanitizeLabelKey(string(l.dec.Key()))
			return sanitized, len(sanitized) > 0
		})
		if !shouldExtract {
			continue
		}

		if lbs.BaseHas(key) || lbs.HasInCategory(key, StructuredMetadataLabel) {
			key = key + DuplicateSuffix
			// A parsed value never replaces a label that has the final name.
			if lbs.BaseHas(key) || lbs.HasInCategory(key, StructuredMetadataLabel) {
				continue
			}
		}

		if !parserHints.ShouldExtract(key) || parserHints.Extracted(key) {
			continue
		}

		val := l.dec.Value()

		if bytes.ContainsRune(val, utf8.RuneError) {
			val = bytes.Map(removeInvalidUtf, val)
		}

		if !l.keepEmpty && len(val) == 0 {
			continue
		}

		lbs.Set(ParsedLabel, key, string(val))
		if !labelFilterHints.ShouldContinueParsingLine(key, lbs) {
			return line, false
		}

		if parserHints.AllRequiredExtracted() {
			break
		}
	}

	if l.strict && l.dec.Err() != nil {
		lbs.SetErr(errLogfmt, l.dec.Err())

		if !labelFilterHints.ShouldContinueParsingLine(logqlerr.ErrorLabel, lbs) {
			return line, false
		}
		return line, true
	}

	return line, true
}

// Hints implements Stage.
func (l *LogfmtParser) Hints() StageHints {
	return StageHints{
		CanModifyLabels:      true,
		CanModifyLine:        false,
		ReadsLine:            true,
		ReadsArbitraryLabels: false,
	}
}

func (l *LogfmtParser) RequiredLabelNames() []string { return []string{} }

type PatternParser struct {
	matcher *pattern.Matcher
	names   []string
}

func NewPatternParser(pn string) (*PatternParser, error) {
	m, err := pattern.New(pn)
	if err != nil {
		return nil, err
	}
	for _, name := range m.Names() {
		if !model.UTF8Validation.IsValidLabelName(name) {
			return nil, fmt.Errorf("invalid capture label name '%s'", name)
		}
	}
	return &PatternParser{
		matcher: m,
		names:   m.Names(),
	}, nil
}

func (l *PatternParser) Process(_ int64, line UnsafeBytes, lbs *LabelsBuilder) (UnsafeBytes, bool) {
	parserHints := lbs.ParserLabelHints()
	labelFilterHints := lbs.LabelFilterHints()
	if parserHints.NoLabels() {
		return line, true
	}
	if !labelFilterHints.ShouldParseLine(line, lbs) {
		return line, false
	}
	matches := l.matcher.Matches(line.UnsafeData)
	// The matcher keeps the captures, which are sub-slices of the line. Reset drops them, so the parser
	// retains no reference to the line.
	defer l.matcher.Reset()
	names := l.names[:len(matches)]
	for i, m := range matches {
		name := names[i]
		if lbs.BaseHas(name) || lbs.HasInCategory(name, StructuredMetadataLabel) {
			name = name + DuplicateSuffix
			// A parsed value never replaces a label that has the final name.
			if lbs.BaseHas(name) || lbs.HasInCategory(name, StructuredMetadataLabel) {
				continue
			}
		}

		if parserHints.Extracted(name) || !parserHints.ShouldExtract(name) {
			continue
		}

		// The label must not alias the line, which the caller can overwrite after Process returns.
		// So copy the capture.
		lbs.Set(ParsedLabel, name, string(m))
		if !labelFilterHints.ShouldContinueParsingLine(name, lbs) {
			return line, false
		}
	}
	return line, true
}

// Hints implements Stage.
func (l *PatternParser) Hints() StageHints {
	return StageHints{
		CanModifyLabels:      true,
		CanModifyLine:        false,
		ReadsLine:            true,
		ReadsArbitraryLabels: false,
	}
}

func (l *PatternParser) RequiredLabelNames() []string { return []string{} }

type LogfmtExpressionParser struct {
	expressions map[string][]interface{}
	dec         *logfmt.Decoder
	keys        parserFieldCache
	strict      bool

	// origKeys maps the identifier of each expression to the key that it reads from the line.
	origKeys map[string]string
}

func NewLogfmtExpressionParser(expressions []LabelExtractionExpr, strict bool) (*LogfmtExpressionParser, error) {
	if len(expressions) == 0 {
		return nil, fmt.Errorf("no logfmt expression provided")
	}
	paths := make(map[string][]interface{}, len(expressions))

	for _, exp := range expressions {
		path, err := logfmt.Parse(exp.Expression, false)
		if err != nil {
			return nil, fmt.Errorf("cannot parse expression [%s]: %w", exp.Expression, err)
		}

		if !model.UTF8Validation.IsValidLabelName(exp.Identifier) {
			return nil, fmt.Errorf("invalid extracted label name '%s'", exp.Identifier)
		}
		paths[exp.Identifier] = path
	}

	// The keys depend only on the expressions, so build them once instead of for each line.
	origKeys := make(map[string]string, len(paths))
	for id, path := range paths {
		origKeys[id] = fmt.Sprintf("%v", path...)
	}
	return &LogfmtExpressionParser{
		expressions: paths,
		origKeys:    origKeys,
		dec:         logfmt.NewDecoder(nil),
		keys:        parserFieldCache{},
		strict:      strict,
	}, nil
}

// wantsOtherName reports whether a name of an expression other than current may still be wanted: the
// name, or its renamed form when a stream label or structured metadata holds it, passes the hints. A
// renamed name that something extracted, or that a label holds, is done, because a renamed key never
// overwrites a value. Any other name stays wanted, because a key of this line overwrites its value.
// The parser stops reading a line when this is false, except a strict parser, which reads the whole
// line to report a syntax error.
func (l *LogfmtExpressionParser) wantsOtherName(lbs *LabelsBuilder, current string) bool {
	// The common query has one expression, so there is no other name.
	if len(l.expressions) == 1 {
		return false
	}
	hints := lbs.ParserLabelHints()
	for id := range l.expressions {
		if id == current {
			continue
		}
		name := id
		renamed := lbs.BaseHas(id) || lbs.HasInCategory(id, StructuredMetadataLabel)
		if renamed {
			name = id + DuplicateSuffix
		}
		if renamed && (hints.Extracted(name) || lbs.BaseHas(name) || lbs.HasInCategory(name, StructuredMetadataLabel)) {
			continue
		}
		if hints.ShouldExtract(name) {
			return true
		}
	}
	return false
}

func (l *LogfmtExpressionParser) Process(_ int64, line UnsafeBytes, lbs *LabelsBuilder) (UnsafeBytes, bool) {
	// If there are no expressions, extract common labels
	// and add the suffix "_extracted"
	if len(l.expressions) == 0 {
		return line, false
	}

	if lbs.ParserLabelHints().NoLabels() {
		return line, true
	}

	// alwaysExtract checks whether a key should be extracted regardless of other
	// conditions.
	alwaysExtract := func(key string) bool {
		// Any key that an expression reads from the line should always be extracted.
		for _, orig := range l.origKeys {
			if key == orig {
				return true
			}
		}
		return false
	}

	l.dec.Reset(line.UnsafeData)
	// The decoder retains the line until the next Reset. Reset(nil) drops it, so the parser retains no
	// reference to the line.
	defer l.dec.Reset(nil)
	var current []byte
	for !l.dec.EOL() {
		ok := l.dec.ScanKeyval()
		if !ok {
			// for strict parsing, do not continue on errs
			if l.strict {
				break
			}

			continue
		}

		current = l.dec.Key()
		key, shouldExtract := l.keys.lookup(current, func() (string, bool) {
			sanitized := sanitizeLabelKey(string(current))
			if len(sanitized) == 0 {
				return "", false
			}

			if !alwaysExtract(sanitized) && !lbs.ParserLabelHints().ShouldExtract(sanitized) {
				return "", false
			}
			return sanitized, true
		})
		if !shouldExtract || (!alwaysExtract(key) && lbs.ParserLabelHints().Extracted(key)) {
			continue
		}

		val := l.dec.Value()
		if bytes.ContainsRune(val, utf8.RuneError) {
			val = nil
		}

		// Only extract keys that are the source of an expression, so a line key
		// sharing a renamed label's name can't overwrite it.
		matched := false
		for id, orig := range l.origKeys {
			if key == orig {
				key = id
				matched = true
				break
			}
		}
		if !matched {
			continue
		}

		if _, ok := l.expressions[key]; ok {
			if lbs.BaseHas(key) || lbs.HasInCategory(key, StructuredMetadataLabel) {
				id := key
				key = key + DuplicateSuffix
				if lbs.BaseHas(key) || lbs.HasInCategory(key, StructuredMetadataLabel) || lbs.ParserLabelHints().Extracted(key) || !lbs.ParserLabelHints().ShouldExtract(key) {
					// A label has the final name, or another key of this line or an earlier stage
					// wrote it, or the query does not need it. The next key of the line may still be
					// needed, so stop only when no other name is left to read. A strict parser reads
					// on, because it reports a syntax error anywhere in the line.
					if !l.strict && !l.wantsOtherName(lbs, id) {
						break
					}
					continue
				}
			}

			lbs.Set(ParsedLabel, key, string(val))

			if lbs.ParserLabelHints().AllRequiredExtracted() {
				break
			}
		}
	}

	// Every name of an expression gets a label, empty when the line has no such key. This happens
	// after the loop: an empty label that the loop had set in advance would count as extracted, so
	// it would block a renamed key and make AllRequiredExtracted stop the loop too early. A name
	// that a stream label or structured metadata holds, or that a parser stage already extracted,
	// gets no label. The builder says what a stage extracted, because the hints only grow: they still
	// list a label that a later stage, such as `drop`, deleted.
	for id := range l.expressions {
		if lbs.HasInCategory(id, ParsedLabel) {
			continue
		}
		if !lbs.BaseHas(id) && !lbs.HasInCategory(id, StructuredMetadataLabel) {
			lbs.Set(ParsedLabel, id, "")
		}
	}

	if l.strict && l.dec.Err() != nil {
		lbs.SetErr(errLogfmt, l.dec.Err())
		return line, true
	}

	return line, true
}

// Hints implements Stage.
func (l *LogfmtExpressionParser) Hints() StageHints {
	return StageHints{
		CanModifyLabels: true,
		CanModifyLine:   false,
		ReadsLine:       true,
		// It stops reading the line at an identifier that clashes with a stream label or a
		// structured-metadata key. It stops only when the renamed key is not required or is already
		// extracted. So a clash changes which later keys it extracts.
		ReadsArbitraryLabels: true,
	}
}

func (l *LogfmtExpressionParser) RequiredLabelNames() []string { return []string{} }

type JSONExpressionParser struct {
	ids   []string
	paths [][]string
	keys  parserFieldCache
}

func NewJSONExpressionParser(expressions []LabelExtractionExpr) (*JSONExpressionParser, error) {
	var ids []string
	var paths [][]string
	for _, exp := range expressions {
		path, err := jsonexpr.Parse(exp.Expression, false)
		if err != nil {
			return nil, fmt.Errorf("cannot parse expression [%s]: %w", exp.Expression, err)
		}

		if !model.UTF8Validation.IsValidLabelName(exp.Identifier) {
			return nil, fmt.Errorf("invalid extracted label name '%s'", exp.Identifier)
		}

		ids = append(ids, exp.Identifier)
		paths = append(paths, JSONPathToStrings(path))
	}

	return &JSONExpressionParser{
		ids:   ids,
		paths: paths,
		keys:  parserFieldCache{},
	}, nil
}

func JSONPathToStrings(paths []interface{}) []string {
	stringPaths := make([]string, 0, len(paths))
	for _, p := range paths {
		switch v := p.(type) {
		case int:
			stringPaths = append(stringPaths, fmt.Sprintf("[%d]", v))
		case string:
			stringPaths = append(stringPaths, v)
		}
	}
	return stringPaths
}

func (j *JSONExpressionParser) Process(_ int64, line UnsafeBytes, lbs *LabelsBuilder) (UnsafeBytes, bool) {
	if len(line.UnsafeData) == 0 || lbs.ParserLabelHints().NoLabels() {
		return line, true
	}

	// Check that the line starts correctly
	// the parser will pass an error if other
	// parts of the line are malformed
	if !isValidJSONStart(line.UnsafeData) {
		lbs.SetErr(errJSON, nil)
		return line, true
	}

	var matches int
	jsonparser.EachKey(line.UnsafeData, func(idx int, data []byte, typ jsonparser.ValueType, err error) {
		if err != nil {
			lbs.SetErr(errJSON, err)
			return
		}

		identifier := j.ids[idx]
		key, _ := j.keys.lookup(unsafeGetBytes(identifier), func() (string, bool) {
			return identifier, true
		})

		if lbs.BaseHas(key) || lbs.HasInCategory(key, StructuredMetadataLabel) {
			key = key + DuplicateSuffix
			// A renamed key never overwrites a label that has the final name, or a value that
			// something already wrote under it, be it an earlier key of this expression or an
			// earlier stage. Only a name that the expression lists overwrites, so a listed literal
			// key wins over a renamed key in any order (mirrors LogfmtExpressionParser).
			if lbs.BaseHas(key) || lbs.HasInCategory(key, StructuredMetadataLabel) || lbs.ParserLabelHints().Extracted(key) || !lbs.ParserLabelHints().ShouldExtract(key) {
				return
			}
		}

		switch typ {
		case jsonparser.Null:
			lbs.Set(ParsedLabel, key, "")
		case jsonparser.Object:
			lbs.Set(ParsedLabel, key, string(data))
		default:
			lbs.Set(ParsedLabel, key, unescapeJSONString(data))
		}

		matches++
	}, j.paths...)

	// Ensure there's a label for every value
	if matches < len(j.ids) {
		for _, id := range j.ids {
			if _, ok := lbs.Get(id); !ok {
				lbs.Set(ParsedLabel, id, "")
			}
		}
	}

	return line, true
}

func isValidJSONStart(data []byte) bool {
	switch data[0] {
	case '"', '{', '[':
		return true
	default:
		return false
	}
}

// Hints implements Stage.
func (j *JSONExpressionParser) Hints() StageHints {
	return StageHints{
		CanModifyLabels: true,
		CanModifyLine:   false,
		ReadsLine:       true,
		// It writes an empty label for an identifier that the line lacks, unless a label of that
		// name exists. RequiredLabelNames does not list the identifiers.
		ReadsArbitraryLabels: true,
	}
}

func (j *JSONExpressionParser) RequiredLabelNames() []string { return []string{} }

type UnpackParser struct {
	lbsBuffer []string
	keys      parserFieldCache
}

// NewUnpackParser creates a new unpack stage.
// The unpack stage will parse a json log line as map[string]string where each key will be translated into labels.
// A special key _entry will also be used to replace the original log line. This is to be used in conjunction with Promtail pack stage.
// see https://grafana.com/docs/loki/latest/clients/promtail/stages/pack/
func NewUnpackParser() *UnpackParser {
	return &UnpackParser{
		lbsBuffer: make([]string, 0, 16),
		keys:      parserFieldCache{},
	}
}

// Hints implements Stage.
func (u *UnpackParser) Hints() StageHints {
	return StageHints{
		// It turns the string-valued fields of a packed object into labels. It sets __error__ when
		// the line is not a JSON object.
		CanModifyLabels: true,
		// It replaces the line with the _entry value when the line carries one. It leaves the line
		// alone when the query needs no parsed label.
		CanModifyLine:        true,
		ReadsLine:            true,
		ReadsArbitraryLabels: false,
	}
}

func (UnpackParser) RequiredLabelNames() []string { return []string{} }

func (u *UnpackParser) Process(_ int64, line UnsafeBytes, lbs *LabelsBuilder) (UnsafeBytes, bool) {
	if len(line.UnsafeData) == 0 || lbs.ParserLabelHints().NoLabels() {
		return line, true
	}

	// we only care about object and values.
	if line.UnsafeData[0] != '{' {
		lbs.SetErr(errJSON, errUnexpectedJSONObject)
		return line, true
	}

	u.lbsBuffer = u.lbsBuffer[:0]
	entry, err := u.unpack(line.UnsafeData, lbs)
	if err != nil {
		if errors.Is(err, errLabelDoesNotMatch) {
			return UnsafeBytes{UnsafeData: entry}, false
		}
		lbs.SetErr(errJSON, err)
		return line, true
	}

	return UnsafeBytes{UnsafeData: entry}, true
}

func (u *UnpackParser) unpack(entry []byte, lbs *LabelsBuilder) ([]byte, error) {
	var isPacked bool
	err := jsonparser.ObjectEach(entry, func(key, value []byte, typ jsonparser.ValueType, _ int) error {
		switch typ {
		case jsonparser.String:
			if unsafeGetString(key) == logqlerr.PackedEntryKey {
				// Inlined bytes escape to save allocs
				var stackbuf [unescapeStackBufSize]byte // stack-allocated array for allocation-free unescaping of small strings
				bU, err := jsonparser.Unescape(value, stackbuf[:])
				if err != nil {
					return err
				}

				entry = bU
				isPacked = true
				return nil
			}

			key, shouldExtract := u.keys.get(key, lbs.ParserLabelHints(), func() (string, bool) {
				return string(key), true
			})
			if !shouldExtract {
				return nil
			}

			if lbs.BaseHas(key) || lbs.HasInCategory(key, StructuredMetadataLabel) {
				key = key + DuplicateSuffix
				// A parsed value never replaces a label that has the final name.
				if lbs.BaseHas(key) || lbs.HasInCategory(key, StructuredMetadataLabel) {
					return nil
				}
			}

			if !lbs.ParserLabelHints().ShouldExtract(key) || lbs.ParserLabelHints().Extracted(key) {
				return nil
			}

			// append to the buffer of labels
			u.lbsBuffer = append(u.lbsBuffer, sanitizeLabelKey(key), unescapeJSONString(value))
		default:
			return nil
		}

		return nil
	})

	if err != nil {
		return nil, err
	}

	// flush the buffer if we found a packed entry.
	if isPacked {
		for i := 0; i < len(u.lbsBuffer); i = i + 2 {
			// The buffer can hold the same name twice, e.g. a key and a colliding key renamed to it.
			// The first key wins, as in the other line parsers, and a name that an earlier stage wrote
			// stays. A line parser never overwrites a label that something already wrote.
			if lbs.ParserLabelHints().Extracted(u.lbsBuffer[i]) {
				continue
			}
			lbs.Set(ParsedLabel, u.lbsBuffer[i], u.lbsBuffer[i+1])
			if !lbs.LabelFilterHints().ShouldContinueParsingLine(u.lbsBuffer[i], lbs) {
				return entry, errLabelDoesNotMatch
			}
		}
	}
	return entry, nil
}
