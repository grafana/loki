package log

import (
	"bytes"
	"errors"
	"fmt"
	"net"
)

var (
	// ErrMACFilterInvalidPattern is returned when the provided MAC address pattern cannot be parsed.
	ErrMACFilterInvalidPattern = errors.New("mac: invalid pattern")
	// ErrMACFilterInvalidOperation is returned when an unsupported line match operator is used.
	ErrMACFilterInvalidOperation = errors.New("mac: invalid operation")
)

// MACLineFilter implements Filterer and Stage for mac("<address>") line filters.
type MACLineFilter struct {
	mac *macFilter
	ty  LineMatchType
}

// NewMACLineFilter constructs a MAC address filter as a LineFilter.
func NewMACLineFilter(pattern string, ty LineMatchType) (*MACLineFilter, error) {
	switch ty {
	case LineMatchEqual, LineMatchNotEqual:
	default:
		return nil, ErrMACFilterInvalidOperation
	}

	mac, err := newMACFilter(pattern)
	if err != nil {
		return nil, err
	}
	return &MACLineFilter{
		mac: mac,
		ty:  ty,
	}, nil
}

// Filter implements Filterer.
func (f *MACLineFilter) Filter(line []byte) bool {
	matched := f.mac.filter(line)
	if f.ty == LineMatchNotEqual {
		return !matched
	}
	return matched
}

// ToStage implements Filterer.
func (f *MACLineFilter) ToStage() Stage {
	return f
}

// Process implements Stage.
func (f *MACLineFilter) Process(_ int64, line UnsafeBytes, _ *LabelsBuilder) (UnsafeBytes, bool) {
	return line, f.Filter(line.UnsafeData)
}

// Hints implements Stage.
func (f *MACLineFilter) Hints() StageHints {
	return StageHints{
		CanModifyLabels:      false,
		CanModifyLine:        false,
		ReadsLine:            true,
		ReadsArbitraryLabels: false,
	}
}

// RequiredLabelNames implements Stage.
func (f *MACLineFilter) RequiredLabelNames() []string {
	return []string{}
}

// MACLabelFilter implements LabelFilterer for mac("<address>") label filters.
type MACLabelFilter struct {
	mac      *macFilter
	Ty       LabelFilterType
	Label    string
	patError error
	Pattern  string
}

// NewMACLabelFilter constructs a MAC address filter as a label filter for the given label.
func NewMACLabelFilter(pattern, label string, ty LabelFilterType) *MACLabelFilter {
	mac, err := newMACFilter(pattern)
	return &MACLabelFilter{
		mac:      mac,
		Label:    label,
		Ty:       ty,
		patError: err,
		Pattern:  pattern,
	}
}

// Process implements Stage.
func (f *MACLabelFilter) Process(_ int64, line UnsafeBytes, lbs *LabelsBuilder) (UnsafeBytes, bool) {
	input, ok := lbs.Get(f.Label)
	if !ok || f.mac == nil {
		return line, false
	}

	matched := f.mac.filter([]byte(input))
	switch f.Ty {
	case LabelFilterEqual:
		return line, matched
	case LabelFilterNotEqual:
		return line, !matched
	default:
		return line, false
	}
}

// Hints implements Stage.
func (f *MACLabelFilter) Hints() StageHints {
	return StageHints{
		CanModifyLabels:      false,
		ReadsErrorLabel:      false,
		CanModifyLine:        false,
		ReadsLine:            false,
		ReadsArbitraryLabels: false,
	}
}

func (f *MACLabelFilter) isLabelFilterer() {}

// RequiredLabelNames implements Stage.
func (f *MACLabelFilter) RequiredLabelNames() []string {
	return []string{f.Label}
}

// PatternError returns any pattern parse error so LabelFilterExpr.Stage() can report a 400 error.
func (f *MACLabelFilter) PatternError() error {
	return f.patError
}

// String implements fmt.Stringer and LabelFilterer.
func (f *MACLabelFilter) String() string {
	eq := "="
	if f.Ty == LabelFilterNotEqual {
		eq = LabelFilterNotEqual.String()
	}
	return fmt.Sprintf("%s%smac(%q)", f.Label, eq, f.Pattern)
}

type macFilter struct {
	target net.HardwareAddr
}

func newMACFilter(pattern string) (*macFilter, error) {
	hw, err := net.ParseMAC(pattern)
	if err != nil || len(hw) != 6 {
		return nil, ErrMACFilterInvalidPattern
	}
	return &macFilter{target: hw}, nil
}

// filter scans line for MAC-shaped tokens in colon, hyphen, or Cisco dot notation
// and returns true if any token normalizes to the target MAC address.
func (f *macFilter) filter(line []byte) bool {
	n := len(line)
	i := 0
	for i < n {
		if !isMACTokenChar(line[i]) {
			i++
			continue
		}

		start := i
		for i < n && isMACTokenChar(line[i]) {
			i++
		}
		tok := trimNonHex(line[start:i])
		// Shortest valid 48-bit MAC (Cisco dot notation) is 14 bytes (e.g. d094.62f8.eb33);
		// longest (colon/hyphen) is 17 bytes (e.g. d0:94:62:f8:eb:33).
		if len(tok) < 14 || len(tok) > 17 {
			continue
		}
		if hw, err := net.ParseMAC(string(tok)); err == nil && bytes.Equal(hw, f.target) {
			return true
		}
	}
	return false
}

func isMACTokenChar(b byte) bool {
	return isHexChar(b) || b == ':' || b == '-' || b == '.'
}

func isHexChar(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func trimNonHex(b []byte) []byte {
	for len(b) > 0 && !isHexChar(b[0]) {
		b = b[1:]
	}
	for len(b) > 0 && !isHexChar(b[len(b)-1]) {
		b = b[:len(b)-1]
	}
	return b
}
