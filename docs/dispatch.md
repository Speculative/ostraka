# Dispatch and status

Users can set an existing item to **Active** in the TUI, web app, or
`ostraka item status <id> active` to apply the same transition. Creating an
item as Active keeps it idle until you submit a turn or explicitly queue it.

When an agent creates an Active item (the default for `item add`) or sets an
existing item to Active, Ostraka queues an ordinary dispatch, even if the
item was already answered. An item that's already running keeps its current
turn without gaining a follow-up. To leave a question for the user without
queueing a dispatch, agents can use `--status pending-user` on creation.

| Current state | Effect of selecting Active |
| --- | --- |
| Active or Pending User with an unanswered user message or only the opening description | Queues a dispatch. |
| Active or Pending User with an agent reply last | Leaves the item Active and idle. Use TUI `G` or web **Go** to continue without a new message. |
| Queued (`pending-agent`) | Keeps the request queued and releases any retry hold. |
| Working (`agent-acknowledged`) | Leaves the current turn running. Sending a message queues a follow-up. |
| Held after a provider failure | Releases the hold and queues a retry. Resolve any displayed authentication or provider error first. |
| Backlog or Archived | Reopens the item and applies the conversation rule above. Reopen an archived parent before activating its child. |

Items saved with the former `proposed` status load as backlog items.

A user turn on a live item is saved together with its dispatch request. Turns
on parked or archived items stay quiet. An agent reply for a running turn
hands the conversation back while preserving newer requests. Several
messages sent before the next admission can share one dispatch.

## Queued work waiting to start

| Scheduler state | What happens |
| --- | --- |
| No supervisor running | The saved request waits for the TUI or `ostraka web --supervise` to start. |
| Dispatches paused | Saved requests wait for `P` in the TUI or **Resume** in the supervising browser. Ending a paused goal releases that goal's pause. |
| Code slot occupied | Ordinary code and goal requests are serialized. Chat work can overlap, and explicit CODE workers can share the write slot with their parent. Each item has at most one running turn. |
| Goal armed | That item waits for its initiating user message or for a switch out of GOAL. Other items can still dispatch. |
| Goal active | CHAT requests can run on other items, including unrelated roots. A root goal gives its direct children access to the code slot between goal turns. Other CODE requests remain queued until the goal ends. |
| Failed or interrupted turn | A provider failure holds its request for retry. Authentication failures return to Pending User. A deliberate Stop returns unanswered work to Pending User unless a newer request is queued. An active goal uses its pause control. |
| Shutdown or missed notification | Startup and polling rediscover saved requests. Work interrupted by supervisor shutdown remains queued unless it already received an agent reply or changed status. |

If startup recovers queued work or an active goal, the supervisor starts
paused. Press `P` in the TUI or choose **Resume** in the supervising browser
to let it dispatch. Idle Active items and requests already held for retry
do not trigger a startup pause.

User-authored child closures and deletions can wake a live root. Polling also
detects changes made outside the supervising interface. A newer closure can
wake a root held after an earlier attempt. Older events remain available on
the next explicit dispatch even when a manual status change or failed
attempt suppresses their automatic wake. An active goal receives child
notifications on its normal continuation.

See [Goal mode](goals.md) for the controls and the scope of a goal.

## Parallel workers

A root dispatch can create an idle direct child with
`ostraka item add --parent <root-id> --status pending-user …`, then run
`ostraka worker start <child-id>` with a complete assignment on stdin. The
command returns the child ID. Start each worker when its work can overlap.
Up to four delegated turns can run concurrently. Requests default to read-only
CHAT. A CODE or GOAL parent can pass `--mode code` to authorize implementation
for that request. CODE workers can overlap their parent and other CODE workers
owned by that parent. Other CODE and GOAL dispatches wait while the workers use
the write slot. The child's regular mode still applies to ordinary dispatches.

Workers share the checkout, Git index, and build outputs unless the parent
arranges isolation. Give parallel writers distinct files or isolated worktrees.
Coordinate shared operations such as staging, regenerating files, and updating
lockfiles. Review and test the combined changes after the workers finish.

Open the child to inspect its latest assignment, live progress, and replies.
`ostraka worker stop <child-id>` withdraws a queued request or asks the
supervisor to cancel its running turn. A parent stop leaves scheduling alone.
In the TUI, Ctrl+C on a running worker interrupts that worker and still applies
the active goal's normal pause rule. Other running turns can finish. The
child remains open. For another
turn, start the child again with an updated assignment. The worker reuses
the child's saved provider session when available. A user message during a
running worker turn can queue an ordinary follow-up in the child's regular mode.

The parent can continue independent work or post a checkpoint and yield. Each
worker request reports a reply, failure, interruption, stop, or completion
without a reply. Results appear in the parent activity journal and wake an
eligible idle root. A root goal receives outcomes on its regular continuation.
The parent acknowledges a batch by successfully posting its reply.
Queued requests survive restart. Requests interrupted by a supervisor restart
report an interruption and can be started again by the parent.

Use the Ostraka CLI to update items. The store serializes item and activity
writes across processes, including replies from concurrent workers and
user messages. Delegated agent replies belong to their own child item.
Direct edits to the Markdown and activity files bypass those safeguards.
