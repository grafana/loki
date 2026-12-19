# query-tee

query-tee is a proxy that sits between a client and several Loki backends.
It sends every write to every backend.
It sends every read to every backend except the secondary.
The secondary backend receives only the reads that the secondary backend strategy (`-secondary-backend.selection-strategy`) selects.
It returns the response of the primary backend to the client by default.
For a read on a registered route, you can pick the response of the secondary backend instead.
You can also pick the first successful response of the primary and the secondary backend.
It can compare the responses of two backends.

## Backends

`-backend.endpoints` is a comma-separated list of the backend endpoints. Each backend has one role:

| Role      | How to set it                            | Required | Count     |
| --------- | ---------------------------------------- | -------- | --------- |
| Primary   | `-primary-backend.hostname=<hostname>`   | Yes      | Exactly 1 |
| Secondary | `-secondary-backend.hostname=<hostname>` | No       | At most 1 |
| Other     | Listed in `-backend.endpoints` only      | No       | Any       |

To stop sending traffic to a backend, remove it from `-backend.endpoints`.

## Which backends receive the traffic

Every backend receives every write on a registered write route.
Every backend except the secondary receives every read on a registered read route.
The secondary receives the reads that the secondary backend strategy selects.
The role of a backend otherwise only decides which response the client gets and which responses the proxy compares.

| Traffic             | Backends that receive it                           | Response the client gets                         |
| ------------------- | -------------------------------------------------- | ------------------------------------------------ |
| Read routes         | All, but the secondary only for the selected reads | Picked by `-proxy.response-selection-strategy`   |
| Write routes (push) | All                                                | The primary's response, even when it is an error |
| Other routes        | The primary only                                   | The primary's response                           |

The proxy forwards other routes only when you set `-proxy.passthrough-non-registered-routes=true`.

## Which backend's response the client gets

`-proxy.response-selection-strategy=<strategy>` picks the response that the client gets for a read on a registered route.
Writes and passthrough routes always return the primary's response.

| Strategy    | Response the client gets                                                                   |
| ----------- | ------------------------------------------------------------------------------------------ |
| `primary`   | The primary's response, success or failure. This is the default.                           |
| `secondary` | The secondary's response, success or failure. There is no fallback to the primary.         |
| `fastest`   | The first success of the primary and the secondary. When both fail, the primary's failure. |

A response is a success when its status is 2xx and the proxy can decode the body.
A 4xx or 5xx status, a timeout and a transport error are failures.

With `fastest`, when the first answer is a failure, the client waits for the other backend.
Each backend request ends after `-backend.read-timeout` at the latest, counted from the start of the request.

The `secondary` and `fastest` strategies need `-secondary-backend.hostname`.
When the secondary backend strategy does not select a read, the secondary receives no request.
The client then gets the primary's response with every response selection strategy.

The `loki_querytee_responses_total` metric counts the responses that the client got on registered routes, by backend.
When the proxy compares responses, the `secondary pair` log line has a `returned_backend` field with the value `primary` or `secondary`.
The comparison does not depend on the response selection strategy.

## Which reads the secondary backend receives

`-secondary-backend.selection-strategy=<strategy>` sets the secondary backend strategy. The strategy selects the reads that the secondary backend receives:

| Strategy  | Reads that the secondary backend receives                                         |
| --------- | --------------------------------------------------------------------------------- |
| `all`     | Every read. This is the default.                                                  |
| `dataobj` | The range and instant queries that the secondary backend reads from data objects. |

The `dataobj` strategy applies the eligibility check of the query-frontend with the limits of the secondary backend's Loki cluster.
Set `-config.file=<path>` to the Loki config file of that cluster, and `-runtime-config.file=<path>` for per-tenant limits.
The proxy reads only the `limits_config` block of the config file.
Set `-dataobj.enabled` and `-dataobj.storage-lag` to the values of that cluster. They have the same names and defaults as the Loki flags.
When `-dataobj.enabled` is `false`, the strategy selects no read.
Set `-querier.stream-first-execution-enabled` to the value of that cluster. It has the same name and default as the Loki flag.
The flag follows the precedence of Loki: a flag that you set takes precedence over the `stream_first_execution_enabled` value of the `limits_config` block, and the `limits_config` value takes precedence over the default of the flag.
A value in a tenant override takes precedence over both.
The strategy selects a query when the query-frontend marks it eligible for data objects, whatever share of the time range data objects hold.

The `loki_querytee_secondary_backend_decisions_total` metric counts the reads by the decision to send them to the secondary backend, or the reason not to.
When more than one reason applies to a read, the `dataobj` strategy counts the first reason in this order:

1. `unsupported_request`: the read is not a range or instant metric query.
2. `outside_data_object_range`: the time range of the read is outside the time range that data objects hold.
3. `unsupported_query`: the query shape is not supported, or the query does not parse.

A query with an unsupported shape gets `data_objects_disabled` only when `-dataobj.enabled` is `false`. It never gets `stream_first_disabled`.

## Which backends get compared

When you set `-proxy.compare-responses=true`, the proxy compares the secondary's response with the primary's response.
This flag requires you to also set `-secondary-backend.hostname=<hostname>`.
The proxy never compares other backends.
The proxy compares only the reads that the secondary backend receives.

The proxy compares only the following routes:

- `/loki/api/v1/query_range`
- `/loki/api/v1/query`
- `/api/prom/query`

The proxy compares in the background after the backends have answered, so the comparison adds no latency for the client.

The `loki_querytee_responses_compared_total` metric counts the comparisons by `result` and `cause`:

| Result     | Meaning                                                                                                                     |
| ---------- | --------------------------------------------------------------------------------------------------------------------------- |
| `match`    | The responses are equal.                                                                                                    |
| `mismatch` | The responses differ.                                                                                                       |
| `fail`     | The secondary request failed, the secondary did not answer with status 200, or the comparator could not compare the bodies. |
| `skipped`  | The primary failed or did not answer with status 200, or no samples remain after the proxy skips samples.                   |

The `cause` label says how the bodies differ for a `mismatch`.
For a `fail` or a `skipped` pair, it says why the proxy could not compare the bodies.
When a backend failed, the cause describes the secondary for a `fail`, and the primary for a `skipped` pair:

| Cause                                | Result            | Meaning                                                                                         |
| ------------------------------------ | ----------------- | ----------------------------------------------------------------------------------------------- |
| `timeout`                            | `fail`, `skipped` | The backend did not answer before its timeout.                                                  |
| `transport`                          | `fail`, `skipped` | The request to the backend failed before a response arrived, for a reason other than a timeout. |
| `http_4xx`                           | `fail`, `skipped` | The backend answered with a 4xx status.                                                         |
| `http_5xx`                           | `fail`, `skipped` | The backend answered with a 5xx status.                                                         |
| `http_other`                         | `fail`, `skipped` | The backend answered with another status that is not 200.                                       |
| `compare_error`                      | `fail`            | The comparator could not compare the bodies.                                                    |
| `status_mismatch`                    | `mismatch`        | The `status` fields of the response bodies differ, for example `success` and `error`.           |
| `result_type_mismatch`               | `mismatch`        | The `resultType` fields of the response bodies differ.                                          |
| `metric_count_mismatch`              | `mismatch`        | The responses have a different number of series.                                                |
| `metric_missing`                     | `mismatch`        | A series of the primary's response is missing from the secondary's response.                    |
| `sample_count_mismatch`              | `mismatch`        | A series has a different number of samples.                                                     |
| `sample_value_mismatch`              | `mismatch`        | A sample has a different value.                                                                 |
| `sample_timestamp_mismatch`          | `mismatch`        | A sample has a different timestamp.                                                             |
| `stream_count_mismatch`              | `mismatch`        | The responses have a different number of streams.                                               |
| `stream_missing`                     | `mismatch`        | A stream of the primary's response is missing from the secondary's response.                    |
| `stream_entry_count_mismatch`        | `mismatch`        | A stream has a different number of entries.                                                     |
| `stream_timestamp_mismatch`          | `mismatch`        | An entry has a different timestamp.                                                             |
| `stream_line_mismatch`               | `mismatch`        | An entry has a different line.                                                                  |
| `structured_metadata_count_mismatch` | `mismatch`        | An entry has a different number of structured metadata pairs.                                   |
| `structured_metadata_mismatch`       | `mismatch`        | An entry has different structured metadata.                                                     |
| `parsed_labels_count_mismatch`       | `mismatch`        | An entry has a different number of parsed label pairs.                                          |
| `parsed_labels_mismatch`             | `mismatch`        | An entry has different parsed labels.                                                           |

The `cause` is empty for a `match`, and for a `skipped` pair when no samples remain.

The proxy skips the samples from the last `-proxy.compare-skip-recent-samples` (default 60s) and the samples before `-proxy.compare-skip-samples-before`.

When several `result` rows apply, the proxy checks the cases in this order and uses the first that matches: the primary request failed, the secondary request failed, the primary status is not 200, the secondary status is not 200.

The `loki_querytee_secondary_backend_stats_ratio` metric observes the ratio of a query stat of the secondary over the same stat of the primary.
The proxy observes it for each compared pair when both backends return a decoded response.
It skips a stat when the primary value of that stat is zero.

| Label                  | Values                                                                              |
| ---------------------- | ----------------------------------------------------------------------------------- |
| `route`                | The route of the compared request.                                                  |
| `stat`                 | `bytes_processed`, `exec_time`, `querier_wall_time`                                 |
| `primary_bucket_stat`  | The stat whose primary value picks `primary_bucket`. Same values as `stat`.         |
| `primary_bucket`       | The bucket of the primary value of `primary_bucket_stat`, listed in the next table. |
| `queriers_load_status` | `both_idle`, `primary_busy`, `secondary_busy`, `both_busy`                          |
| `result_cache_status`  | `both_miss`, `primary_hit`, `secondary_hit`, `both_hit`                             |

The proxy observes the ratio of each stat once per pair, with the bucket of the primary value of the same stat.
So `primary_bucket_stat` equals `stat`.

The proxy observes the ratio of `exec_time` a second time, with the bucket of the bytes that the primary processed.
Here `primary_bucket_stat` is `bytes_processed`.
This ratio compares the execution times, grouped by the bytes that the primary processed.

In PromQL, select on both `stat` and `primary_bucket_stat`.
A selector on `stat="exec_time"` alone matches two series for each pair, so a sum over it counts each pair twice.
A selector on `primary_bucket` alone matches the series of more than one stat.

The `primary_bucket` label has a different set of values for each `primary_bucket_stat`.
Each bucket holds the values above the previous bucket, up to and including its upper bound.
So a `less_than_` bucket also holds a value equal to its bound.
The sizes are decimal: 1 GB is 10^9 bytes.

| `primary_bucket_stat` | `primary_bucket`  | Primary value              |
| --------------------- | ----------------- | -------------------------- |
| `bytes_processed`     | `zero`            | 0                          |
| `bytes_processed`     | `less_than_1gb`   | Above 0, up to 1 GB        |
| `bytes_processed`     | `1gb_to_10gb`     | Above 1 GB, up to 10 GB    |
| `bytes_processed`     | `10gb_to_100gb`   | Above 10 GB, up to 100 GB  |
| `bytes_processed`     | `100gb_to_1tb`    | Above 100 GB, up to 1 TB   |
| `bytes_processed`     | `more_than_1tb`   | Above 1 TB                 |
| `exec_time`           | `less_than_100ms` | At most 100 ms             |
| `exec_time`           | `100ms_to_500ms`  | Above 100 ms, up to 500 ms |
| `exec_time`           | `500ms_to_1s`     | Above 500 ms, up to 1 s    |
| `exec_time`           | `1s_to_5s`        | Above 1 s, up to 5 s       |
| `exec_time`           | `5s_to_10s`       | Above 5 s, up to 10 s      |
| `exec_time`           | `10s_to_30s`      | Above 10 s, up to 30 s     |
| `exec_time`           | `30s_to_60s`      | Above 30 s, up to 60 s     |
| `exec_time`           | `more_than_60s`   | Above 60 s                 |
| `querier_wall_time`   | `less_than_100ms` | At most 100 ms             |
| `querier_wall_time`   | `100ms_to_500ms`  | Above 100 ms, up to 500 ms |
| `querier_wall_time`   | `500ms_to_1s`     | Above 500 ms, up to 1 s    |
| `querier_wall_time`   | `1s_to_5s`        | Above 1 s, up to 5 s       |
| `querier_wall_time`   | `5s_to_10s`       | Above 5 s, up to 10 s      |
| `querier_wall_time`   | `10s_to_30s`      | Above 10 s, up to 30 s     |
| `querier_wall_time`   | `30s_to_60s`      | Above 30 s, up to 60 s     |
| `querier_wall_time`   | `1m_to_5m`        | Above 60 s, up to 5 min    |
| `querier_wall_time`   | `5m_to_30m`       | Above 5 min, up to 30 min  |
| `querier_wall_time`   | `more_than_30m`   | Above 30 min               |

The `zero` bucket only appears with `primary_bucket_stat="bytes_processed"` and a `stat` other than `bytes_processed`.
The proxy skips the `bytes_processed` ratio when the primary processed no bytes, so that stat never has the `zero` bucket.

The `bytes_processed` stat is the `totalBytesProcessed` field of the query summary.
The `exec_time` stat is the execution time of the query in the query-frontend.
The `querier_wall_time` stat is the sum of the wall times of all the queriers that ran the query, so it is longer than `exec_time` when the query runs in parallel on many queriers.

A backend is busy when its query waited more than 100ms in the queue.
A backend hits the cache when the range query, instant metric or log results cache of its query-frontend found at least one entry.

To also report the number of missing series in the `loki_querytee_missing_metrics_series` metric, set `-proxy.compare-report-missing-series=true`.
This flag requires `-proxy.compare-responses=true`.
