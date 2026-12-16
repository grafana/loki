# Reading logs without reading the logs stream-ID column

A query reads the logs of a few streams from the logs sections of a data object.
The querier finds the exact rows of these streams from the streams section.
So it downloads fewer pages of the logs sections, and it does not read their stream-ID column.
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
It keeps all rows of such a page, and it downloads every page of the other columns that overlaps
these rows.

The diagram shows a section of 20,000 rows, where one mark is 500 rows.
Each stream-ID page holds 10,000 rows.
The wanted stream has 1,000 rows, and it is in the first stream-ID page.
The `pod` column is a metadata column.

Legend:

- In `wanted rows`, `#` is a wanted row.
- In `rows kept`, `=` is a kept row.
- In the page lines:
  - `|` starts a page.
  - `#` is a downloaded page.
  - `-` is a page that the reader does not download.

```text
wanted rows       ...##...................................
stream-ID pages   |###################|-------------------  1 page
rows kept         ====================....................
pod pages         |#############|#############|-----------  2 pages
message pages     |####|####|####|####|----|----|----|----  4 pages
```

The reader keeps 10,000 rows to find 1,000 rows, and it downloads seven pages.
Most of these pages hold no wanted row.

## The idea

The streams section holds the number of rows of each stream.
The logs sections of a data object hold its rows, sorted by stream ID.
So the rows of stream 1 come first, then the rows of stream 2, and so on.
The first row of a stream comes after the rows of all streams with a smaller ID.

The planner adds up the row counts and gets the row range of each stream.
It reads no row of a logs section to do this.

```text
streams section     stream 1      stream 2            stream 3
rows of each stream 4 rows        6 rows              5 rows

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
    planner --> counts["Read the rows of each stream from the streams section"]
    planner --> bounds["Read the row count and stream ID range of each logs section from its metadata"]
    counts --> check{"Does the layout hold?"}
    bounds --> check
    check -->|"no"| fail["The query fails with an error"]
    check -->|"yes"| ranges["Compute the row ranges of the streams in each logs section"]
    ranges --> task["One read task for each logs section, with its row ranges"]
    task --> reader["Reader: download only the pages that hold these rows<br/>Skip the stream-ID column"]
    reader --> batches["Batches of rows<br/>The stream ID of each row comes from its row range"]
```

1. The metastore returns the logs sections and the stream IDs that the query needs.
2. The planner reads the row count of each stream and the layout of the logs sections.
   It checks that the layout holds.
3. The planner computes the row ranges of the streams in each logs section.
   It puts them in the read task of the section.
4. The reader reads only the rows in the ranges.
   It does not download the stream-ID column.
5. The reader gives each row the ID of the stream whose range holds the row.
   The rest of the query needs this ID to find the labels of the stream.

## What the layout must be

The row ranges are right only if the object has this layout:

- Each logs section is sorted by stream ID, in ascending order.
- The logs sections of the object follow each other in stream ID order.
- The streams section numbers the streams 1, 2, 3, and so on, and records a layout.
  The recorded layout says that the logs sections sort their rows by these IDs.
- The streams section and the logs sections hold the same number of rows.
- The first row of each logs section is in its first stream.
  The last row is in its last stream.

The checks read only metadata and the streams section.
When a check fails, the query fails with an error that names the object and the reason.
There is no fallback to reading the stream-ID column.
Objects from older builders can fail the checks.
They did not record the layout, or they counted duplicate lines that they dropped later.

## Cost and effect

The same section, read by row ranges:

```text
wanted rows       ...##...................................
stream-ID pages   |-------------------|-------------------  0 pages
rows kept         ...==...................................
pod pages         |#############|-------------|-----------  1 page
message pages     |####|----|----|----|----|----|----|----  1 page
```

The reader keeps only the 1,000 wanted rows.
It downloads two pages, and it does not download any stream-ID page.
Most of the saving comes from the pod and message pages that the reader no longer downloads.
The stream-ID pages are only a small part of it.

| | Reading by stream ID | Reading by row ranges |
|---|---|---|
| Rows kept | All rows of each stream-ID page that holds a wanted stream | Only the rows of the wanted streams |
| Other columns | Every page that overlaps these rows | Every page that overlaps the wanted rows |
| Stream-ID column | Downloaded and tested | Not downloaded |
| Extra work for each object | None | Read the row counts of the streams section and the metadata of all logs sections of the object |

- The saving is the pages that the reader no longer downloads for nothing.
  It is large when the query selects few streams.
  It is small when the query selects most of the streams of the object, because the wanted rows
  then fill most pages.
- The reader never reads the stream-ID column when it has row ranges. It sets the stream ID from
  the ranges when the projection holds it. A projection of only the stream ID is an error. A query
  always projects the stream ID and the timestamp.
- The `total_bytes` of the query stats goes down, because the reader reads fewer bytes.
