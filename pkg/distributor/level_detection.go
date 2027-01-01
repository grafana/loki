package distributor

import "github.com/grafana/loki/v3/pkg/util/constants"

// leftWordDelims is a lookup table for characters that precede a potential match.
//
// Colons are excluded as these indicate a tuple such as misc:error where
// the level is not a separate word.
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

// rightWordDelims is a lookup table for characters that follow a potential match.
//
// Colons are allowed here to support "level:" prefix patterns such as "debug: message".
// Equals and quotes are allowed to match key=value and key="value".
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

func isLeftWordDelim(c byte) bool {
	return leftWordDelims[c]
}

// levelAliases is the source of truth for what aliases map to a given log level.
// These are case-insensitive.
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

// stateMachine describes a state machine with states ∈ [0,256).
// Each character in a log line causes a transition in the state machine.
// - State 0 (noMatchState) describes the state in which we haven't yet found a left delimiter.
// - State 1 (startState) describes the state in which we have just found a left delimiter, which we denote ^.
// - After that come states for prefixes of the level aliases - eg ^i, ^in, ^inf, ^info for "info".
// - Finally are the states for terminal states - eg ^info$ where $ denotes a right delimiter.
// - transitions[currentStateID][character] gives the state transitioned to after reading a character.
// - terminalOutputs contains the output for each terminal state.
// - firstTerminalState is the lowest terminal state, used for cheaply checking whether a state is terminal.
// - transitions and terminalOutputs are fixed size arrays to make access cheap.
type stateMachine struct {
	transitions        [256][256]uint8
	terminalOutputs    [256]string
	firstTerminalState uint8
}

const (
	// noMatchState is the "" state. It must be zero so that unset transitions lead to it.
	noMatchState uint8 = 0
	// startState is the "^" state.
	startState uint8 = 1
)

var states = buildStateMachine()

func buildStateMachine() stateMachine {
	const START = '^'
	const END = '$'
	var table stateMachine
	ids := map[string]uint8{"": noMatchState, string(START): startState}
	var idFor = func(name string) uint8 {
		id, ok := ids[name]
		if !ok {
			id = uint8(len(ids))
			ids[name] = id
		}
		return id
	}
	var addTransition = func(from string, char uint8) {
		fromID, toID := idFor(from), idFor(from+string(char))
		table.transitions[fromID][char] = toID
		table.transitions[fromID][char&^0x20] = toID // upper case
	}

	// Add transitions within a word.
	// For example, for "info" we have ^ -> ^i -> ^in -> ^inf -> ^info.
	for alias := range levelAliases {
		currentState := string(START)
		for i := 0; i < len(alias); i++ {
			addTransition(currentState, alias[i])
			currentState += string(alias[i])
		}
	}
	table.firstTerminalState = uint8(len(ids))

	// Add terminal transitions.
	// For example, for "info" we have ^info -> ^info$.
	for alias, level := range levelAliases {
		fromID := idFor(string(START) + alias)
		toID := idFor(string(START) + alias + string(END))
		for delim, isDelim := range rightWordDelims {
			if isDelim {
				table.terminalOutputs[toID] = level
				table.transitions[fromID][delim] = toID
			}
		}
	}

	return table
}

// detectLevelFromLogLine returns the first level in the log line.
// It is zero-allocation.
func detectLevelFromLogLine(s string) string {
	currentStateID := startState // the start of the line counts as a left delimiter
	for i := 0; i < len(s); i++ {
		next := states.transitions[currentStateID][s[i]]
		if next >= states.firstTerminalState {
			return states.terminalOutputs[next]
		}
		if next != noMatchState {
			currentStateID = next
			continue
		}

		for i < len(s) && !isLeftWordDelim(s[i]) {
			i++
		}
		currentStateID = startState
	}

	// The end of the line counts as a right delimiter
	if level := states.terminalOutputs[states.transitions[currentStateID][' ']]; level != "" {
		return level
	}
	return constants.LogLevelUnknown
}
