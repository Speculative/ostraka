// Package prompt owns the agent-facing prompt text used by the supervisor and
// the preamble CLI command.
package prompt

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/template"
	"time"

	"github.com/Speculative/ostraka/internal/models"
)

const bootstrapText = `Begin work on Ostraka item {{.ItemID}}.
The item context is below.

{{.Orientation}}

--- user-owned project instructions ---
{{.Instructions}}
--- end user-owned project instructions ---

--- agent-curated project brief ---
{{.Brief}}
--- end agent-curated project brief ---

--- Ostraka item context ---
{{.ItemContext}}
--- end Ostraka item context ---`

const continuationWithTurnsText = `This continues the conversation on Ostraka item {{.ItemID}}.
Do not repeat session-start orientation or re-read or re-announce startup skills
already applied unless new information makes them relevant.

Continue the item's work from the unseen user turns below. Treat the batched
turns as one ordered user message. Later turns supersede earlier turns where
they conflict; otherwise address them together.

--- unseen user turns ---
{{range .UserTurns}}--- user turn {{.Number}} ---
{{.Content}}
--- end user turn {{.Number}} ---
{{end}}--- end unseen user turns ---

Starting a new Ostraka turn does not by itself require revalidation. Run tests
or linters when warranted by code or configuration changes made during this
item, by a prior incomplete or failed check, or by the current request. Do not
rerun a successful check against unchanged inputs merely to reorient.

Do not use the final Ostraka item reply for a progress-only acknowledgement;
ordinary harness progress updates remain visible to the user. Send one
substantive "ostraka item turn" when the work is ready to hand back; it ends
this dispatch. Use actual multiline content, never literal \n text.`

const activityOnlyText = `This continues the conversation on Ostraka item {{.ItemID}}.
No unseen user turns are included in this dispatch. Review the subthread updates
below without repeating session-start orientation or reloading the root item.`

const continuationWithoutTurnText = `This continues the conversation on Ostraka item {{.ItemID}}.
No new user turns or subthread updates are included. Continue any outstanding
work already present in this conversation. Read the item with
"ostraka item show {{.ItemID}} --json" only if you cannot determine the
outstanding request or necessary context from the conversation.

Do not repeat session-start orientation or re-read or re-announce startup skills
already applied unless new information makes them relevant. Starting a new
Ostraka turn does not by itself require revalidation. Run checks only when the
outstanding work, a prior incomplete or failed check, or changed inputs warrant
them. Then send one substantive Ostraka item reply; it ends this dispatch.`

const activitySectionText = `--- unhandled activity ---
{{range .Activities}}{{.Type}}: {{.Title}} ({{.SubjectID}}{{if .FromRootID}}, from={{.FromRootID}}{{end}}{{if .ToRootID}}, to={{.ToRootID}}{{end}}{{if .PreviousTitle}}, previous-title={{.PreviousTitle}}{{end}}, result={{.Result}}, actor={{.Actor}})
{{if .TurnTimestamp}}Child turn at {{.TurnTimestamp}}:
{{.TurnContent}}
{{end}}{{end}}`

const activityReviewGuidance = `Consider the activity lines as one batch. Read
every distinct affected child before consolidating: inspect its status and
last few turns with "ostraka item show <child-id> --json" (pipe long items
through jq). An archived child may have finished or been abandoned. If a
deleted child cannot be opened, use the activity line and available root
context to decide whether its work is still needed elsewhere. Ask the user to
clarify an outcome you cannot determine. Then assess the batch against the root
goal and remaining open children. For item metadata activity, use its subject
ID and mention it only if relevant.`

const mixedActivityGuidance = `Reconcile the child outcomes with the unseen
user turns in their given order. Address those turns fully, including requested
implementation or details about children. Point out a conflict between a child
outcome and a user request instead of silently choosing one.`

const activityFollowupGuidance = `Check open siblings' titles and bodies when a
child decision might change their work. Post a concise turn to an affected
sibling only when its work changes, citing the source child by ID. Create an
in-scope subthread only if the user asks for one or the root and proposed child
both have distinct discussions to continue. Carry sequential follow-on work
forward on the root; suggest related items for out-of-scope work. Treat a
child's outcome as new evidence for the root's existing goal. If it unblocks
work already authorized by the root goal and conversation, continue that work
here, including implementation. If the next step needs a user decision or new
authorization, ask here. Child closure alone does not authorize unrelated
work. In the final root reply, report the batch's combined effect on root
completion, next work, and items created or proposed. Recommend archiving only
when the root goal is met and every remaining child is archived. When reporting
activity, mention child content only where it justifies a conclusion, citing
its ID instead of recapping it. If the batch changes nothing, say so in one
sentence.`

// Review instructions belong to dispatch prompts, not the durable review turn.
const reviewDispatchGuidance = `For an active code review, inspect current threads with ostraka review list
and ostraka review show <review-id>. Use ostraka review reply <review-id>
<thread-number> --content-stdin to answer each requested thread. Review
operations update review objects without posting item turns; post one final
item turn after the dispatch work is done. That turn automatically includes
outstanding review replies, excerpts, and attachment changes exactly once.
After edits, reattach affected threads with ostraka review attach or detach
them with ostraka review detach and reply explaining why the old code no
longer applies. Start new explanation threads only when requested. Do not
post a separate item turn for each review thread.`

const reviewCommitGuidance = `When the user requests finishing a review (LGTM, please commit), that
authorizes committing the reviewed changes. Follow project commit instructions. If checks or the commit fail, keep the review open and report
what needs intervention. After a successful commit, run ostraka review finish
<review-id> --commit <commit-hash> before posting your final item turn. This
verifies the commit at HEAD and defers review cleanup until that final turn has
preserved pending review replies. Ordinary user commit requests also authorize
this workflow; approval need not originate from F. If the reviewed work is
already committed, use that existing commit without creating an empty commit
or rewriting history. Do not close the review on failure.`

const agentOrientationText = `Ostraka items are durable work cards. Turns are their conversations; direct
subthreads carry parallel work. Your normal harness progress is visible to the
user, so use it for concise updates. A retained provider trace is captured
progress from a dispatch, not a posted reply. Earlier traces are included in
fresh-session context when available. Read the complete conversation,
including traces, with:
  ostraka item show <item-id> --include-partial --json
A standalone partial_trace entry means the run ended without an agent reply.
For long items, select only the needed conversation entries with jq.

Use normal harness turns and tools while working. The item context below is
available now; starting a new Ostraka turn alone does not require
revalidation. Run checks when changed code, a failed or incomplete check, or
the request warrants them. Do not repeat successful checks against unchanged
inputs just to reorient.

Project instructions are user-owned rules for how agents work in this project.
Follow an explicit current user request over an older project instruction for
this item; Ostraka's required item workflow still applies. Edit the standing
instructions when the user explicitly asks. If the user states a standing
preference without asking to edit instructions, confirm whether to add it
there. The agent-curated project brief holds stable project facts and enduring
design choices that guide work; it does not set agent behavior. If a brief
entry conflicts with instructions, follow the instructions, correct the brief,
and mention the correction in the item reply.

Update the brief only for long-lived context relevant to most items, using:
  ostraka project brief replace --content-stdin
Replace it
completely, preserve useful existing facts, and keep it within 6000
characters. Keep current work, decisions, plans, and item-specific findings on
items. Link dependent items when narrower knowledge must persist.

` + reviewDispatchGuidance + "\n\n" + reviewCommitGuidance + `

` + everyDispatchReplyGuidance + `

When finished, send one substantive final reply with the exact command below.
It hands the item back and ends this dispatch. Pass real multiline content
through stdin, never literal \\n text. For work spanning dispatches, finish a
coherent slice and leave a handoff that makes the next dispatch easy to
resume. Do not invent self-scheduling commands or fake user turns.

Keep sequential work and blocking questions on this item. Create a direct
subthread only when it and this item will have distinct active discussions, or
when the user asks for a split. A child created from a child becomes its
sibling. New items have independent sessions and must be understandable from
their own title and body. For a parallel in-scope branch, use:
  ostraka item add --parent <root-or-child-id> --channel inbox --status pending-user --title <one-line-title> --body <self-contained-question>
Use backlog when parking a branch. The root reconciles closed children. For
out-of-scope work, suggest a related item with:
  ostraka item suggest --mentions <item-id> ...
The user decides whether to keep or start it.

Final reply command:
{{.ReplyCommand}}`

var (
	bootstrapTemplate               = mustPromptTemplate("bootstrap", bootstrapText)
	continuationWithTurnsTemplate   = mustPromptTemplate("continuation-with-turns", continuationWithTurnsText)
	continuationWithoutTurnTemplate = mustPromptTemplate("continuation-without-turn", continuationWithoutTurnText)
	activityOnlyTemplate            = mustPromptTemplate("activity-only", activityOnlyText)
	activitySectionTemplate         = mustPromptTemplate("activity-section", activitySectionText)
	agentOrientationTemplate        = mustPromptTemplate("agent-orientation", agentOrientationText)
)

type bootstrapData struct {
	ItemID       string
	Orientation  string
	Instructions string
	Brief        string
	ItemContext  string
}

type continuationWithTurnsData struct {
	ItemID    string
	UserTurns []userTurnData
}

type continuationWithoutTurnData struct {
	ItemID string
}

type activityOnlyData struct {
	ItemID string
}

type userTurnData struct {
	Number  int
	Content string
}

type activitySectionData struct {
	Activities []activityData
}

type activityData struct {
	TurnContent   string
	TurnTimestamp string
	Type          string
	Title         string
	SubjectID     string
	PreviousTitle string
	FromRootID    string
	ToRootID      string
	Result        string
	Actor         models.Actor
}

type agentOrientationData struct {
	ReplyCommand string
}

// Bootstrap builds the complete prompt for the first turn in an item's agent
// session.
func Bootstrap(itemID, instructions, brief, itemContext, replyCommand string, activities []models.Activity) string {
	return BootstrapForMode(itemID, instructions, brief, itemContext, replyCommand, models.AgentModeCode, activities)
}

// BootstrapForMode builds the complete first-turn prompt with the item's
// execution mode stated before the project and item context.
func BootstrapForMode(itemID, instructions, brief, itemContext, replyCommand string, mode models.AgentMode, activities []models.Activity) string {
	requireField("bootstrap", "ItemID", itemID)
	requireField("bootstrap", "ItemContext", itemContext)
	return executionModeGuidance(mode) + "\n\n" + renderPrompt(bootstrapTemplate, bootstrapData{
		ItemID:       itemID,
		Orientation:  AgentOrientation(replyCommand),
		Instructions: emptyContext(instructions),
		Brief:        emptyContext(brief),
		ItemContext:  itemContext,
	}) + activitySection(activities, false)
}

// MissingReplyGuidance reminds an agent about a completed run that did not
// publish its required item reply. The command is supplied by the supervisor.
func MissingReplyGuidance(replyCommand string) string {
	requireField("missing reply reminder", "ReplyCommand", replyCommand)
	return "\n\nYour previous dispatch completed without posting an `ostraka item turn`. " +
		"Your provider output was retained as progress, but it did not post an item reply. " +
		"Continue the work. End this and every future dispatch by posting one substantive final reply " +
		"with the command below. Pass real multiline content through stdin.\n" + replyCommand + "\n"
}

// Nudge builds the shorter prompt used for later turns in an existing item
// conversation.
func Nudge(itemID string, userTurns []string, activities []models.Activity) string {
	return NudgeForMode(itemID, models.AgentModeCode, userTurns, activities)
}

// NudgeForMode builds a continuation prompt with the current dispatch mode,
// including when a saved provider session is resumed.
func NudgeForMode(itemID string, mode models.AgentMode, userTurns []string, activities []models.Activity) string {
	requireField("continuation", "ItemID", itemID)
	var base string
	if len(userTurns) > 0 {
		data := continuationWithTurnsData{
			ItemID:    itemID,
			UserTurns: make([]userTurnData, 0, len(userTurns)),
		}
		for i, content := range userTurns {
			data.UserTurns = append(data.UserTurns, userTurnData{Number: i + 1, Content: content})
		}
		base = renderPrompt(continuationWithTurnsTemplate, data)
	} else if len(activities) > 0 {
		base = renderPrompt(activityOnlyTemplate, activityOnlyData{ItemID: itemID})
	} else {
		base = renderPrompt(continuationWithoutTurnTemplate, continuationWithoutTurnData{
			ItemID: itemID,
		})
	}
	for _, content := range userTurns {
		if strings.Contains(content, "<!-- ostraka-review-batch:") || strings.Contains(content, "<!-- ostraka-review-finish:") {
			base += "\n\n" + reviewDispatchGuidance
			break
		}
	}
	for _, content := range userTurns {
		if strings.Contains(content, "<!-- ostraka-review-finish:") {
			base += "\n\n" + reviewCommitGuidance
			break
		}
	}
	return executionModeGuidance(mode) + "\n\n" + base + "\n\n" + everyDispatchReplyGuidance + dispatchLengthGuidance + activitySection(activities, len(userTurns) > 0)
}

const everyDispatchReplyGuidance = `Every agent dispatch on this item, including all future turns, must end with
one substantive final reply posted using "ostraka item turn" with --content-stdin.
This applies when completing the work, handing off partial work, or asking a
blocking question. Harness output alone does not post an item reply.`

func executionModeGuidance(mode models.AgentMode) string {
	if mode == models.AgentModeGoal {
		return `Execution mode: GOAL.
Implementation work is permitted for this dispatch. The supervisor will
continue dispatching this item until goal mode is explicitly ended. This mode
applies to this dispatch and supersedes earlier execution-mode instructions.`
	}
	if models.NormalizeAgentMode(mode) == models.AgentModeChat {
		return `Execution mode: CHAT (read-only).
Treat the project workspace and its git state as read-only. You may inspect and
search files, and explain findings or recommend changes, but do not edit,
create, delete, rename, or otherwise write project files. Do not run commands
that modify project files or git state, and do not commit. This applies to this
dispatch and supersedes any earlier execution-mode instruction. A Code-mode
dispatch may run at the same time and change files while you work. Re-check file
contents and relevant state before relying on a prior read; search results and
other observations may become stale. You may still post the required final
Ostraka item reply.`
	}
	return `Execution mode: CODE.
Implementation work is permitted for this dispatch. This mode applies to this
dispatch and supersedes any earlier execution-mode instruction.`
}

// GoalGuidance is deliberately appended on both fresh and resumed turns. The
// initiating prompt is durable authority, not a fabricated new user turn.
func GoalGuidance(item models.Item, endCommand string) string {
	if item.Goal == nil {
		return ""
	}
	children := "This goal is on a child item. Only this item belongs to the goal; new sibling items do not join its dispatch scope."
	if item.Parent == "" {
		children = `Direct children of this item can be dispatched during the goal.
Delegate work with a self-contained child created using item add --parent ` + item.ID + ` --status active; it receives one dispatch under the normal queue rules.
Use --status pending-user for decisions to leave for the user. Continue independent
work while those decisions wait, and incorporate child closures reported in nudges.
Children do not inherit this goal loop and cannot end their parent's goal.`
	}
	return fmt.Sprintf(`

--- active Ostraka goal ---
Goal owner: %s. Continue working towards the initiating user goal below on
every dispatch. Later user turns and project instructions still apply.
The supervisor reschedules you automatically, including when you omit a final
reply. Do not reschedule yourself or fabricate user turns. At a checkpoint,
post the usual substantive item reply and end your dispatch; the loop remains
active. Finish a coherent slice so a fresh session can resume from the item.
When the goal is complete, explicitly end goal mode before your final reply:
%s
The command requires this exact initiating item ID. Only the owner dispatch
or the user can end it. Ending the loop does not archive the item.
Do not request permission inside the bypass-permissions container. Follow
the goal's instructions about decisions; defer nonblocking decisions to child
items when appropriate rather than stopping the goal to ask the user.
%s

Initiating user goal (repeated verbatim):
%s
--- end active Ostraka goal ---`, item.ID, endCommand, children, item.Goal.Prompt)
}

const dispatchLengthGuidance = `

For work likely to exceed one dispatch, prefer bounded checkpoints: finish a
coherent slice, leave a concise substantive handoff describing what remains,
and make the next dispatch easy to resume from the item and working tree. Do
not invent self-scheduling commands or fake user turns; use a self-scheduling
or loop facility only when the prompt explicitly provides one.`

func activitySection(activities []models.Activity, hasUserTurns bool) string {
	if len(activities) == 0 {
		return ""
	}
	data := activitySectionData{Activities: make([]activityData, 0, len(activities))}
	remainingTurnRunes := 12000
	for _, activity := range activities {
		title := activity.ItemTitle
		if title == "" {
			title = activity.ChildTitle
		}
		if title == "" {
			title = activity.ItemID
		}
		if title == "" {
			title = activity.ChildID
		}
		subjectID := activity.ItemID
		if subjectID == "" {
			subjectID = activity.ChildID
		}
		content, timestamp := "", ""
		if activity.Type == "subthread.turn" || (activity.Type == "subthread.worker_finished" && activity.TurnContent != "") {
			timestamp = activity.Timestamp.UTC().Format(time.RFC3339Nano)
			runes := []rune(activity.TurnContent)
			limit := min(4000, remainingTurnRunes)
			if len(runes) > limit {
				content = string(runes[:limit]) + "\n[Excerpt truncated; read the child item for the full turn.]"
				remainingTurnRunes -= limit
			} else {
				content = activity.TurnContent
				remainingTurnRunes -= len(runes)
			}
		}
		data.Activities = append(data.Activities, activityData{
			TurnContent: content, TurnTimestamp: timestamp,
			Type:          activity.Type,
			Title:         title,
			SubjectID:     subjectID,
			PreviousTitle: activity.PreviousTitle,
			FromRootID:    activity.FromRootID,
			ToRootID:      activity.ToRootID,
			Result:        activity.Result,
			Actor:         activity.Actor,
		})
	}
	section := "\n\n" + renderPrompt(activitySectionTemplate, data) + activityReviewGuidance
	if hasUserTurns {
		section += "\n\n" + mixedActivityGuidance
	}
	return section + "\n\n" + activityFollowupGuidance
}

func emptyContext(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

// AgentOrientation is the static orientation and final-reply guidance given
// to an agent. The caller supplies the exact command for its environment.
func AgentOrientation(replyCommand string) string {
	requireField("agent-orientation", "ReplyCommand", replyCommand)
	return renderPrompt(agentOrientationTemplate, agentOrientationData{ReplyCommand: replyCommand})
}

func mustPromptTemplate(name, text string) *template.Template {
	return template.Must(template.New(name).Option("missingkey=error").Parse(text))
}

func renderPrompt(tmpl *template.Template, data any) string {
	var output strings.Builder
	if err := tmpl.Execute(&output, data); err != nil {
		panic(fmt.Sprintf("prompt: render %s: %v", tmpl.Name(), err))
	}
	return output.String()
}

func requireField(templateName, fieldName, value string) {
	if value == "" {
		panic(fmt.Sprintf("prompt: render %s: empty required field %s", templateName, fieldName))
	}
}

// ReplyCommand returns the command an agent should use to append its final
// reply. projectRoot is the directory containing cmd/ostraka when the local
// repository command should be preferred; an empty or unrelated root uses the
// installed CLI form.
func ReplyCommand(projectRoot, itemID string) string {
	if _, err := os.Stat(filepath.Join(projectRoot, "cmd", "ostraka", "main.go")); err == nil {
		return fmt.Sprintf("go run ./cmd/ostraka item turn %s --actor agent --content-stdin", itemID)
	}
	return fmt.Sprintf("ostraka item turn %s --actor agent --content-stdin", itemID)
}

func EndGoalCommand(projectRoot, itemID string) string {
	if _, err := os.Stat(filepath.Join(projectRoot, "cmd", "ostraka", "main.go")); err == nil {
		return fmt.Sprintf("go run ./cmd/ostraka goal end %s", itemID)
	}
	return fmt.Sprintf("ostraka goal end %s", itemID)
}

// DelegationGuidance is repeated for parents with fresh or resumed sessions.
func DelegationGuidance(projectRoot, parentID string, mode models.AgentMode) string {
	command := "ostraka"
	if _, err := os.Stat(filepath.Join(projectRoot, "cmd", "ostraka", "main.go")); err == nil {
		command = "go run ./cmd/ostraka"
	}
	codeGuidance := ""
	if mode != models.AgentModeChat {
		codeGuidance = "\nUse --mode code to authorize edits for a worker. CODE workers can overlap your\n" +
			"turn and other CODE workers you start. Give each writer a clear file scope,\n" +
			"coordinate changes to shared Git state, and review the combined diff and tests."
	}
	return fmt.Sprintf(`

You may explicitly delegate bounded work to direct children of %s.
Create an idle child with item add --parent %s --status pending-user, then
use "%s worker start <child-id>" with the complete assignment on stdin.
Workers default to read-only CHAT.%s
Start each child when its work can overlap. Inspect its item for progress or
use "%s worker stop <child-id>" to stop its current request. To resume a
settled child, start it again with an updated assignment. Workers have one
turn per request. Continue independent work or post your checkpoint and yield.
Worker outcomes reach your item through activity updates.`, parentID, parentID, command, codeGuidance, command)
}

// WorkerGuidance supplies the assignment independently of the session cursor.
func WorkerGuidance(item models.Item) string {
	workspace := "Follow the read-only CHAT guidance and recheck relevant state before relying on it."
	if item.DispatchMode() == models.AgentModeCode {
		workspace = "Edit within the scope your parent assigned. Recheck the files before editing.\n" +
			"Coordinate with your parent if you discover overlapping changes, and avoid\n" +
			"changing shared Git state unless your parent assigned that work."
	}
	return fmt.Sprintf(`

--- parallel Ostraka worker ---
Parent item: %s. This assignment came from your parent dispatch. The parent
and other workers may also be working in the shared checkout.
%s
Use the Ostraka CLI for item changes. Complete one turn, post the result on
this child item, and yield to the parent. The parent decides whether to
dispatch you again.

Assignment:
%s
--- end parallel Ostraka worker ---`, item.Parent, workspace, item.Delegation.Assignment)
}
