package distributor

import "github.com/grafana/loki/v3/pkg/util/constants"

// Lookup tables for isLeftWordDelim and isRightWordDelim.
var leftWordDelims = [256]bool{
	' ':  true,
	'\t': true,
	'\n': true,
	'[':  true,
	'(':  true,
	'{':  true,
	'"':  true,
	'\'': true,
	'=':  true,
	'|':  true,
}
var rightWordDelims = [256]bool{
	' ':  true,
	'\t': true,
	'\n': true,
	'[':  true,
	']':  true,
	'(':  true,
	')':  true,
	'{':  true,
	'}':  true,
	':':  true,
	',':  true,
	'!':  true,
	'"':  true,
	'\'': true,
	'=':  true,
	'|':  true,
}

// isLeftWordDelim checks the character to the left of a potential match.
// Colons are excluded as these indicate a tuple such as misc:error where
// the level is not a separate word.
func isLeftWordDelim(c byte) bool {
	return leftWordDelims[c]
}

// isRightWordDelim checks the character to the right of a potential match.
// Colons are allowed here to support "level:" prefix patterns such as
// "debug: message". Equals and quotes are allowed to match key=value and
// key="value".
func isRightWordDelim(c byte) bool {
	return rightWordDelims[c]
}

var levelAliases = map[string]string{
	constants.LogLevelCritical: constants.LogLevelCritical,
	constants.LogLevelDebug:    constants.LogLevelDebug,
	"dbg":                      constants.LogLevelDebug,
	constants.LogLevelError:    constants.LogLevelError,
	"err":                      constants.LogLevelError,
	constants.LogLevelFatal:    constants.LogLevelFatal,
	"ftl":                      constants.LogLevelFatal,
	constants.LogLevelInfo:     constants.LogLevelInfo,
	"inf":                      constants.LogLevelInfo,
	constants.LogLevelTrace:    constants.LogLevelTrace,
	"trc":                      constants.LogLevelTrace,
	constants.LogLevelWarn:     constants.LogLevelWarn,
	"warning":                  constants.LogLevelWarn,
	"wrn":                      constants.LogLevelWarn,
}

type state struct {
	transitions [256]uint8 // noMatchState if there is no transition
	terminalFor string     // "" if state isn't terminal
}

const START = '^'

const (
	// noMatchState is the "" state. It must be zero so that unset transitions
	// lead to it.
	noMatchState uint8 = 0
	// startState is the "^" state.
	startState uint8 = 1
)

var states = getStateTable()

func getStateTable() []state {
	ids := map[string]uint8{"": noMatchState, string(START): startState}
	table := make([]state, len(ids))
	var idFor = func(name string) uint8 {
		id, ok := ids[name]
		if !ok {
			id = uint8(len(table))
			ids[name] = id
			table = append(table, state{})
		}
		return id
	}
	var addTransition = func(from string, char uint8) {
		fromID, toID := idFor(from), idFor(from+string(char))
		table[fromID].transitions[char] = toID
	}
	var addTerminalNode = func(node string, output string) {
		id := idFor(node)
		table[id].terminalFor = output
	}

	addTransition("", START)
	for alias, level := range levelAliases {
		currentState := "^"
		aliasRunes := []uint8(alias)
		for i := 0; i < len(alias); i++ {
			addTransition(currentState, aliasRunes[i])
			currentState += string(aliasRunes[i])
		}
		addTerminalNode(currentState, level)
	}
	return table
}

// detectLevelFromLogLine returns the first level in the log line.
// It is zero-allocation.
func detectLevelFromLogLine(s string) string {
	currentStateID := startState
	for i := 0; i < len(s); i++ {
		if currentStateID == noMatchState {
			for i < len(s) && !isLeftWordDelim(s[i]) {
				i++
			}
			if i == len(s) {
				break
			}
			if isLeftWordDelim(s[i]) {
				currentStateID = startState
				continue
			}
		}

		currentState := &states[currentStateID]
		next := currentState.transitions[s[i]|0x20]
		if next != noMatchState {
			currentStateID = next
			continue
		}

		if currentState.terminalFor != "" {
			if isRightWordDelim(s[i]) {
				return currentState.terminalFor
			}
		}

		if isLeftWordDelim(s[i]) {
			currentStateID = startState
			continue
		} else {
			currentStateID = noMatchState
			continue
		}

	}

	currentState := &states[currentStateID]
	if currentState.terminalFor != "" {
		return currentState.terminalFor
	}
	return constants.LogLevelUnknown
}
