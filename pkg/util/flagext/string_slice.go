package flagext

import "strings"

// RepeatableStringSlice replaces the configured list on the first occurrence
// of a flag and appends subsequent comma-separated values in argument order.
type RepeatableStringSlice struct {
	dst  *[]string
	seen bool
}

func NewRepeatableStringSlice(dst *[]string) *RepeatableStringSlice {
	return &RepeatableStringSlice{dst: dst}
}

// FlagTarget exposes the config field to the documentation generator.
func (v *RepeatableStringSlice) FlagTarget() any { return v.dst }

// ResetParse starts a new pass without changing the list if the flag is absent.
func (v *RepeatableStringSlice) ResetParse() { v.seen = false }

func (v *RepeatableStringSlice) String() string {
	if v.dst == nil {
		return ""
	}
	return strings.Join(*v.dst, ",")
}

func (v *RepeatableStringSlice) Set(s string) error {
	var values []string
	for item := range strings.SplitSeq(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			values = append(values, item)
		}
	}
	// An explicitly empty list clears even earlier occurrences of the flag.
	if !v.seen || len(values) == 0 {
		*v.dst = values
	} else {
		*v.dst = append(*v.dst, values...)
	}
	v.seen = true
	return nil
}
