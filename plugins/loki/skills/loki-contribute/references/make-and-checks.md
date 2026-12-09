# Make targets and checks

Commands documented in CONTRIBUTING.md and AGENTS.md:

```bash
make loki
make logcli
make loki-canary
make all
make loki-image
make test
make test-integration
make lint
make test-fuzz
```

Package-scoped Go tests:

```bash
go test -v ./...
go test -v ./pkg/...
go test -v ./pkg/<pkg>/...
go test -v -test.run TestName ./pkg/<pkg>/...
```

Docs preview:

```bash
cd docs
make docs
# http://localhost:3002/docs/loki/latest/
```
