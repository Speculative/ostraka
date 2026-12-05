# Goal mode

Shift+Tab cycles **CHAT → CODE → GOAL → CHAT**, including on backlogged items.
When another item owns GOAL (armed or active), the cycle skips GOAL.
Selecting GOAL arms it; the next user turn supplies the goal and starts work.
If the item already has a running CODE dispatch, that dispatch finishes in
CODE mode. Selecting GOAL alone leaves the item armed, waiting for a prompt.
If you submit the goal prompt while CODE is still running, the goal dispatch
waits for that dispatch to finish, then starts in GOAL mode with the saved
prompt. The CODE dispatch's final reply does not consume or cancel the goal.
Submitting that turn requires a live item; backlogged, proposed, and archived
items reject goal submissions. In the TUI, a rejected turn stays in the composer
so you can change modes or activate the item before retrying.
Only one item can be armed or running in goal mode in a project. Its status
marker is blue. Once the initiating user turn starts the goal, the navigation
bar shows `goal active:` and the owner's ID, even when the item is hidden by
the current view. Selecting GOAL alone does not show a navigation badge.

The initiating user turn is saved with the item and repeated in every fresh
or resumed dispatch, independently of conversation-history limits. Later
user turns steer the work without replacing that initiating text. The current
dispatch finishes normally; messages submitted while it runs are
batched in order into the next dispatch on that item, which still runs in
GOAL mode. This includes messages sent before or after the current agent's
item reply, while its provider turn is still running. Messages do not get
injected into the running provider turn.

The supervisor continues dispatching the item when a provider turn finishes,
including when the agent forgets to post a reply. The agent can checkpoint
by posting the usual item reply; it does not need to request continuation.
Ostraka trusts the agent to decide when the goal is complete.

To end the loop, the agent must use the initiating item's ID:

```sh
ostraka goal end <item-id>
```

A child dispatch cannot end its parent's goal, even if it passes the parent's
ID. Ending a goal returns the item to CODE without archiving it. The user can
also end it by cycling out of GOAL in the TUI. Parking, archiving, deleting,
or moving a goal owner requires ending its goal first.

The CLI can arm a goal as well:

```sh
ostraka goal start <item-id>
ostraka item turn <item-id> --actor user --content-stdin
```

Goal mode holds new dispatches for unrelated items; already running turns
finish normally. A root goal permits dispatches for its direct children. A
child goal permits only its own item; newly created siblings do not join it.
Goal turns use the serialized code slot. Chat children can overlap, and each
item retains the usual rule that two dispatches cannot run at once.

For delegated work during a root goal, an agent creates a self-contained
child with `item add --parent <goal-id> --status active`. Ostraka queues that
child for one ordinary dispatch and gives queued child work a turn between
parent continuations. A child with `--status pending-user` stays idle as a
question for the user. User-authored child closures appear in subsequent
parent nudges through the existing activity mechanism. Children do not
inherit the parent's continuous loop.

During an active root goal, new direct-child turns (user or agent) appear in
the parent's next dispatch with their child ID, actor, timestamp, and content.
They are batched and consumed only after a successful parent dispatch that
posts a reply. Turns arriving during that dispatch remain for the next one.
If a crash persists a child turn but not its notification, the next pending
activity scan reconstructs it from the child's saved turns. Handled
notifications are retained so recovery does not replay consumed turns.
Ending or replacing the goal prevents old notifications from being delivered
to a later goal or ordinary CODE dispatch. The parent's own child closures
remain suppressed.

Only child turns are included, without provider traces or investigation
history. Each turn excerpt is limited to 4,000 Unicode characters and the
batch to 12,000 characters of turn content; truncated turns point back to the
child for the full text. Child-owned goals do not notify their parent.
Outside active root goals, child turns do not create parent notifications.

`P` pauses/resumes new dispatches. While paused, a full-width yellow header
replaces the navigation tabs with `PAUSED · P resume · No new work starts`.
Running turns can still finish. The warning remains visible across item,
project, and review views, with pause and resume text first on narrow screens.
Ctrl+C interrupts only the selected item.
While other items are running, Ctrl+C on an idle item or in a project/review
view does nothing. Interrupting a running item during an active goal pauses
new dispatches, preventing immediate relaunch. When no turns are running,
Ctrl+C quits.
A goal provider failure also pauses dispatches to avoid an error loop; inspect
the existing warning, recover, then resume with `P`. Pauses during an active
goal are saved with the goal, survive restart, and clear when that goal ends.
Resume with `P`; no new user turn or restatement of the goal is required.
Later user turns preserve the initiating goal text. Pauses without an active
goal remain process-local. An unpaused durable goal resumes when Ostraka next
runs, until it is explicitly ended. Scheduling works only while Ostraka runs.

This version implements continuous goal dispatches. Delayed wakeups, event
subscriptions, live context-pressure nudges, and automatic context-based
rotation remain future work. Existing session rotation based on cache age
continues to apply.
