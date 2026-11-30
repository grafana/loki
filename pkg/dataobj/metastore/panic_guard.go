package metastore

import (
	"fmt"
	"runtime/debug"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"

	serverutil "github.com/grafana/loki/v3/pkg/util/server"
)

// recoverPanic turns a panic of the calling goroutine into *err. Defer it as the first statement of
// a goroutine that has no caller to recover. The goroutines that read index objects need it, because
// a corrupt object can make a decoder panic, and the panic would end the process.
//
// what names the step in the error, as in "opening a postings section".
func recoverPanic(logger log.Logger, what string, err *error) {
	if panicked := recover(); panicked != nil {
		serverutil.RecordPanic()
		level.Error(logger).Log("msg", "panic "+what, "panic", panicked, "stack", string(debug.Stack()))
		*err = fmt.Errorf("panic %s: %v", what, panicked)
	}
}
