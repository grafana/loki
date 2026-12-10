package bucket

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/storage/bucket/filesystem"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client/hedging"
)

func TestHedgedReadsBucket(t *testing.T) {
	ctx := context.Background()

	// newBuckets returns a plain and a hedged bucket that hold different contents under the same
	// name, so a read shows which bucket served it.
	newBuckets := func(t *testing.T) (plain, hedged *objstore.InMemBucket, b objstore.Bucket) {
		t.Helper()
		plain, hedged = objstore.NewInMemBucket(), objstore.NewInMemBucket()
		require.NoError(t, plain.Upload(ctx, "obj", strings.NewReader("plain")))
		require.NoError(t, hedged.Upload(ctx, "obj", strings.NewReader("hedged-contents")))
		return plain, hedged, &hedgedReadsBucket{Bucket: plain, hedged: hedged}
	}
	readAll := func(t *testing.T, rc io.ReadCloser, err error) string {
		t.Helper()
		require.NoError(t, err)
		defer rc.Close()
		data, err := io.ReadAll(rc)
		require.NoError(t, err)
		return string(data)
	}

	t.Run("sends Get, GetRange and Attributes to the hedged bucket", func(t *testing.T) {
		_, _, b := newBuckets(t)

		rc, err := b.Get(ctx, "obj")
		require.Equal(t, "hedged-contents", readAll(t, rc, err))
		rc, err = b.GetRange(ctx, "obj", 7, 4)
		require.Equal(t, "cont", readAll(t, rc, err))
		attrs, err := b.Attributes(ctx, "obj")
		require.NoError(t, err)
		require.Equal(t, int64(len("hedged-contents")), attrs.Size)
	})

	t.Run("sends writes, deletes, listings and existence checks to the plain bucket", func(t *testing.T) {
		plain, hedged, b := newBuckets(t)

		require.NoError(t, b.Upload(ctx, "new", strings.NewReader("x")))
		ok, err := plain.Exists(ctx, "new")
		require.NoError(t, err)
		require.True(t, ok)
		ok, err = hedged.Exists(ctx, "new")
		require.NoError(t, err)
		require.False(t, ok)

		ok, err = b.Exists(ctx, "new")
		require.NoError(t, err)
		require.True(t, ok)

		var names []string
		require.NoError(t, b.Iter(ctx, "", func(name string) error {
			names = append(names, name)
			return nil
		}))
		require.ElementsMatch(t, []string{"obj", "new"}, names)

		require.NoError(t, b.Delete(ctx, "new"))
		ok, err = plain.Exists(ctx, "new")
		require.NoError(t, err)
		require.False(t, ok)
	})

	t.Run("closes both buckets and returns both errors", func(t *testing.T) {
		plainErr, hedgedErr := errors.New("plain close"), errors.New("hedged close")
		b := &hedgedReadsBucket{
			Bucket: closeErrBucket{Bucket: objstore.NewInMemBucket(), err: plainErr},
			hedged: closeErrBucket{Bucket: objstore.NewInMemBucket(), err: hedgedErr},
		}

		err := b.Close()

		require.ErrorIs(t, err, plainErr)
		require.ErrorIs(t, err, hedgedErr)
	})
}

type closeErrBucket struct {
	objstore.Bucket
	err error
}

func (b closeErrBucket) Close() error { return b.err }

func TestNewClientWithHedgedReads(t *testing.T) {
	t.Run("returns a client without hedging when the delay is 0", func(t *testing.T) {
		srv := newStallingS3(t)
		var cfg Config
		flagext.DefaultValues(&cfg)
		cfg.S3.Endpoint = strings.TrimPrefix(srv.URL, "http://")
		cfg.S3.BucketName = "test-bucket"

		b, err := NewClientWithHedgedReads(context.Background(), S3, cfg, "test", hedging.Config{}, log.NewNopLogger())

		require.NoError(t, err)
		_, isHedged := b.(*hedgedReadsBucket)
		require.False(t, isHedged)
	})

	t.Run("returns a client without hedging for a backend without an HTTP transport", func(t *testing.T) {
		b, err := NewClientWithHedgedReads(context.Background(), Filesystem,
			Config{Filesystem: filesystem.Config{Directory: t.TempDir()}}, "test", hedging.Config{At: time.Second, UpTo: 2}, log.NewNopLogger())

		require.NoError(t, err)
		_, isHedged := b.(*hedgedReadsBucket)
		require.False(t, isHedged)
	})

	t.Run("answers a range read that stalls with the hedged request", func(t *testing.T) {
		srv := newStallingS3(t)
		b := newHedgedS3Client(t, srv.URL, hedging.Config{At: 50 * time.Millisecond, UpTo: 2, MaxPerSecond: 100})

		// Without hedging, the read waits for the stalled request until this deadline.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		rc, err := b.GetRange(ctx, "some-key", 0, 4)
		require.NoError(t, err)
		data, err := io.ReadAll(rc)
		require.NoError(t, err)
		require.NoError(t, rc.Close())

		require.Equal(t, srv.payload[:4], data)
		require.Equal(t, int64(2), srv.gets.Load(), "the stalled read was not hedged")
		select {
		case <-srv.stalledReleased:
		case <-time.After(5 * time.Second):
			t.Fatal("the losing request was not canceled")
		}
	})

	t.Run("hedges a range read through a prefixed bucket", func(t *testing.T) {
		srv := newStallingS3(t)
		b := objstore.NewPrefixedBucket(newHedgedS3Client(t, srv.URL, hedging.Config{At: 50 * time.Millisecond, UpTo: 2, MaxPerSecond: 100}), "dataobj/")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		rc, err := b.GetRange(ctx, "some-key", 0, 4)

		require.NoError(t, err)
		require.NoError(t, rc.Close())
		require.Equal(t, int64(2), srv.gets.Load(), "the stalled read was not hedged")
	})

	t.Run("answers a GCS range read that stalls with the hedged request", func(t *testing.T) {
		srv := newStallingGCS(t)
		b := newHedgedGCSClient(t, srv, hedging.Config{At: 50 * time.Millisecond, UpTo: 2, MaxPerSecond: 100})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		rc, err := b.GetRange(ctx, "some-key", 0, 4)
		require.NoError(t, err)
		data, err := io.ReadAll(rc)
		require.NoError(t, err)
		require.NoError(t, rc.Close())

		require.Equal(t, "data", string(data))
		require.Equal(t, int64(2), srv.gets.Load(), "the stalled read was not hedged")
	})

	t.Run("does not send a slow upload twice", func(t *testing.T) {
		srv := newStallingS3(t)
		srv.putDelay = 300 * time.Millisecond
		b := newHedgedS3Client(t, srv.URL, hedging.Config{At: 50 * time.Millisecond, UpTo: 2, MaxPerSecond: 100})

		require.NoError(t, b.Upload(context.Background(), "some-key", bytes.NewReader([]byte("data"))))

		require.Equal(t, int64(1), srv.puts.Load())
	})
}

// stallingS3 is a fake S3 endpoint. The first GET it receives never answers until the client gives
// up, as a stalled object-storage read does. Later GETs answer at once.
type stallingS3 struct {
	*httptest.Server
	payload    []byte
	putDelay   time.Duration
	gets, puts atomic.Int64
	// stalledReleased is closed when the client cancels the stalled GET.
	stalledReleased chan struct{}
}

func newStallingS3(t *testing.T) *stallingS3 {
	t.Helper()
	s := &stallingS3{payload: []byte("some-object-contents"), stalledReleased: make(chan struct{})}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			s.puts.Inc()
			time.Sleep(s.putDelay)
			w.Header().Set("ETag", `"d0be2dc421be4fcd0172e5afceea3970"`)
			w.WriteHeader(http.StatusOK)
			return
		case http.MethodGet:
			if s.gets.Inc() == 1 {
				<-r.Context().Done()
				close(s.stalledReleased)
				return
			}
		}
		body := s.payload
		if r.Header.Get("Range") == "bytes=0-3" {
			body = s.payload[:4]
			w.Header().Set("Content-Range", "bytes 0-3/"+strconv.Itoa(len(s.payload)))
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Header().Set("ETag", `"d0be2dc421be4fcd0172e5afceea3970"`)
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		if r.Header.Get("Range") != "" {
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.WriteHeader(http.StatusOK)
		}
		if r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func newHedgedS3Client(t *testing.T, url string, hedgingCfg hedging.Config) objstore.Bucket {
	t.Helper()
	var cfg Config
	flagext.DefaultValues(&cfg)
	cfg.S3.Endpoint = strings.TrimPrefix(url, "http://")
	cfg.S3.BucketName = "test-bucket"
	cfg.S3.Region = "us-east-1"
	cfg.S3.AccessKeyID = "access-key"
	cfg.S3.SecretAccessKey = flagext.SecretWithValue("secret-key")
	cfg.S3.Insecure = true
	cfg.S3.MaxRetries = 1

	b, err := NewClientWithHedgedReads(context.Background(), S3, cfg, "test", hedgingCfg, log.NewNopLogger())
	require.NoError(t, err)
	_, isHedged := b.(*hedgedReadsBucket)
	require.True(t, isHedged)
	t.Cleanup(func() { _ = b.Close() })
	return b
}

// stallingGCS is a fake GCS endpoint and token server. The first object GET never answers until the
// client gives up. Later GETs answer at once.
type stallingGCS struct {
	*httptest.Server
	gets atomic.Int64
}

func newStallingGCS(t *testing.T) *stallingGCS {
	t.Helper()
	s := &stallingGCS{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"token","token_type":"Bearer","expires_in":3600}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if s.gets.Inc() == 1 {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Range", "bytes 0-3/20")
		w.Header().Set("Content-Length", "4")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("data"))
	}))
	t.Cleanup(s.Close)
	return s
}

// newHedgedGCSClient returns a GCS client of srv. The GCS client authenticates outside the hedged
// transport, so the test checks that every hedged attempt carries the token.
func newHedgedGCSClient(t *testing.T, srv *stallingGCS, hedgingCfg hedging.Config) objstore.Bucket {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	serviceAccount, err := json.Marshal(map[string]string{
		"type":           "service_account",
		"project_id":     "project",
		"private_key_id": "key",
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
		"client_email":   "test@project.iam.gserviceaccount.com",
		"token_uri":      srv.URL + "/token",
	})
	require.NoError(t, err)
	// The GCS client sends object requests to this host.
	t.Setenv("STORAGE_EMULATOR_HOST", srv.URL)

	var cfg Config
	flagext.DefaultValues(&cfg)
	cfg.GCS.BucketName = "test-bucket"
	cfg.GCS.ServiceAccount = flagext.SecretWithValue(string(serviceAccount))

	b, err := NewClientWithHedgedReads(context.Background(), GCS, cfg, "test", hedgingCfg, log.NewNopLogger())
	require.NoError(t, err)
	_, isHedged := b.(*hedgedReadsBucket)
	require.True(t, isHedged)
	t.Cleanup(func() { _ = b.Close() })
	return b
}
