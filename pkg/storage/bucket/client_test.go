package bucket

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/grafana/dskit/flagext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
	yaml "go.yaml.in/yaml/v4"

	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

const (
	configWithS3Backend = `
s3:
  endpoint:          localhost
  bucket_name:       test
  access_key_id:     xxx
  secret_access_key: yyy
  insecure:          true
`

	configWithGCSBackend = `
gcs:
  bucket_name:     test
  service_account: |-
    {
      "type": "service_account",
      "project_id": "id",
      "private_key_id": "id",
      "private_key": "-----BEGIN PRIVATE KEY-----\nSOMETHING\n-----END PRIVATE KEY-----\n",
      "client_email": "test@test.com",
      "client_id": "12345",
      "auth_uri": "https://accounts.google.com/o/oauth2/auth",
      "token_uri": "https://oauth2.googleapis.com/token",
      "auth_provider_x509_cert_url": "https://www.googleapis.com/oauth2/v1/certs",
      "client_x509_cert_url": "https://www.googleapis.com/robot/v1/metadata/x509/test%40test.com"
    }
`
)

func TestNewClient(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		backend     string
		config      string
		expectedErr error
	}{
		"should create an S3 bucket": {
			backend:     "s3",
			config:      configWithS3Backend,
			expectedErr: nil,
		},
		"should create a GCS bucket": {
			backend:     "gcs",
			config:      configWithGCSBackend,
			expectedErr: nil,
		},
		"should return error on unknown backend": {
			backend:     "unknown",
			config:      "",
			expectedErr: ErrUnsupportedStorageBackend,
		},
	}

	for testName, testData := range tests {
		t.Run(testName, func(t *testing.T) {
			// Load config
			cfg := Config{}
			flagext.DefaultValues(&cfg)

			dec := yaml.NewDecoder(strings.NewReader(testData.config))
			err := dec.Decode(&cfg)
			if err != io.EOF {
				require.NoError(t, err)
			}

			// Instance a new bucket client from the config
			bucketClient, err := NewClient(context.Background(), testData.backend, cfg, "test", util_log.Logger, nil)
			require.Equal(t, testData.expectedErr, err)

			if testData.expectedErr == nil {
				require.NotNil(t, bucketClient)
				bucketClient.Close()
			} else {
				assert.Equal(t, nil, bucketClient)
			}
		})
	}
}

func TestSizedGetAndReplaceBucket(t *testing.T) {
	t.Run("gives the bucket a body that reports its size when the callback body has no size", func(t *testing.T) {
		inner := &sizeRecordingBucket{Bucket: objstore.NewInMemBucket()}
		bucket := newSizedGetAndReplaceBucket(inner)

		err := bucket.GetAndReplace(t.Context(), "obj", func(io.ReadCloser) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("content")), nil
		})
		require.NoError(t, err)
		require.NoError(t, inner.sizeErr)
		require.Equal(t, int64(len("content")), inner.size)

		rc, err := inner.Get(t.Context(), "obj")
		require.NoError(t, err)
		defer rc.Close()
		stored, err := io.ReadAll(rc)
		require.NoError(t, err)
		require.Equal(t, "content", string(stored))
	})

	t.Run("returns the callback error without a write", func(t *testing.T) {
		inner := objstore.NewInMemBucket()
		bucket := newSizedGetAndReplaceBucket(inner)
		callbackErr := errors.New("callback failed")

		err := bucket.GetAndReplace(t.Context(), "obj", func(io.ReadCloser) (io.ReadCloser, error) {
			return nil, callbackErr
		})
		require.ErrorIs(t, err, callbackErr)
		exists, err := inner.Exists(t.Context(), "obj")
		require.NoError(t, err)
		require.False(t, exists)
	})
}

// sizeRecordingBucket records the size that objstore.TryToGetSize reads from
// the body of the last GetAndReplace write.
type sizeRecordingBucket struct {
	objstore.Bucket
	size    int64
	sizeErr error
}

func (b *sizeRecordingBucket) GetAndReplace(ctx context.Context, name string, fn func(io.ReadCloser) (io.ReadCloser, error)) error {
	return b.Bucket.GetAndReplace(ctx, name, func(existing io.ReadCloser) (io.ReadCloser, error) {
		body, err := fn(existing)
		if err != nil {
			return nil, err
		}
		b.size, b.sizeErr = objstore.TryToGetSize(body)
		return body, nil
	})
}
