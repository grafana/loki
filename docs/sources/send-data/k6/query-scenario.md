---
title: Use k6 to load test log queries
menuTitle:  Query testing
description: Using k6 to load test the read path (queries).
aliases: 
- ../../clients/k6/query-scenario/
weight: 930
---
# Use k6 to load test log queries

When designing a test scenario for load testing the read path of a Loki
installation, it is important to know what types of queries you expect.

## Supported query types

Loki has 5 types of queries:

* instant query
* range query
* labels query
* label values query
* series query

In a real-world use-case, such as querying Loki using it as a Grafana
data source, all of these queries are used. Each of them has a different
[API](https://grafana.com/docs/loki/<LOKI_VERSION>/reference/loki-http-api/) endpoint, which
you can call directly with k6's built-in [`http` module](https://grafana.com/docs/k6/latest/javascript-api/k6-http/).

{{< admonition type="note" >}}
Query endpoints take Unix epoch timestamps in **seconds** for the `start`,
`end`, and `time` parameters. This differs from the push endpoint, which
requires **nanoseconds**. Refer to [Use k6 to load test the write path](../write-scenario/)
for a push example.
{{< /admonition >}}

Because k6 does not have built-in support for query string parameter objects,
all examples on this page build the URL string directly using
`encodeURIComponent()` for values that may contain special characters
(for example, LogQL expressions with braces and pipes).

### Instant query

Instant queries can be executed with a `GET` request to
[`/loki/api/v1/query`](https://grafana.com/docs/loki/<LOKI_VERSION>/reference/loki-http-api/#query-logs-at-a-single-point-in-time).
`limit` is the maximum number of entries to return; pass `0` for no limit.

**JavaScript example code fragment:**

```javascript
export default () => {
  const query = encodeURIComponent(`rate({app="my-app-name"} | logfmt | level="error" [5m])`);
  http.get(`${BASE_URL}/loki/api/v1/query?query=${query}&limit=100`, {
    headers: HEADERS,
  });
}
```

### Range query

Range queries can be executed with a `GET` request to
[`/loki/api/v1/query_range`](https://grafana.com/docs/loki/<LOKI_VERSION>/reference/loki-http-api/#query-logs-within-a-range-of-time).
`limit` is the maximum number of entries to return; pass `0` for no limit.

**JavaScript example code fragment:**

```javascript
export default () => {
  const end = Math.floor(Date.now() / 1000); // seconds
  const start = end - 15 * 60; // 15m ago
  const query = encodeURIComponent(`{app="my-app-name"} | logfmt | level="error"`);
  http.get(`${BASE_URL}/loki/api/v1/query_range?query=${query}&start=${start}&end=${end}&limit=100`, {
    headers: HEADERS,
  });
}
```

### Labels query

Labels queries can be executed with a `GET` request to
[`/loki/api/v1/labels`](https://grafana.com/docs/loki/<LOKI_VERSION>/reference/loki-http-api/#query-labels).

**JavaScript example code fragment:**

```javascript
export default () => {
  const end = Math.floor(Date.now() / 1000);
  const start = end - 10 * 60; // 10m ago
  http.get(`${BASE_URL}/loki/api/v1/labels?start=${start}&end=${end}`, {
    headers: HEADERS,
  });
}
```

### Label values query

Label values queries can be executed with a `GET` request to
[`/loki/api/v1/label/<name>/values`](https://grafana.com/docs/loki/<LOKI_VERSION>/reference/loki-http-api/#query-label-values).

**JavaScript example code fragment:**

```javascript
export default () => {
  const end = Math.floor(Date.now() / 1000);
  const start = end - 10 * 60; // 10m ago
  http.get(`${BASE_URL}/loki/api/v1/label/app/values?start=${start}&end=${end}`, {
    headers: HEADERS,
  });
}
```

### Series query

Series queries can be executed with a `GET` request to
[`/loki/api/v1/series`](https://grafana.com/docs/loki/<LOKI_VERSION>/reference/loki-http-api/#query-streams).
Pass the label matchers as the `match[]` query parameter, using plain LogQL
selector syntax.

**JavaScript example code fragment:**

```javascript
export default () => {
  const end = Math.floor(Date.now() / 1000);
  const start = end - 10 * 60; // 10m ago
  const matcher = encodeURIComponent(`{app=~"loki-.*"}`);
  http.get(`${BASE_URL}/loki/api/v1/series?match[]=${matcher}&start=${start}&end=${end}`, {
    headers: HEADERS,
  });
}
```

## Metrics

k6's `http` module reports standard built-in metrics, such as `http_req_duration`
and `http_req_failed`, in the
[end-of-test summary](https://grafana.com/docs/k6/latest/results-output/end-of-test/).
If you need Loki-specific metrics, such as the quantity of bytes or log lines
processed by a query, define [custom metrics](https://grafana.com/docs/k6/latest/using-k6/metrics/create-custom-metrics/)
(for example, a `Trend`) and populate them from fields in the response body,
such as `data.stats.summary.bytesProcessedPerSecond` and
`data.stats.summary.linesProcessedPerSecond`
(see [Loki HTTP API: statistics](https://grafana.com/docs/loki/<LOKI_VERSION>/reference/loki-http-api/)).

## Labels pool

Keep a consistent pool of label names and values that both your write and
read test scenarios use, so read queries are more likely to find matching
data. Define the pool as a plain JavaScript array or object in your script,
and randomly select labels from it when building push payloads and queries.

**JavaScript example code fragment:**

```javascript
const APP_VALUES = ["app-1", "app-2", "app-3", "app-4", "app-5"];
const NAMESPACE_VALUES = ["dev", "staging"];

function randomChoice(items) {
  return items[Math.floor(Math.random() * items.length)];
}

export default function () {
  let app = randomChoice(APP_VALUES);
  let namespace = randomChoice(NAMESPACE_VALUES);
  const end = Math.floor(Date.now() / 1000);
  const start = end - 15 * 60;
  const query = encodeURIComponent(`{app="${app}", namespace="${namespace}"} | logfmt | level="error"`);
  http.get(`${BASE_URL}/loki/api/v1/query_range?query=${query}&start=${start}&end=${end}&limit=0`, {
    headers: HEADERS,
  });
}
```

## JavaScript example

A more complex read scenario mixes multiple query types at configurable
ratios, for example:

```javascript
const queryTypeRatioConfig = [
  {
    ratio: 0.1,
    item: readLabels
  },
  {
    ratio: 0.1,
    item: readLabelValues
  },
  {
    ratio: 0.1,
    item: readSeries
  },
  {
    ratio: 0.5,
    item: readRange
  },
  {
    ratio: 0.2,
    item: readInstant
  },
];
```

This configuration would execute approximately

- 10% labels requests
- 10% label values requests
- 10% requests for series
- 50% range queries
- 20% instant queries

during a test run. Implement `readLabels`, `readLabelValues`, `readSeries`,
`readRange`, and `readInstant` as functions that call the corresponding
endpoint using the `http` module, as shown in the examples on this page, and
pick a function for each iteration using a weighted random choice based on
`ratio`.
