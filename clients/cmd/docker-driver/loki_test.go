package main

import (
	"runtime"
	"testing"
	"time"

	"github.com/moby/moby/v2/daemon/logger"
	"github.com/stretchr/testify/require"

	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

func Test_loki_LogWhenClosed(t *testing.T) {
	l, err := New(logger.Info{
		Config: map[string]string{
			"loki-url": "http://localhost:3000",
		},
	}, util_log.Logger)
	require.Nil(t, err)
	msg := logger.NewMessage()
	msg.Line = []byte(`foo`)
	msg.Timestamp = time.Now()
	require.Nil(t, l.Log(msg))
	require.Nil(t, l.Close())
	require.NotNil(t, l.Log(msg))
}

func TestNewStopsClientOnPipelineError(t *testing.T) {
	baseGoroutines := runtime.NumGoroutine()

	l, err := New(logger.Info{
		Config: map[string]string{
			"loki-url":             "http://127.0.0.1:1",
			"loki-pipeline-stages": "- unknown_stage: {}",
		},
	}, util_log.Logger)
	require.Error(t, err)
	require.Nil(t, l)
	waitForGoroutines(t, baseGoroutines, "New leaked Loki client goroutine on pipeline error")
}
