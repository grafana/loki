---
title: Build from source
menuTitle:  Install from source
description: Describes how to install Loki from the source code.
aliases: 
  - ../../installation/install-from-source/
weight: 700
---
# Build from source

Clone the Grafana Loki repository and build Loki from source.

{{< admonition type="note" >}}
Grafana Loki does not come with any included authentication layer. You must run an authenticating reverse proxy in front of your services to prevent unauthorized access to Loki (for example, nginx). Refer to [Manage authentication](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/authentication/) for a list of open-source reverse proxies you can use.
{{< /admonition >}}

## Prerequisites

- [Git](https://git-scm.com/)
- [Go](https://go.dev/) (refer to the `go` directive in [go.mod](https://github.com/grafana/loki/blob/main/go.mod), or the `GO_VERSION` variable in the [Makefile](https://github.com/grafana/loki/blob/main/Makefile), for the minimum required version)
- `make` (optional, but recommended)

{{< admonition type="note" >}}
Docker (or Podman) is only required if you need to regenerate protobuf or yacc files, or run certain `make` targets such as `lint` and `dist` in a container. It isn't needed to build the `loki` binary.
{{< /admonition >}}

## Build locally

1. Clone Loki:

    ```bash
    git clone https://github.com/grafana/loki
    cd loki
    ```

2. Build the `loki` binary:

    ```bash
    make loki
    ```

    The built executable will be at `./cmd/loki/loki`, relative to the directory where you cloned the repository. `make` adds version metadata to the build and is the recommended approach.

    Alternatively, you can build directly with Go. This places the executable at `./loki` in the directory where you cloned the repository. This approach does not include the version metadata or the static-linking and symbol-stripping flags that `make` adds:

    ```bash
    go build ./cmd/loki
    ```

## Run the binary

Run Loki with the sample configuration file included in the repository. For example, if you used `make loki`:

```bash
./cmd/loki/loki -config.file=./cmd/loki/loki-local-config.yaml
```
