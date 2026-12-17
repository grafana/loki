# Reading logs without reading the logs stream-ID column

A query reads the logs of a few streams from the logs sections of a data object.
The querier finds the exact rows of these streams from the streams section.
So it downloads fewer pages of the logs sections, and it does not read their stream-ID column.
This works for objects whose streams section has the `start_row` column.
The querier reads other objects by stream ID.
This page explains the idea and the steps.

## The problem

A logs section holds one row for each log line, sorted by stream ID.
Each column is split into pages, and each page holds a part of the rows.
The writer closes a page when it reaches a row count or a size.
So the columns of one section do not have the same page boundaries:

- The stream-ID column is small. Its pages reach the row count first, so they hold many rows.
- The message and metadata columns reach the size first, so their pages hold fewer rows.

To read the rows of a few streams, a reader can test the stream-ID column.
It uses the statistics of each stream-ID page to find the pages that hold a wanted stream.
It reads all rows of such a page, and it downloads every page of the other columns that overlaps
these rows.
The predicate then drops the rows of the other streams.

The diagram shows a section of 20,000 rows, where one mark is 500 rows.
Each stream-ID page holds 10,000 rows.
The wanted stream has 1,000 rows, and it is in the first stream-ID page.
The `pod` column is a metadata column.

```text
wanted rows       ...##...................................
stream-ID pages   |###################|-------------------  1 page
rows read         ====================....................
pod pages         |#############|#############|-----------  2 pages
message pages     |####|####|####|####|----|----|----|----  4 pages
```

The reader reads 10,000 rows to find 1,000 rows, and it downloads seven pages.
Most of these pages hold no wanted row.

Legend:

- In `wanted rows`, `#` is a wanted row.
- In `rows read`, `=` is a row that the reader reads.
- In the page lines:
  - `|` starts a page.
  - `#` is a downloaded page.
  - `-` is a page that the reader does not download.

## The idea

The streams section holds two numbers for each stream:

- `start_row` is the first row of the stream in the row sequence of the object.
- `rows` is the number of rows of the stream.

The logs sections of a data object hold its rows, sorted by stream ID.
So the rows of stream 1 come first, then the rows of stream 2, and so on.
The first row of a stream comes after the rows of all streams with a smaller ID.
The writer adds up the row counts and records the result in `start_row`.

The logs sections split the row sequence between them.
The planner adds up the row counts of the logs sections, and gets the first row of each section.
It clips the rows of a stream to each section.
It reads no row of a logs section to do this.

```text
streams section     stream 1      stream 2            stream 3
start_row, rows     0, 4          4, 6                10, 5

row sequence        [0 ...... 4)  [4 ........... 10)  [10 .......... 15)

logs section 0      [0 .................... 8)
logs section 1                                [8 ................... 15)
```

A query for streams 2 and 3 reads these rows, counted from the start of each section:

| Logs section | Stream | Rows |
|---|---|---|
| 0 | 2 | 4 to 8 |
| 1 | 2 | 0 to 2 |
| 1 | 3 | 2 to 7 |

A stream can span two sections, as stream 2 does.
The planner clips its range to each section.

## How a query runs

```mermaid
flowchart TD
    metastore["Metastore: the logs sections and stream IDs of the query"] --> planner["Planner: one run for each data object"]
    planner --> column{"Does the streams section have the start_row column?"}
    column -->|"no"| labels["Read the labels of the streams of the query"]
    labels --> match["One read task for each logs section, with its stream IDs<br/>The reader matches them against the stream-ID column"]
    column -->|"yes"| streams["Read the labels, start rows and row counts of the streams of the query<br/>At the same time, read the row count and stream ID range of each logs section from its metadata"]
    streams --> check{"Do the rows of each stream fit its logs section?"}
    check -->|"no"| fail["The query fails with an error"]
    check -->|"yes"| ranges["Compute the row ranges of the streams in each logs section"]
    ranges --> task["One read task for each logs section, with its row ranges"]
    task --> reader["Reader: download only the pages that hold these rows<br/>Skip the stream-ID column"]
    reader --> batches["Batches of rows<br/>The stream ID of each row comes from its row range"]
```

1. The metastore returns the logs sections and the stream IDs that the query needs.
2. The planner reads the streams of the query from the streams section.
   It needs their labels in any case.
   The same read returns the start row and the row count of each stream.
3. The planner opens all logs sections of the object, and reads their metadata.
   This runs while the streams read runs.
4. The planner computes the row ranges of the streams in each logs section.
   It puts them in the read task of the section.
5. The reader reads only the rows in the ranges.
   It does not download the stream-ID column.
6. The reader gives each row the ID of the stream whose range holds the row.
   The rest of the query needs this ID to find the labels of the stream.

An object without the `start_row` column goes the other way at step 2.
The planner puts the stream IDs in the read task, and the reader matches them against the
stream-ID column of the logs section.
The planner does not open the logs sections of such an object.
A writer that records no stream layout writes no `start_row` column.
A writer from before the column existed writes none either.

## What the layout must be

The row ranges are right only if the object has this layout:

- Each logs section is sorted by stream ID, in ascending order.
- The logs sections of the object follow each other in stream ID order.
- The `start_row` of a stream is the sum of the row counts of all streams with a smaller ID.
- The logs sections and the streams section hold the same rows.

The writer records `start_row` only when it records a stream layout in the streams section.
The recorded layout is the promise that the logs sections sort their rows by stream ID.
So the column and the sort order go together.
The streams builder returns an error when a stream does not have a larger ID than the stream
before it.
The logs builder returns an error from `Flush` when the streams did not arrive in sort order.

The planner does not trust the column without a check.
It checks the start rows of the streams that the query reads against the metadata of the logs
sections.
The check of the object fails when:

- A logs section is not sorted by stream ID, or has no rows or stream-ID statistics.
- The smallest stream ID of a logs section is below 1, or above its largest stream ID.
- A logs section does not start in the last stream of the section before it, or in the next stream.
- The streams are not sorted by ID, or a stream appears twice.
- The start row or the row count of a stream is negative.
- The rows of a stream end after the last row of the logs sections.
- A stream starts before the end of the stream before it.

The check of a logs section fails when:

- The layout holds no rows for a stream that the metastore lists.
- A stream has no rows in a section that the metastore lists it for.
- The ID of a stream is outside the stream ID range of the section.
- A stream is not the first stream of the section, and its rows start at the start of the section or
  before it.
- A stream is the first stream of the section, and its rows start after the start of the section.
- A stream is not the last stream of the section, and its rows end at the end of the section or
  after it.
- A stream is the last stream of the section, and its rows end before the end of the section.

When a check fails, the query fails with an error that names the object and the reason.
The checks read only metadata and the streams that the query reads.
They do not find a wrong start row of a stream inside a section, because the statistics hold only
the first and last stream of a section.
The reader trusts the writer for these streams.
A wrong start row gives the rows of such a stream the ID of another stream.

## Cost and effect

The same section, read by row ranges:

```text
wanted rows       ...##...................................
stream-ID pages   |-------------------|-------------------  0 pages
rows read         ...==...................................
pod pages         |#############|-------------|-----------  1 page
message pages     |####|----|----|----|----|----|----|----  1 page
```

The reader reads only the 1,000 wanted rows.
It downloads two pages, and it does not download any stream-ID page.
Most of the saving comes from the pod and message pages that the reader no longer downloads.
The stream-ID pages are only a small part of it.

| | Reading by stream ID | Reading by row ranges |
|---|---|---|
| Rows read | All rows of each stream-ID page that holds a wanted stream | Only the rows of the wanted streams |
| Other columns | Every page that overlaps these rows | Every page that overlaps the wanted rows |
| Stream-ID column | Downloaded and tested | Not downloaded |
| Extra work for each object | None | Open all logs sections of the object, and read their metadata |

- The saving is the pages that the reader no longer downloads for nothing.
  It is large when the query selects few streams.
  It is small when the query selects most of the streams of the object, because the wanted rows
  then fill most pages.
- The reading of the start rows adds no read. The planner reads every column of the streams it needs
  already, to get their labels.
- The reader never reads the stream-ID column when it has row ranges. It sets the stream ID from
  the ranges when the projection holds it. A projection of only the stream ID is an error. A query
  always projects the stream ID and the timestamp.
- The `total_bytes` of the query stats goes down, because the reader no longer counts the
  stream-ID column.
