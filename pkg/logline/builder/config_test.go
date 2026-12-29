package builder

import (
	"flag"
	"strings"
	"testing"
	"time"

	"github.com/grafana/dskit/flagext"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/logline"
)

func TestConfigValidation(t *testing.T) {
	tests := []struct {
		name      string
		settings  Config
		wantError bool
		errorMsg  string
	}{
		{
			name: "valid settings",
			settings: Config{
				Kafka:         KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir:    "/tmp/test",
				Index:         logline.IndexConfig{NgramLength: DefaultNgramLength, DocumentInterval: DefaultDocumentInterval, Version: "v3"},
				FlushOnIdle:   DefaultIdleFlushTimeout,
				FlushOnMaxAge: DefaultMaxBuilderAge,
			},
			wantError: false,
		},
		{
			name: "ring fields default when omitted",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
			},
			wantError: false,
		},
		{
			name: "missing consumer group applies default",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic"},
				ScratchDir: "/tmp/test",
			},
			wantError: false, // Validation now applies default consumer group
		},
		{
			name: "missing topic",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
			},
			wantError: true,
			errorMsg:  "the Kafka topic has not been configured",
		},
		{
			name: "missing scratch_dir",
			settings: Config{
				Kafka: KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
			},
			wantError: true,
			errorMsg:  "scratch_dir is required",
		},
		{
			name: "path traversal in scratch_dir",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/../etc/passwd",
			},
			wantError: true,
			errorMsg:  "scratch_dir contains path traversal",
		},
		{
			name: "applies defaults for zero values",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				// Zero values for sizes and durations
			},
			wantError: false,
		},
		{
			name: "valid with custom bucket interval",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				Index: logline.IndexConfig{
					NgramLength:      DefaultNgramLength,
					DocumentInterval: 200 * time.Millisecond,
				},
			},
			wantError: false,
		},
		{
			name: "bucket interval too small",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				Index: logline.IndexConfig{
					DocumentInterval: 500 * time.Microsecond, // Too small
				},
			},
			wantError: true,
			errorMsg:  "document_interval must be at least",
		},
		{
			name: "bucket interval too large",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				Index: logline.IndexConfig{
					DocumentInterval: 2 * time.Hour, // Too large
				},
			},
			wantError: true,
			errorMsg:  "document_interval must be at most",
		},
		{
			// 10ms → window end = docIDEpoch + 2^32 × 10ms ≈ 2027-05-13,
			// which stopped offering a year of headroom in 2026-05 and only
			// loses ground from there (the epoch is fixed), so this case is
			// stable: rejected now and forever after.
			name: "document_interval with insufficient fixed-epoch headroom rejected",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				Index: logline.IndexConfig{
					DocumentInterval: 10 * time.Millisecond,
				},
			},
			wantError: true,
			errorMsg:  "less than the required",
		},
		{
			// 1ms → window end = docIDEpoch + 2^32 × 1ms ≈ 2026-02-19: the
			// window is effectively already exhausted, and live timestamps
			// past its end would panic at ingest.
			name: "document_interval with too-short docID window rejected",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				Index: logline.IndexConfig{
					DocumentInterval: 1 * time.Millisecond,
				},
			},
			wantError: true,
			errorMsg:  "less than the required",
		},
		{
			// 16s × 32 → window end ≈ 2094-01-19.
			name: "v5 default document shards accepted",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				Index:      logline.IndexConfig{Version: "v5"},
			},
			wantError: false,
		},
		{
			// 500ms × 128 → window end = docIDEpoch + 2^25 × 500ms ≈
			// 2026-07-14: shards shrink the window as much as a shorter
			// interval does.
			name: "v5 document shards with too-short docID window rejected",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				Index: logline.IndexConfig{
					Version:           "v5",
					DocumentInterval:  500 * time.Millisecond,
					DocumentShardBits: 7,
				},
			},
			wantError: true,
			errorMsg:  "use a larger interval or fewer document shard bits",
		},
		{
			// 100ms × 2^7 would end the window in 2026, but v3 ignores the
			// shard bits, so the time-only window (2039) applies.
			name: "v3 ignores document shard bits",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				Index:      logline.IndexConfig{Version: "v3", DocumentInterval: 100 * time.Millisecond, DocumentShardBits: 7},
			},
			wantError: false,
		},
		{
			// Below 2^16 pairs the buffer degenerates into constant radix
			// passes and tiny-run spills.
			name: "postings_buffer_pairs below floor rejected",
			settings: Config{
				Kafka:               KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir:          "/tmp/test",
				PostingsBufferPairs: 1024,
			},
			wantError: true,
			errorMsg:  "postings_buffer_pairs must be at least",
		},
		{
			name: "postings_spill_watermark above 0.95 rejected",
			settings: Config{
				Kafka:                  KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir:             "/tmp/test",
				PostingsSpillWatermark: 0.96,
			},
			wantError: true,
			errorMsg:  "postings_spill_watermark must be > 0 and <= 0.95",
		},
		{
			name: "negative postings_spill_watermark rejected",
			settings: Config{
				Kafka:                  KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir:             "/tmp/test",
				PostingsSpillWatermark: -0.5,
			},
			wantError: true,
			errorMsg:  "postings_spill_watermark must be > 0 and <= 0.95",
		},
		{
			name: "ngram_length above radix-sort limit rejected",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				Index: logline.IndexConfig{
					NgramLength: 7,
				},
			},
			wantError: true,
			errorMsg:  "ngram_length must be between 1 and 6",
		},
		{
			// Rejected by the shared format check, before the builder's own
			// radix-sort limit is reached.
			name: "ngram_length negative rejected",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				Index: logline.IndexConfig{
					NgramLength: -1,
				},
			},
			wantError: true,
			errorMsg:  "ngram_length must be between 1 and 8",
		},
		{
			name: "bucket interval must divide 24h",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				Index: logline.IndexConfig{
					DocumentInterval: 7 * time.Millisecond, // In bounds, but 24h % 7ms != 0
				},
			},
			wantError: true,
			errorMsg:  "document_interval must evenly divide 24h",
		},
		{
			name: "applies default bucket interval",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				// Zero bucket interval should apply default
			},
			wantError: false,
		},
		{
			name: "shard_count > 1 requires algorithm",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				Index:      logline.IndexConfig{ShardCount: 4, ShardAlgorithm: ""},
			},
			wantError: true,
			errorMsg:  "shard_algorithm must be set when shard_count > 1",
		},
		{
			name: "shard_count > 1 with unknown algorithm",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				Index:      logline.IndexConfig{ShardCount: 4, ShardAlgorithm: "unknown_algo"},
			},
			wantError: true,
			errorMsg:  "unknown shard algorithm",
		},
		{
			name: "shard_count negative is invalid",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				Index:      logline.IndexConfig{ShardCount: -1},
			},
			wantError: true,
			errorMsg:  "shard_count must be >= 0",
		},
		{
			name: "shard_count=0 with no algorithm is valid (unsharded)",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				Index:      logline.IndexConfig{ShardCount: 0, ShardAlgorithm: ""},
			},
			wantError: false,
		},
		{
			name: "shard_count=4 with first_byte algorithm is valid",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				Index:      logline.IndexConfig{ShardCount: 4, ShardAlgorithm: "first_byte"},
			},
			wantError: false,
		},
		{
			name: "shard_count=256 is the maximum and is valid",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				Index: logline.IndexConfig{
					ShardCount:     256,
					ShardAlgorithm: "murmur3_mix"},
			},
			wantError: false,
		},
		{
			name: "shard_count=257 exceeds the uint8 shard ceiling",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				Index: logline.IndexConfig{
					ShardCount:     257,
					ShardAlgorithm: "murmur3_mix"},
			},
			wantError: true,
			errorMsg:  "exceeds the builder maximum of 256",
		},
		{
			name: "shard_count=10 with murmur3_mix algorithm is valid",
			settings: Config{
				Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir: "/tmp/test",
				Index:      logline.IndexConfig{ShardCount: 10, ShardAlgorithm: "murmur3_mix"},
			},
			wantError: false,
		},
		{
			name: "extract_threads zero defaults to 1 (serial path)",
			settings: Config{
				Kafka:          KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir:     "/tmp/test",
				ExtractThreads: 0,
			},
			wantError: false,
		},
		{
			name: "extract_threads at the maximum is valid",
			settings: Config{
				Kafka:          KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir:     "/tmp/test",
				ExtractThreads: MaxExtractThreads,
			},
			wantError: false,
		},
		{
			name: "extract_threads above the maximum rejected",
			settings: Config{
				Kafka:          KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir:     "/tmp/test",
				ExtractThreads: 5,
			},
			wantError: true,
			errorMsg:  "extract_threads must be between 1 and 4",
		},
		{
			name: "extract_threads negative rejected",
			settings: Config{
				Kafka:          KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir:     "/tmp/test",
				ExtractThreads: -1,
			},
			wantError: true,
			errorMsg:  "extract_threads must be between 1 and 4",
		},
		{
			name: "merge_threads zero defaults to 1 (serial merge)",
			settings: Config{
				Kafka:        KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir:   "/tmp/test",
				MergeThreads: 0,
			},
			wantError: false,
		},
		{
			name: "merge_threads equal to shard_count is valid",
			settings: Config{
				Kafka:        KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir:   "/tmp/test",
				MergeThreads: 10,
				Index:        logline.IndexConfig{ShardCount: 10, ShardAlgorithm: "murmur3_mix"},
			},
			wantError: false,
		},
		{
			name: "merge_threads above shard_count rejected",
			settings: Config{
				Kafka:        KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir:   "/tmp/test",
				MergeThreads: 2,
				Index:        logline.IndexConfig{ShardCount: 1},
			},
			wantError: true,
			errorMsg:  "merge_threads must be between 1 and shard_count (1)",
		},
		{
			name: "merge_threads above unsharded default rejected",
			settings: Config{
				Kafka:        KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir:   "/tmp/test",
				MergeThreads: 2,
			},
			wantError: true,
			errorMsg:  "merge_threads must be between 1 and shard_count (1)",
		},
		{
			name: "merge_threads negative rejected",
			settings: Config{
				Kafka:        KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
				ScratchDir:   "/tmp/test",
				MergeThreads: -1,
			},
			wantError: true,
			errorMsg:  "merge_threads must be between 1 and shard_count (1)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.settings.Validate()
			if tt.wantError {
				require.Error(t, err, "expected error but got nil")
				if tt.errorMsg != "" {
					require.Contains(t, err.Error(), tt.errorMsg)
				}
			} else {
				require.NoError(t, err)
				// Verify defaults were applied when zero values provided
				if tt.settings.Index.NgramLength == 0 {
					require.Equal(t, DefaultNgramLength, tt.settings.Index.NgramLength)
				}
				if tt.settings.Index.DocumentInterval == 0 {
					require.Equal(t, DefaultDocumentInterval, tt.settings.Index.DocumentInterval)
				}
				require.NotEmpty(t, tt.settings.Kafka.ConsumerGroupName)
				require.NotEmpty(t, tt.settings.Kafka.ClientID)
				require.NotZero(t, tt.settings.Kafka.SessionTimeout)
				require.NotEmpty(t, tt.settings.Kafka.InstanceID)
			}
		})
	}
}

// TestKafkaApplyDefaultsFrom pins which fields the builder inherits from Loki's
// root kafka_config and which it must not.
func TestKafkaApplyDefaultsFrom(t *testing.T) {
	root := kafka.Config{
		ReaderConfig: kafka.ClientConfig{
			Address:  "root-broker:9092",
			ClientID: "root-client",
		},
		Topic:         "ingest",
		DialTimeout:   7 * time.Second,
		TLSEnabled:    true,
		SASLUsername:  "root-user",
		SASLPassword:  flagext.SecretWithValue("root-pass"),
		SASLMechanism: kafka.SASLMechanismScramSHA256,
		ConsumerGroup: "ingester-partition-zone-a",
	}

	t.Run("inherits everything except the consumer group", func(t *testing.T) {
		var cfg KafkaConfig
		cfg.ApplyDefaultsFrom(root)

		require.Equal(t, "root-broker:9092", cfg.Address)
		require.Equal(t, "root-client", cfg.ClientID)
		require.Equal(t, "ingest", cfg.Topic)
		require.Equal(t, 7*time.Second, cfg.DialTimeout)
		require.True(t, cfg.tlsEnabled)
		require.Equal(t, "root-user", cfg.SASLUsername)
		require.Equal(t, "root-pass", cfg.SASLPassword.String())
		require.Equal(t, kafka.SASLMechanismScramSHA256, cfg.SASLMechanism)

		require.Empty(t, cfg.ConsumerGroupName, "consumer group must not be inherited")
		require.NoError(t, cfg.Validate())
		require.Equal(t, DefaultConsumerGroupName, cfg.ConsumerGroupName)
	})

	t.Run("explicit fields win over the root config", func(t *testing.T) {
		cfg := KafkaConfig{
			Address:           "logline-broker:9092",
			Topic:             "logline-ingest",
			ClientID:          "logline-client",
			DialTimeout:       time.Second,
			ConsumerGroupName: "logline-builders",
			SASLMechanism:     kafka.SASLMechanismPlain,
		}
		cfg.ApplyDefaultsFrom(root)

		require.Equal(t, "logline-broker:9092", cfg.Address)
		require.Equal(t, "logline-ingest", cfg.Topic)
		require.Equal(t, "logline-client", cfg.ClientID)
		require.Equal(t, time.Second, cfg.DialTimeout)
		require.Equal(t, "logline-builders", cfg.ConsumerGroupName)
		require.Equal(t, kafka.SASLMechanismPlain, cfg.SASLMechanism)
	})

	t.Run("deprecated bare address and client id are honoured", func(t *testing.T) {
		var cfg KafkaConfig
		cfg.ApplyDefaultsFrom(kafka.Config{
			Address:  "bare-broker:9092",
			ClientID: "bare-client",
			Topic:    "ingest",
		})

		require.Equal(t, "bare-broker:9092", cfg.Address)
		require.Equal(t, "bare-client", cfg.ClientID)
	})

	t.Run("sasl is inherited as a pair", func(t *testing.T) {
		// A username set here must not be paired with the root password: that
		// combination was never configured anywhere.
		cfg := KafkaConfig{Address: "b:9092", Topic: "t", SASLUsername: "logline-user"}
		cfg.ApplyDefaultsFrom(root)

		require.Equal(t, "logline-user", cfg.SASLUsername)
		require.Empty(t, cfg.SASLPassword.String())
		require.ErrorIs(t, cfg.Validate(), kafka.ErrInconsistentSASLUsernameAndPassword)
	})

	t.Run("api versions cap is inherited only when unset", func(t *testing.T) {
		root := kafka.Config{APIVersionsMaxVersion: 3}

		unset := KafkaConfig{APIVersionsMaxVersion: apiVersionsMaxVersionUnset}
		unset.ApplyDefaultsFrom(root)
		require.Equal(t, 3, unset.APIVersionsMaxVersion)

		disabled := KafkaConfig{APIVersionsMaxVersion: 0}
		disabled.ApplyDefaultsFrom(root)
		require.Equal(t, 0, disabled.APIVersionsMaxVersion, "0 must not be overwritten")

		explicit := KafkaConfig{APIVersionsMaxVersion: 2}
		explicit.ApplyDefaultsFrom(root)
		require.Equal(t, 2, explicit.APIVersionsMaxVersion)
	})

	t.Run("max decompress batch bytes is inherited only when unset", func(t *testing.T) {
		root := kafka.Config{MaxDecompressBatchBytes: 1 << 20}

		unset := KafkaConfig{MaxDecompressBatchBytes: maxDecompressBatchBytesUnset}
		unset.ApplyDefaultsFrom(root)
		require.Equal(t, 1<<20, unset.MaxDecompressBatchBytes)

		zero := KafkaConfig{MaxDecompressBatchBytes: 0}
		zero.ApplyDefaultsFrom(root)
		require.Equal(t, 0, zero.MaxDecompressBatchBytes, "0 must not be overwritten")

		explicit := KafkaConfig{MaxDecompressBatchBytes: 1 << 10}
		explicit.ApplyDefaultsFrom(root)
		require.Equal(t, 1<<10, explicit.MaxDecompressBatchBytes)
	})
}

// TestKafkaSASLMechanismValidation checks that the builder accepts the same
// mechanisms as the root Kafka config, including the empty PLAIN default.
func TestKafkaSASLMechanismValidation(t *testing.T) {
	tests := []struct {
		name      string
		mechanism string
		wantErr   bool
	}{
		{name: "empty defaults to PLAIN"},
		{name: "PLAIN", mechanism: kafka.SASLMechanismPlain},
		{name: "SCRAM-SHA-256", mechanism: kafka.SASLMechanismScramSHA256},
		{name: "SCRAM-SHA-512", mechanism: kafka.SASLMechanismScramSHA512},
		{name: "unsupported", mechanism: "GSSAPI", wantErr: true},
		{name: "case sensitive", mechanism: "plain", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, credentials := range []bool{false, true} {
				name := "without credentials"
				if credentials {
					name = "with credentials"
				}
				t.Run(name, func(t *testing.T) {
					cfg := KafkaConfig{Address: "b:9092", Topic: "t", SASLMechanism: tt.mechanism}
					if credentials {
						cfg.SASLUsername = "user"
						cfg.SASLPassword = flagext.SecretWithValue("password")
					}
					if tt.wantErr {
						require.ErrorIs(t, cfg.Validate(), kafka.ErrUnsupportedSASLMechanism)
						return
					}
					require.NoError(t, cfg.Validate())
				})
			}
		})
	}
}

// TestKafkaMaxDecompressBatchBytesMustBeValid checks that the logline builder
// accepts limits from 0 to the default and rejects everything else.
func TestKafkaMaxDecompressBatchBytesMustBeValid(t *testing.T) {
	tests := []struct {
		name        string
		value       int
		expectedErr error
	}{
		{name: "the default is valid", value: kafka.DefaultMaxDecompressBatchBytes},
		{name: "zero is valid, and uses the franz-go default", value: 0},
		{name: "a custom value is valid", value: 1 << 20}, // 1 MiB
		{name: "unset is invalid, as ApplyDefaultsFrom must fill it first", value: maxDecompressBatchBytesUnset, expectedErr: kafka.ErrInvalidMaxDecompressBatchBytes},
		{name: "negative is invalid", value: -2, expectedErr: kafka.ErrInvalidMaxDecompressBatchBytes},
		{name: "above the default is invalid", value: kafka.DefaultMaxDecompressBatchBytes + 1, expectedErr: kafka.ErrInvalidMaxDecompressBatchBytes},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := KafkaConfig{Address: "b:9092", Topic: "t", MaxDecompressBatchBytes: tt.value}

			err := cfg.Validate()
			if tt.expectedErr != nil {
				require.ErrorIs(t, err, tt.expectedErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

// TestKafkaAPIVersionsMaxVersionMustBeValid checks that the logline builder accepts
// caps from 0 to the default and rejects everything else.
func TestKafkaAPIVersionsMaxVersionMustBeValid(t *testing.T) {
	tests := []struct {
		name        string
		value       int
		expectedErr error
	}{
		{
			name:  "the default is valid",
			value: kafka.DefaultAPIVersionsMaxVersion,
		},
		{
			name:  "zero is valid, and uses the franz-go default",
			value: 0,
		},
		{
			name:        "unset is invalid, as ApplyDefaultsFrom must fill it first",
			value:       apiVersionsMaxVersionUnset,
			expectedErr: kafka.ErrInvalidAPIVersionsMaxVersion,
		},
		{
			name:        "negative is invalid",
			value:       -2,
			expectedErr: kafka.ErrInvalidAPIVersionsMaxVersion,
		},
		{
			name:        "above the default is invalid",
			value:       kafka.DefaultAPIVersionsMaxVersion + 1,
			expectedErr: kafka.ErrInvalidAPIVersionsMaxVersion,
		},
		{
			name:        "above int16 is invalid",
			value:       40000,
			expectedErr: kafka.ErrInvalidAPIVersionsMaxVersion,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := KafkaConfig{Address: "b:9092", Topic: "t", APIVersionsMaxVersion: tt.value}

			err := cfg.Validate()
			if tt.expectedErr != nil {
				require.ErrorIs(t, err, tt.expectedErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestKafkaConfigFlags(t *testing.T) {
	var cfg Config
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	cfg.RegisterFlagsWithPrefix("logline-builder", fs)

	for _, name := range []string{
		"logline-builder.kafka.address",
		"logline-builder.kafka.topic",
		"logline-builder.kafka.client-id",
		"logline-builder.kafka.dial-timeout",
		"logline-builder.kafka.sasl-username",
		"logline-builder.kafka.sasl-password",
		"logline-builder.kafka.sasl-mechanism",
		"logline-builder.kafka.consumer-group-name",
		"logline-builder.kafka.session-timeout",
		"logline-builder.kafka.instance-id",
		"logline-builder.kafka.api-versions-max-version",
	} {
		require.NotNil(t, fs.Lookup(name), "missing flag %s", name)
	}

	// The builder must not register anything in the root -kafka.* namespace:
	// that config is shared with the ingesters.
	fs.VisitAll(func(f *flag.Flag) {
		require.False(t, strings.HasPrefix(f.Name, "kafka."), "registered root kafka flag %s", f.Name)
	})

	// Cluster-level flags default to zero so ApplyDefaultsFrom can tell unset
	// from deliberately set. The group-membership ones carry real defaults.
	require.Empty(t, cfg.Kafka.Address)
	require.Empty(t, cfg.Kafka.Topic)
	require.Zero(t, cfg.Kafka.DialTimeout)
	require.Empty(t, cfg.Kafka.SASLMechanism)
	require.Equal(t, apiVersionsMaxVersionUnset, cfg.Kafka.APIVersionsMaxVersion)
	require.Equal(t, DefaultConsumerGroupName, cfg.Kafka.ConsumerGroupName)
	require.Equal(t, DefaultKafkaSessionTimeout, cfg.Kafka.SessionTimeout)

	require.NoError(t, fs.Parse([]string{"-logline-builder.kafka.sasl-mechanism=SCRAM-SHA-512"}))
	cfg.Kafka.ApplyDefaultsFrom(kafka.Config{SASLMechanism: kafka.SASLMechanismScramSHA256})
	require.Equal(t, kafka.SASLMechanismScramSHA512, cfg.Kafka.SASLMechanism)
}

// TestConfig_ExtractThreads_ValidRangeAndDefault pins the extract_threads
// contract: omitted (0) defaults to the serial path, every value in 1..4 is
// accepted, and the default constant stays 1 — the catchup pipeline must never
// become the default by accident.
func TestConfig_ExtractThreads_ValidRangeAndDefault(t *testing.T) {
	base := func() Config {
		return Config{
			Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
			ScratchDir: "/tmp/test",
		}
	}

	require.Equal(t, 1, DefaultExtractThreads, "the parallel pipeline must never be the default")

	cfg := base()
	require.NoError(t, cfg.Validate())
	require.Equal(t, 1, cfg.ExtractThreads, "omitted extract_threads must default to the serial path")

	for w := 1; w <= MaxExtractThreads; w++ {
		cfg := base()
		cfg.ExtractThreads = w
		require.NoError(t, cfg.Validate(), "extract_threads=%d must be valid", w)
		require.Equal(t, w, cfg.ExtractThreads)
	}
}

// TestConfig_MergeThreads_ValidRangeAndDefault pins the merge_threads
// contract: omitted (0) defaults to serial merge, the default constant
// stays 1, and the accepted range is 1..shard_count (unsharded = 1).
func TestConfig_MergeThreads_ValidRangeAndDefault(t *testing.T) {
	base := func() Config {
		return Config{
			Kafka:      KafkaConfig{Address: "localhost:9092", Topic: "test-topic", ConsumerGroupName: "test-group"},
			ScratchDir: "/tmp/test",
		}
	}

	require.Equal(t, 1, DefaultMergeThreads, "parallel merge must never be the default")

	cfg := base()
	require.NoError(t, cfg.Validate())
	require.Equal(t, 1, cfg.MergeThreads, "omitted merge_threads must default to serial merge")

	const shardCount = 10
	for w := 1; w <= shardCount; w++ {
		cfg := base()
		cfg.Index.ShardCount = shardCount
		cfg.Index.ShardAlgorithm = "murmur3_mix"
		cfg.MergeThreads = w
		require.NoError(t, cfg.Validate(), "merge_threads=%d must be valid with shard_count=%d", w, shardCount)
		require.Equal(t, w, cfg.MergeThreads)
	}

	over := base()
	over.Index.ShardCount = shardCount
	over.Index.ShardAlgorithm = "murmur3_mix"
	over.MergeThreads = shardCount + 1
	require.Error(t, over.Validate(), "merge_threads above shard_count must be rejected")
}

// TestConfig_RegisterFlags_AppliesRingWaitDefault ensures the partition-ring
// startup wait default is set by RegisterFlags.
func TestConfig_RegisterFlags_AppliesRingWaitDefault(t *testing.T) {
	var cfg Config
	fs := flag.NewFlagSet("", flag.PanicOnError)
	cfg.RegisterFlagsWithPrefix("logline-builder", fs)

	require.Equal(t, 60*time.Second, cfg.WaitRingPopulatedTimeout,
		"RegisterFlags must default wait_ring_populated_timeout to 60s; "+
			"otherwise YAML-only config loads fail Validate() with "+
			"\"wait_ring_populated_timeout must be > 0\"")
}
