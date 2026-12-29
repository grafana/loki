package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/alecthomas/kingpin/v2"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logcli/client"
)

var errFormatWrite = errors.New("write failed")

type failingFormatWriter struct{}

func (failingFormatWriter) Write([]byte) (int, error) {
	return 0, errFormatWrite
}

func TestFormatLogQLWriteError(t *testing.T) {
	query := strings.NewReader(`{app="test"}`)

	err := formatLogQL(query, failingFormatWriter{})

	require.ErrorIs(t, err, errFormatWrite)
}

func TestQueryClientServerName(t *testing.T) {
	for name, tc := range map[string]struct {
		addr     string
		expected string
	}{
		"hostname":                {addr: "https://loki.example.com", expected: "loki.example.com"},
		"hostname with port":      {addr: "https://loki.example.com:3100", expected: "loki.example.com"},
		"IPv4 with port":          {addr: "https://10.0.0.1:3100", expected: "10.0.0.1"},
		"IPv6 without port":       {addr: "https://[2001:db8::1]", expected: "2001:db8::1"},
		"IPv6 with port":          {addr: "https://[2001:db8::1]:3100", expected: "2001:db8::1"},
		"IPv6 loopback with port": {addr: "https://[::1]:3100", expected: "::1"},
	} {
		t.Run(name, func(t *testing.T) {
			app := kingpin.New("logcli", "")
			c := newQueryClient(app).(*client.DefaultClient)
			app.Command("test", "")

			_, err := app.Parse([]string{"--addr", tc.addr, "test"})
			require.NoError(t, err)
			require.Equal(t, tc.expected, c.TLSConfig.ServerName)
		})
	}
}
