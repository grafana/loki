---
title: Install Loki with Docker or Docker Compose
menuTitle: Install using Docker
description: Describes how to install Loki using Docker or Docker Compose
aliases: 
 - ../../installation/docker/
weight: 400
---
# Install Loki with Docker or Docker Compose

You can install Loki and Alloy with Docker or Docker Compose if you are evaluating, testing, or developing Loki.
For production, Grafana recommends installing with Helm or Tanka.

The configuration files associated with these installation instructions run Loki as a single binary.

## Prerequisites

- [Docker](https://docs.docker.com/get-docker/)
- [Docker Compose](https://docs.docker.com/compose/install) (optional, only needed for the Docker Compose install method)

## Install with Docker on Linux

1. Create a directory called `loki`. Make `loki` your current working directory:

    ```bash
    mkdir loki
    cd loki
    ```

1. Copy and paste the following command into your command line to download `loki-local-config.yaml` to your `loki` directory. If necessary, update the Loki version numbers in the commands to match your version of Loki.

    ```bash
    wget https://raw.githubusercontent.com/grafana/loki/v3.6.0/cmd/loki/loki-local-config.yaml -O loki-config.yaml
    ```

1. Copy and paste the following command into your command line to start the Docker container using the configuration file you downloaded in the previous step. If necessary, update the Loki version numbers in the commands to match your version of Loki.

    ```bash
    docker run --name loki -d -v $(pwd):/mnt/config -p 3100:3100 grafana/loki:3.6.0 -config.file=/mnt/config/loki-config.yaml
    ```

    {{< admonition type="note" >}}
    The image is configured to run by default as user `loki` with UID `10001` and GID `10001`. You can use a different user, especially if you are using bind mounts, by specifying the UID with a `docker run` command and using `--user=UID` with a numeric UID suited to your needs.
    {{< /admonition >}}

    To send logs to Loki, consider using [Grafana Alloy](https://grafana.com/docs/alloy/latest/).

1. Verify that your containers are running:

    ```bash
    docker container ls
    ```

    You should see something similar to the following:

    ```bash

    CONTAINER ID   IMAGE                    COMMAND                  CREATED              STATUS              PORTS                                       NAMES
    cece1df84519   grafana/loki:3.6.0       "/usr/bin/loki -conf…"   About a minute ago   Up About a minute   0.0.0.0:3100->3100/tcp, :::3100->3100/tcp   loki
    ```

1. Verify that Loki is up and running.

    - To view readiness, navigate to http://localhost:3100/ready.
    - To view metrics, navigate to http://localhost:3100/metrics.

## Install with Docker on Windows

1. Copy and paste the following commands into your command line to download `loki-local-config.yaml` to your `loki` directory. Note that you will need to replace the `<local-path>` in the commands with your local path. If necessary, update the Loki version numbers in the commands to match your version of Loki.

    ```bash
    cd "<local-path>"
    export LOKI_VERSION="3.7.11"
    wget https://raw.githubusercontent.com/grafana/loki/v$LOKI_VERSION/cmd/loki/loki-local-config.yaml -O loki-config.yaml
    ```

1. Copy and paste the following command into your command line to start the Docker container using the configuration file you downloaded in the previous step. Note that you will need to replace the `<local-path>` in the commands with your local path. If necessary, update the Loki version numbers in the commands to match your version of Loki.

    ```bash
    docker run --name loki -d -v <local-path>:/mnt/config -p 3100:3100 grafana/loki:$LOKI_VERSION -config.file=/mnt/config/loki-config.yaml
    ```

    {{< admonition type="note" >}}
    The image is configured to run by default as user `loki` with UID `10001` and GID `10001`. You can use a different user, especially if you are using bind mounts, by specifying the UID with a `docker run` command and using `--user=UID` with a numeric UID suited to your needs.
    {{< /admonition >}}

    To send logs to Loki, consider using [Grafana Alloy](https://grafana.com/docs/alloy/latest/).

1. Verify that Loki is up and running.

    - To view readiness, navigate to http://localhost:3100/ready.
    - To view metrics, navigate to http://localhost:3100/metrics.

## Install with Docker Compose

Run the following commands in your command line. They work for Windows or Linux systems.

The Docker Compose configuration runs the following components, each in its own container:

- **Loki**, running all components in a single process ([monolithic mode](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/deployment-modes/#monolithic-mode)).
- **Gateway** (nginx), which receives requests and redirects them to the Loki container.
- **Grafana Alloy**, which scrapes sample log lines from flog and pushes them to Loki through the gateway.
- **flog**, a log generator that produces sample log lines.
- **Silo**, an S3-compatible object store that Loki uses for its index and chunks.
- **Grafana**, for visualizing the logs.

1. Create a directory called `loki`. Make `loki` your current working directory:

    ```bash
    mkdir loki
    cd loki
    ```

1. Copy and paste the following commands into your command line to download the `loki-config.yaml`, `alloy-local-config.yaml`, and `docker-compose.yaml` files.

    ```bash
    wget https://raw.githubusercontent.com/grafana/loki/v$LOKI_VERSION/examples/getting-started/docker-compose.yaml -O docker-compose.yaml
    wget https://raw.githubusercontent.com/grafana/loki/v$LOKI_VERSION/examples/getting-started/alloy-local-config.yaml -O alloy-local-config.yaml
    wget https://raw.githubusercontent.com/grafana/loki/v$LOKI_VERSION/examples/getting-started/loki-config.yaml -O loki-config.yaml
    ```

1. With `loki` as the current working directory, run the following `docker compose` command:

    ```bash
    docker compose up -d
    ```

    You should see something similar to the following:

    ```bash
    ✔ Network loki_loki        Created
    ✔ Container loki-silo-1    Started
    ✔ Container loki-flog-1    Started
    ✔ Container loki-loki-1    Started
    ✔ Container loki-gateway-1 Started
    ✔ Container loki-grafana-1 Started
    ✔ Container loki-alloy-1   Started
    ```

1. Verify that Loki is up and running.

    - To view readiness, navigate to http://localhost:3101/ready.
    - To view metrics, navigate to http://localhost:3101/metrics.

    {{< admonition type="note" >}}
    `http://localhost:3101` reaches the Loki container directly. The `gateway` container, which proxies push and query API requests, listens on `http://localhost:3100` but doesn't expose `/ready` or `/metrics`.
    {{< /admonition >}}
