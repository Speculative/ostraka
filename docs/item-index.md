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

## Current scope and remaining work

Supervisor startup scans, activity wake detection, goal polling, and goal-child
selection use summary queries. The last-user-turn ordinal preserves detection
of newly appended user turns without loading the conversation. Full item
listings reuse indexed parsed items. `GetItem`, mutations, and dispatch still
read authoritative files directly.

The TUI still requests full indexed items and eagerly builds search strings;
it has not yet moved to summary-only lists, selected-conversation loading, or
SQL full-text queries. This is the next read-path conversion. The index avoids
repeated Markdown parsing, but does not yet eliminate all eager history
materialization at startup.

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
