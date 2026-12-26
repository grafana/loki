# Contributing

Fork the repository and open a pull request with your change.

## Tests

The tests read databases from a git submodule:

```sh
git submodule update --init
go test ./...
```

## Development Tools

[mise](https://mise.jdx.dev) installs the tools that the pre-commit hook, the
linters and `dev-bin/release.sh` use, at the versions in `mise.lock`.

1. Run `mise install` in the repository.
2. Activate mise in your shell, so that the tools are on your `PATH`.
3. To use the pre-commit hook, run `git config core.hooksPath .githooks`.

No bot updates `mise.lock`. To move to newer tool versions, run
`mise lock --bump`, then `mise install`. Commit `mise.lock` and the
`.mise/locks/` directory together, because `mise.lock` refers to a
directory under it by path and to the lock file there by digest.

## Cache Benchmarks

The real-City benchmarks use `GeoLite2-City.mmdb` in the current directory or
the path in `MAXMIND_REAL_CITY_DB`. They need a full City database and skip when
the default file is absent. An invalid explicit path fails the benchmark.

Measure lookup time and allocations without instrumentation:

```sh
MAXMIND_REAL_CITY_DB=/path/to/GeoIP2-City.mmdb go test -run '^$' -bench '^BenchmarkRealCityCache$' -benchmem
```

Measure cache hit rates separately:

```sh
MAXMIND_REAL_CITY_DB=/path/to/GeoIP2-City.mmdb go test -tags cachemetrics -run '^$' -bench '^BenchmarkRealCityCacheHitRate$'
```

The `cachemetrics` build adds shared counters and suppresses benchmark timing.
Use its hit-rate results separately from uninstrumented timings.
`BenchmarkStringCacheHotHome` exercises the home-slot fast path;
`BenchmarkStringCacheHotDisplaced` exercises bucket scanning. Neither
microbenchmark represents a full database lookup.
