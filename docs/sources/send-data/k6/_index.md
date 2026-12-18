---
title: Using k6 for load testing
menuTitle:  k6 load testing 
description: Using k6 for load testing Loki.
aliases: 
- ../clients/k6/
- ./log-generation/
- ../clients/k6/log-generation/
weight:  900
---

# Using k6 for load testing

Grafana [k6](https://grafana.com/oss/k6/) is a modern load-testing tool.
Its clean and approachable scripting [API](https://grafana.com/docs/k6/latest/javascript-api/)
works locally or in the cloud.
Its configuration makes it flexible.

You can use k6's built-in [`http` module](https://grafana.com/docs/k6/latest/javascript-api/k6-http/)
to send requests directly to the [Loki HTTP API](https://grafana.com/docs/loki/<LOKI_VERSION>/reference/loki-http-api/),
simulating real-world load to test the scalability, reliability, and
performance of your Loki installation.

{{< admonition type="note" >}}
Previous versions of this page documented the `xk6-loki` k6 extension, which provided
a Loki-specific `k6/x/loki` JavaScript module. That extension is now
archived and unmaintained. These pages have been rewritten to use k6's standard
`http` module against Loki's HTTP API directly. This approach does not replicate the
extension's synthetic log generation, cardinality tooling, or Protobuf encoding;
load tests requiring those capabilities need custom JavaScript, as described on this
and the following pages.
{{< /admonition >}}

## Before you begin

[Install k6](https://grafana.com/docs/k6/latest/get-started/installation/).
No extensions or custom builds are required.

## Usage

Run a load test with the k6 binary:

```bash
k6 run test.js
```

`test.js` is a JavaScript load test.
Refer to the [k6 documentation](https://grafana.com/docs/k6/latest/) to get started.

## Pushing logs with the `http` module

The [Loki HTTP API](https://grafana.com/docs/loki/<LOKI_VERSION>/reference/loki-http-api/#ingest-logs)
accepts pushed log data as JSON at `POST /loki/api/v1/push`.
Each log line value requires a Unix epoch timestamp in **nanoseconds**, and the
request needs a `Content-Type: application/json` header.

**JavaScript load test example:**

```js
import http from 'k6/http';
import { check } from 'k6';

const BASE_URL = 'http://localhost:3100';

export default () => {
  const timestamp = `${Date.now()}000000`; // ns
  const payload = JSON.stringify({
    streams: [
      {
        stream: { app: 'my-app-name' },
        values: [[timestamp, 'log line example']],
      },
    ],
  });

  const res = http.post(`${BASE_URL}/loki/api/v1/push`, payload, {
    headers: { 'Content-Type': 'application/json' },
  });

  check(res, { 'successful write': (r) => r.status === 204 });
};
```

Refer to [Use k6 to load test the write path](../write-scenario/) and
[Use k6 to load test log queries](../query-scenario/) for more detailed examples,
including authentication headers and multi-tenancy.
