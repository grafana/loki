package flagext

import "flag"

// ExperimentalPrefix starts the description of every experimental flag.
const ExperimentalPrefix = "Experimental: "

// RegisterExperimental registers the flags that register adds, with
// [ExperimentalPrefix] at the start of each description.
//
// Use it for a config type that stable features also use. The type cannot
// carry the prefix itself, so the owner of an experimental feature adds it at
// the call site. Each flag keeps its name, its value and its default.
func RegisterExperimental(fs *flag.FlagSet, register func(*flag.FlagSet)) {
	scratch := flag.NewFlagSet("", flag.ContinueOnError)
	register(scratch)
	scratch.VisitAll(func(f *flag.Flag) {
		fs.Var(f.Value, f.Name, ExperimentalPrefix+f.Usage)
	})
}
