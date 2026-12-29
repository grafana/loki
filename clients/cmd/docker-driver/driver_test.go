package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/moby/moby/v2/daemon/logger"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/clients/cmd/docker-driver/logdriver"
)

type stubLogger struct {
	mu     sync.Mutex
	closed int
}

func (s *stubLogger) Log(*logger.Message) error { return nil }
func (s *stubLogger) Name() string              { return "stub" }
func (s *stubLogger) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed++
	return nil
}

func (s *stubLogger) closeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

type stubReadLogger struct {
	stubLogger
	lines []string
}

func (s *stubReadLogger) ReadLogs(_ context.Context, _ logger.ReadConfig) *logger.LogWatcher {
	w := logger.NewLogWatcher()
	go func() {
		defer close(w.Msg)
		for _, line := range s.lines {
			w.Msg <- &logger.Message{
				Line:      []byte(line),
				Source:    "stdout",
				Timestamp: time.Unix(0, 1),
			}
		}
	}()
	return w
}

type stubStream struct {
	io.Reader
	mu     sync.Mutex
	closed int
}

func (s *stubStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed++
	return nil
}

func TestStopLoggingClearsIdx(t *testing.T) {
	t.Run("default removes idx entry and folder", func(t *testing.T) {
		d := newDriver(log.NewNopLogger())
		folder := filepath.Join(t.TempDir(), "container-1")
		require.NoError(t, os.MkdirAll(folder, 0o750))

		file := "/tmp/container-1.fifo"
		lokil := &stubLogger{}
		jsonl := &stubLogger{}
		lf := &logPair{
			jsonl:    jsonl,
			lokil:    lokil,
			stream:   &stubStream{Reader: bytes.NewReader(nil)},
			info:     logger.Info{ContainerID: "container-1"},
			logger:   log.NewNopLogger(),
			folder:   folder,
			keepFile: false,
		}
		d.logs[file] = lf
		d.idx[lf.info.ContainerID] = lf

		d.StopLogging(file)

		require.Empty(t, d.logs)
		require.Empty(t, d.idx)
		require.Equal(t, 1, lokil.closeCount())
		require.Equal(t, 1, jsonl.closeCount())
		_, err := os.Stat(folder)
		require.True(t, os.IsNotExist(err))

		_, err = d.ReadLogs(logger.Info{ContainerID: "container-1"}, logger.ReadConfig{})
		require.Error(t, err)
	})

	t.Run("no-file removes idx entry even when keep-file is true", func(t *testing.T) {
		d := newDriver(log.NewNopLogger())
		file := "/tmp/container-2.fifo"
		lf := &logPair{
			lokil:    &stubLogger{},
			stream:   &stubStream{Reader: bytes.NewReader(nil)},
			info:     logger.Info{ContainerID: "container-2"},
			logger:   log.NewNopLogger(),
			keepFile: true,
		}
		d.logs[file] = lf
		d.idx[lf.info.ContainerID] = lf

		d.StopLogging(file)

		require.Empty(t, d.logs)
		require.Empty(t, d.idx)
	})

	t.Run("keep-file retains only json logger for ReadLogs", func(t *testing.T) {
		d := newDriver(log.NewNopLogger())
		folder := filepath.Join(t.TempDir(), "container-3")
		require.NoError(t, os.MkdirAll(folder, 0o750))

		file := "/tmp/container-3.fifo"
		lokil := &stubLogger{}
		jsonl := &stubReadLogger{lines: []string{"retained line"}}
		lf := &logPair{
			jsonl:    jsonl,
			lokil:    lokil,
			stream:   &stubStream{Reader: bytes.NewReader(nil)},
			info:     logger.Info{ContainerID: "container-3", ContainerEnv: []string{"BIG=VALUE"}},
			logger:   log.NewNopLogger(),
			folder:   folder,
			keepFile: true,
		}
		d.logs[file] = lf
		d.idx[lf.info.ContainerID] = lf

		d.StopLogging(file)

		require.Empty(t, d.logs)
		retained, exists := d.idx["container-3"]
		require.True(t, exists)
		require.Nil(t, retained.lokil, "loki logger must be released after StopLogging")
		require.Nil(t, retained.stream, "fifo stream must be released after StopLogging")
		require.Nil(t, retained.info.ContainerEnv, "container metadata must be released after StopLogging")
		require.Empty(t, retained.info.ContainerID)
		require.Nil(t, retained.logger)
		require.Empty(t, retained.folder)
		require.NotNil(t, retained.jsonl)
		_, err := os.Stat(folder)
		require.NoError(t, err)

		rc, err := d.ReadLogs(logger.Info{ContainerID: "container-3"}, logger.ReadConfig{})
		require.NoError(t, err)
		defer func() { _ = rc.Close() }()

		var entry logdriver.LogEntry
		require.NoError(t, logdriver.NewLogEntryDecoder(rc).Decode(&entry))
		require.Equal(t, "retained line", string(entry.Line))
	})

	t.Run("stopping older stream does not remove newer stream idx entry", func(t *testing.T) {
		d := newDriver(log.NewNopLogger())
		oldFile := "/tmp/container-4-old.fifo"
		newFile := "/tmp/container-4-new.fifo"
		oldPair := &logPair{
			lokil:  &stubLogger{},
			stream: &stubStream{Reader: bytes.NewReader(nil)},
			info:   logger.Info{ContainerID: "container-4"},
			logger: log.NewNopLogger(),
		}
		newPair := &logPair{
			lokil:  &stubLogger{},
			stream: &stubStream{Reader: bytes.NewReader(nil)},
			info:   logger.Info{ContainerID: "container-4"},
			logger: log.NewNopLogger(),
		}
		d.logs[oldFile] = oldPair
		d.logs[newFile] = newPair
		d.idx["container-4"] = newPair

		d.StopLogging(oldFile)

		require.NotContains(t, d.logs, oldFile)
		require.Contains(t, d.logs, newFile)
		require.Same(t, newPair, d.idx["container-4"])
	})
}

func TestStartLoggingStopLoggingShortLivedContainers(t *testing.T) {
	d := newDriver(log.NewNopLogger())
	dir := t.TempDir()
	baseGoroutines := runtime.NumGoroutine()

	for i := range 20 {
		fifoPath := filepath.Join(dir, "c"+string(rune('a'+i))+".fifo")
		require.NoError(t, syscall.Mkfifo(fifoPath, 0o600))

		// Keep a writer open briefly so OpenFifo(O_RDONLY) does not block.
		writerCh := make(chan *os.File, 1)
		go func(p string) {
			f, err := os.OpenFile(p, os.O_WRONLY, 0)
			if err == nil {
				writerCh <- f
			}
		}(fifoPath)

		info := logger.Info{
			ContainerID: "short-" + string(rune('a'+i)),
			Config: map[string]string{
				"loki-url": "http://127.0.0.1:1",
				"no-file":  "true",
			},
		}
		require.NoError(t, d.StartLogging(fifoPath, info))
		wf := <-writerCh
		d.StopLogging(fifoPath)
		_ = wf.Close()
	}

	require.Empty(t, d.logs)
	require.Empty(t, d.idx)
	waitForGoroutines(t, baseGoroutines, "goroutines leaked after short-lived containers stopped")
}

func waitForGoroutines(t *testing.T, want int, msg string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > want && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > want {
		buf := make([]byte, 1<<16)
		n := runtime.Stack(buf, true)
		t.Fatalf("%s: got %d goroutines, want <= %d\n%s", msg, got, want, buf[:n])
	}
}

func TestStopLoggingAndReadLogsConcurrent(t *testing.T) {
	d := newDriver(log.NewNopLogger())
	const n = 20

	var wg sync.WaitGroup
	for i := range n {
		id := "race-" + string(rune('a'+i))
		file := filepath.Join(t.TempDir(), id+".fifo")
		lf := &logPair{
			jsonl:    &stubReadLogger{lines: []string{"line"}},
			lokil:    &stubLogger{},
			stream:   &stubStream{Reader: bytes.NewReader(nil)},
			info:     logger.Info{ContainerID: id},
			logger:   log.NewNopLogger(),
			folder:   filepath.Join(t.TempDir(), id),
			keepFile: i%2 == 0,
		}
		d.mu.Lock()
		d.logs[file] = lf
		d.idx[id] = lf
		d.mu.Unlock()

		wg.Add(2)
		go func(f string) {
			defer wg.Done()
			d.StopLogging(f)
		}(file)
		go func(containerID string) {
			defer wg.Done()
			rc, err := d.ReadLogs(logger.Info{ContainerID: containerID}, logger.ReadConfig{})
			if err == nil {
				_, _ = io.ReadAll(rc)
				_ = rc.Close()
			}
		}(id)
	}
	wg.Wait()

	require.Empty(t, d.logs)
	for i := range n {
		id := "race-" + string(rune('a'+i))
		_, exists := d.idx[id]
		if i%2 == 0 {
			require.True(t, exists)
			require.Nil(t, d.idx[id].lokil)
			require.Nil(t, d.idx[id].stream)
		} else {
			require.False(t, exists)
		}
	}
}

func TestStartLoggingOpenFifoErrorStopsLokiClient(t *testing.T) {
	d := newDriver(log.NewNopLogger())
	baseGoroutines := runtime.NumGoroutine()

	missingFIFO := filepath.Join(t.TempDir(), "does-not-exist", "log.fifo")
	err := d.StartLogging(missingFIFO, logger.Info{
		ContainerID: "bad-fifo",
		Config: map[string]string{
			"loki-url": "http://127.0.0.1:1",
			"no-file":  "true",
		},
	})
	require.Error(t, err)
	waitForGoroutines(t, baseGoroutines, "StartLogging leaked Loki client goroutine on OpenFifo failure")
}
