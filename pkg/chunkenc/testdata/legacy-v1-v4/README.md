# Frozen legacy chunks

Generated using **unmodified** Loki commit `688a2a1d5a4184e1c13788088248d865ad668a33`, Go 1.27.5, on 2026-12-22. The generator uses that revision's writer and facade reader to record exact entries, metadata, labels, sample values, sample hashes, and stream hashes. No code from the v5 checkout participated in generation.

The 28 binary fixtures cover v1/gzip and every supported codec for v2, v3, and v4. V1 always decodes as gzip; other compression codecs are not valid v1 fixtures. Rows cover empty bodies, UTF-8, a NUL byte, long lines, timestamp ties, multiple blocks, and v4 structured metadata with empty values and normalized names.

`manifest.json` records the source revision, binary checksums, and frozen reader outputs. `generate.go.txt` is the exact generator. To regenerate, copy it to a temporary `.go` file and run `go run -mod=vendor /path/to/generate.go /path/to/output` **from a clean checkout of the recorded revision**. Regenerating with the new writer defeats the compatibility check.
