# Stream selector

The dataobj metastore finds the logs sections that hold the streams of a query.
This document defines the terms that the metastore code and its comments use for the stream
selector of a query.

## Terms

A **stream selector** is the list of label matchers of a query, such as `{app="loki", env!="dev"}`.
In Go it is a `[]*labels.Matcher`, and the type that evaluates it is `streamSelector`.

A **selector** is one label matcher of a stream selector.
A selector is either a filter or a matcher.

A **filter** is a selector that matches the empty value.
`env!="dev"`, `env!~"dev|prod"`, `env=""` and `env=~"a|"` are filters.
A filter also matches the streams that lack its label, because a missing label reads as the empty
value.
`env!="dev"` keeps a stream with `env="prod"`, and also a stream that has no `env` label.
LogQL splits a stream selector the same way and calls the filters "filters".

A **matcher** is any other selector.
`app="loki"`, `app=~"lo.*"`, `app=~".+"` and `app!=""` are matchers.
A matcher selects the streams that have its label with a matching value.
A matcher never matches a stream that lacks its label.
One exception: `=~".*"` matches the empty value, but the metastore keeps it as a matcher.
LogQL drops it.

A filter is not a LogQL **label filter**.
A label filter is a stage of the log pipeline, such as `| level="error"`.
The metastore calls the label filters that a query pushes down **predicates**.
An **equality predicate** tests a label for one value, such as `trace_id="abc"`.

The postings that the metastore reads have these terms:

- A **postings section** is a section of an index object. It holds postings rows.
- A **label row** is a postings row of kind label. It maps a label name, a label value and a logs
  section to the streams of that section that have the label with that value.
  It stores the streams as a bitmap of stream IDs, and the time range of the streams.
- A **logs section** is a section of a data object. A label row says which of its streams match.
