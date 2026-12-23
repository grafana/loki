# Original v5 compatibility fixtures

These fixtures were generated locally from commit `862c63d0c63f`, before the
body-aligned page writer was introduced. Keep them frozen: regenerating them
with the current writer would remove the compatibility coverage.

All data is synthetic. `legacyPagedFixtureEntries` in `paged_alignment_test.go`
defines the exact 2,823 entries (timestamps, lines and metadata). The body cuts
contain 300, 2,500 and 23 rows, respectively.

- `paged_v5_legacy_snappy.chunk`: `NewPagedBuilder` with Snappy.
- `paged_v5_legacy_zstd.chunk`: `NewPagedBuilder` with Zstd.
- `paged_v5_legacy_static_snappy.chunk`: original `BuildPagedChunk` with Snappy.

Each file contains the inner chunk bytes, without the object-storage envelope.
Header flags are zero. The tests verify old reads, byte-preserving checkpoint
restore, unchanged compressed frames, and appending aligned pages after restore.
