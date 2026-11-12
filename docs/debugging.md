# Debugging performance

Start the current binary with:

```sh
ostraka tui --debug
# From source:
go run ./cmd/ostraka tui --debug
```

The flag is available on all commands, including the browser UI server.
It writes JSON Lines to `.ostraka/supervisor/debug.jsonl`. Override the
destination with `--debug-log /absolute/path/debug.jsonl` together with
`--debug`. Commands outside an initialized project require an explicit path.
Logging is off by default; enable it separately for each process you want
to diagnose. Use separate destinations for concurrent Ostraka processes,
since rotation is managed per process.

Records contain UTC timestamps, process IDs, event names, and metadata fields.
Span start/end pairs share a span number; end records include duration_ms.
Coverage includes CLI startup, item listing/lookup and retained trace reads,
scheduler scans and dispatches, provider turn execution, first displayed
progress, live snapshot reads/writes, TUI updates/rendering, and browser
state/detail/fingerprint work. Codex logs JSON-RPC method names and request
IDs with a process-local connection identifier, so initialize, thread resume,
turn start, and incoming activity can be distinguished. Claude records turn
and displayed-progress timings but does not expose those Codex RPC phases.

Compare dispatch start, provider start, RPC requests/responses, and
provider.first_progress timestamps to locate startup delays. Compare
provider.progress durations with live.write and tui.view spans to investigate
local persistence or display stalls. TUI update timing measures handler work,
not end-to-end keystroke latency. Logs do not expose remote queueing or
model inference internals.

No prompts, reasoning text, tool arguments, or message bodies are recorded.
Item IDs, model names, event names, sizes, and timings are recorded.
The writer uses a bounded asynchronous queue; overload drops records and
reports a dropped count on a later record. Files rotate at 16 MiB with one
backup (`debug.jsonl.1`), using approximately 32 MiB at most. Normal process
exit drains queued records; forced termination may lose queued diagnostics.
A disk write failure stops the diagnostic writer without blocking application
work. Existing supervisor operational logs remain available independently.
