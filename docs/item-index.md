# Rebuildable item index

Markdown files remain authoritative. `.ostraka/cache/items.sqlite` is a
rebuildable read index using the pure-Go SQLite driver; it needs no cgo or
external SQLite executable. Existing item and journal writes are unchanged.

Each row holds the source's relative path and SHA-256, a parsed item, and a
separate summary. The summary contains metadata, mention IDs, turn count,
last activity time, and the ordinal of the last user turn. Its body and turns
are empty. All content-derived values in a row come from the exact bytes
identified by that row's hash. Inherited groups and backlinks are derived
across rows at query time: a child's unchanged hash cannot validate its
parent's group or another file's mention of it.

Before each listing, the index streams and hashes every source file, including
the archive. Unchanged rows reuse their parsed data; changed files are read
and parsed, and the resulting row is replaced in a transaction. Removed paths
are deleted. Each reconciliation is serialized with SQLite's write lock;
readers obtain one committed index snapshot. The item parser's existing
bounded retries handle moves between directories. Filesystem writes can still
race reads, just as with the original file store: this is not a transactional
snapshot of all authoritative files. Dispatch admission still rechecks the
source under the existing item mutation lock.

Hashing on every query is deliberate. Size/mtime comparisons alone can miss
manual edits with preserved metadata. A changed file is rehashed after reading
its contents so that replacement between verification and parsing cannot
associate one version's hash with another version's data. Hashing uses a shared
streaming buffer rather than allocating a whole history for unchanged files.

The index is stored outside the TUI's watched state directories so its own
updates do not trigger reload loops. Index errors fall back to the source
parser; optional debug logging records `store.index.fallback`. Unparsable
source files disappear from listings rather than retaining an old valid row,
matching the original listing behavior. A changed invalid file is reconsidered
on its next query. Malformed cached payloads are repaired from source. A
schema-version change drops and rebuilds the derived table; increment
`indexVersion` whenever parsing or derivation semantics change.

To force a rebuild, stop Ostraka and remove `.ostraka/cache/`. The next listing
recreates it from the files. This also recovers a corrupt SQLite database;
index deletion is never required for correctness because queries fall back to
file parsing. The index contains conversation text, so treat it as project
content when handling backups or deleting sensitive material.

## SQL query APIs

The current schema retains ID, parent, status, mode, and channel columns, with
indexes on ID, parent/status, status, and mode, plus a compact FTS5 trigram
search index. `IndexedItem(id)` verifies
source hashes and decodes only the requested conversation. Other item payloads
are not selected or decoded. The authoritative `GetItem` path is unchanged.

`SearchItemIDs(terms)` returns IDs rather than materializing conversation text
in Go. Terms are ANDed, case-insensitive literal substrings, preserving the
TUI vocabulary (metadata, inherited group, body, reply actors and contents).
Terms of three or more runes use one trigram as an indexed candidate filter;
SQL `instr` checks the complete term. Short terms use `instr` without a trigram
filter. This preserves punctuation, Unicode, quoted phrases, and cross-field
matches without imposing token/word search behavior. FTS positions are omitted
because only candidate membership is needed. Using every overlapping trigram
as a positional phrase was slower on the repeated-history benchmark.

Search prefixes/suffixes belong to the file's verified hash. Resolved groups
depend on other verified rows; reconciliation updates affected search entries
in SQL when group inheritance changes, without decoding their conversations.
Deletions, moves, invalid sources and duplicate-ID canonical paths are handled
consistently with listings. SQL/schema failures use the source-backed fallback.
These APIs reconcile and query inside the same SQLite transaction.

## Current scope and remaining work

Supervisor startup scans, activity wake detection, goal polling, and goal-child
selection use summary queries. The last-user-turn ordinal preserves detection
of newly appended user turns without loading the conversation. Full item
listings reuse indexed parsed items. `GetItem`, mutations, and dispatch still
read authoritative files directly.

The TUI uses summary-only list snapshots, including the metadata needed for
activity ordering, agent wake controls, family grouping and session pickers.
Schema version 3 adds last-agent-activity metadata. List projections are derived
state and are excluded from public item JSON and Markdown writes.

Only the selected conversation is loaded, asynchronously, and its contents are
cached by source hash. Live refreshes reuse that version. Responses for another
selection or source revision cannot overwrite the current reading pane. A
source revision overtaking the list triggers a metadata reload before display.
New replies retain bottom-following, scroll position and notification behavior.

Text filters use asynchronous SQL ID searches with a 35 ms debounce; outdated
debounce events do no SQL work. Field-only filters stay local. Query generations
reject stale results, including results predating a durable list reload, and
canceling the filter restores the prior query and selection after any pending
search completes. No eager full-history search strings are built in the normal
TUI path. Reparent/review destination picker fallbacks also use summaries.

Remaining audit work covers relationship and scheduler callers that can use
targeted SQL metadata queries, and redundant reconciliation between related
reads. These APIs still hash source files for each independent read.

A cold rebuild and every changed long item still require a full parse. With
whole-file Markdown rewrites, adding a turn invalidates that item's hash and
requires reparsing its history. Avoiding that would require a separate storage
or incremental-parser design. Hash verification also remains proportional to
total source bytes, even for unchanged files; this implementation does not
claim constant-time polling or file-open-free startup.

## Microbenchmark

```sh
go test ./internal/store -run '^$' -bench '^BenchmarkItemIndex$' -benchtime=1s -count=3
```

The fixture has one archived item with 2,000 approximately 1 KB replies and
100 children with 10 replies each (all archived). Setup and initial index
construction are excluded. All warm index queries include source hashing.
The parsing baseline uses the same relationship assembly as the indexed paths
and avoids the original repeated parent parsing, making it a conservative
comparison. This measures store reads, not end-to-end startup or typing latency.

On Linux amd64, Intel Core Ultra 7 265H, Go 1.26.5 (2026-12-05), medians of three
runs were:

| Read path | ms/op | MB allocated/op |
| --- | ---: | ---: |
| Parse source files | 143.14 | 23.74 |
| Warm full indexed items | 39.38 | 13.19 |
| Warm indexed summaries | 4.31 | 0.78 |

MB means decimal megabytes, not retained heap. Summary queries were about 33x
faster than reparsing for this fixture. Cold rebuilds, provider work, filesystem
watching, rendering, and initial search-string construction are not timed here.

### Search and selected-conversation queries

The same fixture now also benchmarks common-phrase search and fetching just
one ten-reply child. In a later three-repetition run of the final SQL queries:

| Read path | ms/op | MB allocated/op |
| --- | ---: | ---: |
| Full indexed items plus building/searching strings in Go | 46.53 | 38.09 |
| SQL search including reconciliation/hash verification | 10.58 | 0.76 |
| SQL search only, open connection, no reconciliation | 4.08 | 0.013 |
| Selected ten-reply child including reconciliation | 5.00 | 0.96 |

The phrase matches all 101 items, so this includes a deliberately broad result
set. The selected-item result is for a small child, not the 2,000-reply root.
Query-only timings exclude opening the database, source hashing and metadata
reconciliation; they make the actual SQL work visible separately. Timing
variation between runs is expected; compare paths in the same run.

```sh
go test ./internal/store -run '^$' -bench '^BenchmarkItemIndex/(full-text-search|indexed-search|sql-search-only|indexed-selected)$' -benchtime=1s -count=3
```

## TUI benchmark

```sh
go test ./internal/tui -run '^$' -bench '^BenchmarkTUIIndexedReads$' -benchtime=1s -count=3
```

The warm fixture adds a small active item to the archived 101-item/3,000-reply
fixture, so startup selects a small conversation while the long history is
archived. The eager baseline reproduces the previous full-item load and eager
search-string construction. Measurements include applying the list snapshot to
the model. Medians of three runs on the same machine:

| TUI operation | Time | Allocated/op |
| --- | ---: | ---: |
| Eager list load/apply | 44.08 ms | 34.93 MB |
| Summary list load/apply | 5.59 ms | 1.41 MB |
| Summary list plus selected conversation | 11.31 ms | 2.54 MB |
| Eager filter-key work | 6.10 ms | 61.9 KB |
| SQL filter-key scheduling with debounce | 1.08 us | 648 B |

Filter-key timings measure applying a newly typed missing-text query to the
model, not terminal repainting or SQL execution. SQL commands run off the event
loop; results arrive after the debounce interval plus background read/query
time. The debounce was benchmarked separately after the list benchmark run.
These are warm read-path measurements, not cold process-startup guarantees.

## Targeted metadata queries

Filtered summary reads apply channel/status/group/parent/mode predicates in
SQL before decoding summaries. Goal polling queries only goal-mode rows;
active-root child scheduling queries the parent's pending-agent children.
The supervisor also queries pending-agent rows at startup and periodically
to recover saved dispatch requests without a notification.
An indexed mention table supplies backlinks from the whole canonical
collection, even when the mentioning item is outside the filter.
Schema version 4 rebuilds this table from the same hashed source bytes.

Query-only reconciliation hashes all sources but does not decode unrelated
summaries on unchanged reads. Source changes still reconcile inherited groups
across the collection before executing the query. Unfiltered summary lists
retain the bulk projection path: benchmarking found that SQL plus backlink
assembly was slower for a request that needs every summary.

On the 101-item/3,000-reply fixture, three repetitions measured median
goal-discovery reads of 4.14 ms / 790 KB for the previous bulk metadata read
and 2.56 ms / 283 KB for the targeted SQL read (no goal present). Both include
source verification. Reproduce with:

```sh
go test ./internal/store -run '^$' -bench '^BenchmarkItemIndex/(legacy-goal-summaries|sql-goal-summaries)$' -benchtime=1s -count=3
```

These numbers measure eliminating unrelated summary decoding, not eliminating
archive file opens/hashing. SQL search also uses this reconciliation path.

Selected-conversation reads also use query-only reconciliation. SQL supplies
inherited group and backlinks without decoding all summaries.
MentionedItems/BacklinkItems check existence in the verified index and decode
only matching conversations; index errors retain the source-parser fallback.
This avoids GetItem's parent-history parse during a relationship lookup.

For the same fixture, medians across three runs were:

| Read | Before | After | Allocations before/after |
| --- | ---: | ---: | ---: |
| Selected ten-reply child | 4.24 ms | 2.76 ms | 1.01 MB / 0.33 MB |
| Outgoing mentions, no existing targets | 91.3 ms | 5.38 ms | 28.41 MB / 0.28 MB |

The outgoing benchmark uses a child whose replies mention a missing ID. It
measures avoiding unrelated histories, not the cost of returning many large
matching conversations. The legacy baseline includes the former authoritative
GetItem call, whose group inheritance parses the long parent. Reproduce with:

```sh
go test ./internal/store -run '^$' -bench '^BenchmarkItemIndex/(indexed-selected|legacy-mentioned|sql-mentioned)$' -benchtime=1s -count=3
```

The selected baseline must be run on the revision preceding this optimization;
the legacy-mentioned case retains the old algorithm for direct comparison.

## Lifecycle and ordering reads

Filtered ListItems calls select matching payloads in SQL before decoding.
Goal-child turn reconciliation uses a parent filter. Dispatch relationship
headers, root closure/deletion checks, child ordering, backlog ordering, and
reparent validation use summary metadata. Backlog family ordering retains
summary last-activity timestamps, including archived-child replies.
Reparenting hydrates only rewritten items from authoritative files under the
item mutation lock; summary projections are never used as write payloads.

On the same fixture, three-run median measurements were:

| Read | Former broad read | Targeted/summary read |
| --- | ---: | ---: |
| All 100 direct-child conversations | 29.1 ms / 13.44 MB | 18.7 ms / 4.73 MB |
| Backlog order, no backlog roots | 29.4 ms / 13.44 MB | 4.15 ms / 1.09 MB |
| Reparent validation | 29.3 ms / 13.48 MB | 4.15 ms / 1.12 MB |

Reparent timing compares the former full-list/map construction with a rejected
self-move through the actual metadata validation path; it excludes successful
mutation, history hydration, and journal writes. Child reads still return all
100 matching histories. These are warm store reads, not end-to-end UI timings.

```sh
go test ./internal/store -run '^$' -bench '^BenchmarkItemIndex/(legacy-children|sql-children|legacy-backlog|summary-backlog|legacy-reparent-validation|summary-reparent-validation)$' -benchtime=1s -count=3
```

The remaining unfiltered full-list consumers are explicit collection APIs
(including the web UI's full-state response) and error fallback paths. Normal
TUI listing, search, scheduling, ordering, and relationship metadata do not
require decoding every conversation. Hash verification and changed-file
parsing remain proportional to authoritative file size.

## Consistency assurance and missed notifications

Every indexed query verifies source hashes; it does not rely on filesystem
notifications, size, or modification time to invalidate cached rows. The TUI
also requests an asynchronous summary reload every 30 seconds so a dropped
watcher event cannot leave an idle visible list stale indefinitely. This uses
the normal generation guards and selected-conversation revision checks.
The interval is a scheduling target, not a hard deadline when queries or the
UI are busy. Scheduler goal polling independently reconciles on its loop.

The first-query regression matrix in index_assurance_test.go independently
creates stale entries for each public read path, changes only source files,
and compares the very first indexed read with a fresh source-parser oracle.
It covers archive-to-inbox reactivation with new replies and goal state,
same-size edits with restored mtimes, inherited group changes, mention
removal, deletion, invalid source, discarded indexes, and unavailable caches.
Concurrent targeted readers check that each returned title and hash belong to
the same source version and that reads converge after the writer finishes.
The tests caught and fixed missing backlinks in selected-item source fallback.
A TUI test exercises missed-event recovery without a watcher or timer delay.

```sh
go test ./internal/store -run 'TestIndexAPIsReconcileWithoutWatcherOrPrimingRead|TestTargetedIndexConcurrentReconciliationKeepsHashesPaired|TestIndexConcurrentReadersAndExternalWrites' -count=10
go test ./internal/tui -run TestPeriodicReconciliationRecoversMissedItemEvent
```

These checks passed across ten repetitions. The full suite passed too. A race
detector run was attempted, but this container lacks a C compiler required by
Go's race runtime; repeat with CGO_ENABLED=1 and an installed compiler on a
suitable host. The warm summary load/apply benchmark measured a median 6.05 ms
and 1.42 MB on the 102-item UI fixture; periodic reconciliation reuses that
path every 30 seconds, independently of keypress/live-output frequency.

This is high assurance from deterministic source parity and concurrent stress,
not a formal proof or an atomic snapshot of all Markdown files. A write after
its file was verified can be observed on the next query. Cooperative dispatch
admission and mutations retain their source reads and item lock. Noncooperating
manual writes can race those operations. Arbitrary valid-looking edits to the
derived SQLite database are outside the source-file invalidation contract;
discarding the cache restores it from Markdown.
