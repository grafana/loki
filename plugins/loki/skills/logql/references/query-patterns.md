# Common LogQL patterns

Log lines containing a string:

```logql
{job="varlogs"} |= "error"
```

Exclude a string, then parse logfmt:

```logql
{app="api"} != "healthcheck" | logfmt | level="error"
```

JSON field filter:

```logql
{namespace="prod"} | json | status_code >= 500
```

Regex line filter:

```logql
{job="mysql"} |~ `(?i)timeout|timed out`
```

Error rate:

```logql
sum(rate({job="api"} |= "error" [5m])) by (service_name)
```

Count over a window:

```logql
count_over_time({job="api"}[1h])
```

Prefer narrowing with stream labels before expensive parsers or regexes.
