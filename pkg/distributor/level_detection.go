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
	transitions map[uint8]string
	terminalFor string // "" if state isn't terminal
}

const START = '^'

var states = getStateMap()

func getStateMap() map[string]state {
	stateMap := map[string]state{}
	var addTransition = func(from string, char uint8) {
		existingState, ok := stateMap[from]
		if !ok {
			stateMap[from] = state{map[uint8]string{char: from + string(char)}, ""}
		} else {
			existingState.transitions[char] = from + string(char)
		}
	}
	var addTerminalNode = func(node string, output string) {
		existingState, ok := stateMap[node]
		if !ok {
			stateMap[node] = state{map[uint8]string{}, output}
		} else {
			existingState.terminalFor = output
			stateMap[node] = existingState
		}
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
	return stateMap
}

// detectLevelFromLogLine returns the first level in the log line.
// It is zero-allocation.
func detectLevelFromLogLine(s string) string {
	currentStateName := string(START)
	for i := range s {
		if currentStateName == "" {
			if isLeftWordDelim(s[i]) {
				currentStateName = string(START)
				continue
			}
		}

		currentState := states[currentStateName]
		next, ok := currentState.transitions[s[i]|0x20]
		if ok {
			currentStateName = next
			continue
		}

		if currentState.terminalFor != "" {
			if isRightWordDelim(s[i]) {
				return currentState.terminalFor
			}
		}

		if isLeftWordDelim(s[i]) {
			currentStateName = string(START)
			continue
		} else {
			currentStateName = ""
			continue
		}

	}

	currentState := states[currentStateName]
	if currentState.terminalFor != "" {
		return currentState.terminalFor
	}
	return constants.LogLevelUnknown
}
