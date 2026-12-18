package supervisor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/Speculative/ostraka/internal/debuglog"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
)

// TurnResult is the outcome of one harness turn.
type TurnResult struct {
	SessionID string
	// Model is the provider's resolved primary model for this turn. It is
	// reported rather than inferred from a requested alias because a provider
	// may fall back or use helper models during a turn.
	Model      string
	ResultText string
	IsError    bool
	// TrailingText is top-level assistant prose following the last reasoning
	// or tool activity. Only a successful dispatch may use it as a reply.
	TrailingText string
	// Codex can finish reporting earlier items after emitting a final answer.
	codexFinalAnswer bool
	// IsAuthenticationError is set when the provider reports a structured
	// authentication failure, such as Codex App Server's unauthorized error.
	IsAuthenticationError bool
	// ErrorText is the provider's explanation when IsError is true. It is
	// separate from ResultText because a failed turn must not look like an
	// agent reply to the supervisor or the TUI.
	ErrorText    string
	DurationMs   int64
	TotalCostUSD float64
	NumTurns     int
	Context      ContextUsage
}

func (r *TurnResult) appendTrailingText(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if r.TrailingText != "" {
		r.TrailingText += "\n\n"
	}
	r.TrailingText += text
}

// ContextUsage is the latest provider-authoritative context measurement.
// Zero values mean that the provider did not report context usage.
type ContextUsage struct {
	UsedTokens   int64
	WindowTokens int64
}

// ModelOption is one model selectable for a fresh session, as reported by a
// provider's own discovery source. A provider with no discovery source
// returns a single option representing its configured/default model instead
// of an invented catalog.
type ModelOption struct {
	// ID is passed verbatim to the harness's model flag. Empty means "pass no
	// flag" — the harness's own default for a fresh session.
	ID          string
	DisplayName string
	// ContextWindow is the model's context window in tokens, or 0 when the
	// discovery source does not report one.
	ContextWindow int64
	// Default marks the provider's current default selection.
	Default bool
	// SupportedReasoningEfforts and DefaultReasoningEffort are reported by
	// providers whose effort choices vary by model.
	SupportedReasoningEfforts []string
	DefaultReasoningEffort    string
}

// Harness abstracts a coding-agent CLI harness (claude, future codex).
type Harness interface {
	// RunTurn sends prompt to the harness. If sessionID is "", starts a
	// fresh session; otherwise resumes it. The returned TurnResult always
	// carries the harness's session id (new or resumed) when err is nil.
	//
	// model selects the model for a fresh session (sessionID == ""); it is
	// ignored when resuming, since a resumed session keeps whatever model it
	// already started with. "" means the harness's own default.
	//
	// onEvent, when non-nil, is called with one display line per event as
	// the turn runs — the caller uses it to show live progress. It is called
	// from RunTurn's goroutine, never concurrently.
	RunTurn(ctx context.Context, prompt, sessionID, model, effort string, onEvent func(string)) (TurnResult, error)

	// AvailableModels lists the models selectable for a fresh session. It
	// always returns at least one option.
	AvailableModels(ctx context.Context) ([]ModelOption, error)
}

type agentItemIDContextKey struct{}

func withAgentItemID(ctx context.Context, itemID string) context.Context {
	return context.WithValue(ctx, agentItemIDContextKey{}, itemID)
}

func agentCommandEnv(ctx context.Context) []string {
	itemID, _ := ctx.Value(agentItemIDContextKey{}).(string)
	env := os.Environ()
	filtered := env[:0]
	for _, entry := range env {
		if strings.HasPrefix(entry, "OSTRAKA_AGENT_ITEM_ID=") {
			continue
		}
		filtered = append(filtered, entry)
	}
	if strings.TrimSpace(itemID) != "" {
		filtered = append(filtered, "OSTRAKA_AGENT_ITEM_ID="+itemID)
	}
	return filtered
}

// interruptibleHarness adds provider-native cancellation to Harness. The
// supervisor falls back to the per-turn context when a provider cannot accept
// an interrupt, so third-party test harnesses do not need to implement it.
type interruptibleHarness interface {
	Interrupt() error
}

// claudeHarness drives the Claude Code CLI in headless mode.
type claudeHarness struct {
	bin     string
	process processControl
}

// codexHarness drives Codex through its local App Server protocol. Protocol
// details stay inside the adapter; callers use the normal Harness contract.
type codexHarness struct {
	bin          string
	process      processControl
	mu           sync.Mutex
	active       *appServerConn
	thread       string
	turn         string
	interrupting bool
}

func newCodexHarness() *codexHarness { return &codexHarness{bin: "codex"} }

func newClaudeHarness() *claudeHarness {
	return &claudeHarness{bin: "claude"}
}

// claudeModelAliases are Claude Code's documented --model aliases (see
// `claude --help`), the same set the interactive /model picker offers.
// There is no discovery RPC: no `claude model` subcommand exists, and no
// stream-json event lists selectable models. This static list is the best
// available source rather than an invented catalog — it is what the CLI
// itself documents. An alias an account cannot use (e.g. a tier without
// usage credits for a given model) surfaces as a normal turn error, the same
// as it would interactively.
var claudeReasoningEfforts = []string{"low", "medium", "high", "xhigh", "max"}

var claudeModelAliases = []ModelOption{
	{ID: "", DisplayName: "Default", Default: true, SupportedReasoningEfforts: claudeReasoningEfforts, DefaultReasoningEffort: "high"},
	{ID: "opus", DisplayName: "Opus", SupportedReasoningEfforts: claudeReasoningEfforts, DefaultReasoningEffort: "high"},
	{ID: "sonnet", DisplayName: "Sonnet", SupportedReasoningEfforts: claudeReasoningEfforts, DefaultReasoningEffort: "high"},
	{ID: "haiku", DisplayName: "Haiku", SupportedReasoningEfforts: claudeReasoningEfforts, DefaultReasoningEffort: "high"},
	{ID: "fable", DisplayName: "Fable", SupportedReasoningEfforts: claudeReasoningEfforts, DefaultReasoningEffort: "high"},
}

func (h *claudeHarness) AvailableModels(ctx context.Context) ([]ModelOption, error) {
	return claudeModelAliases, nil
}

func (h *claudeHarness) Interrupt() error {
	return h.process.interrupt()
}

type claudeJSONResult struct {
	Subtype      string                      `json:"subtype"`
	Result       string                      `json:"result"`
	SessionID    string                      `json:"session_id"`
	TotalCostUSD float64                     `json:"total_cost_usd"`
	DurationMs   int64                       `json:"duration_ms"`
	NumTurns     int                         `json:"num_turns"`
	IsError      bool                        `json:"is_error"`
	ModelUsage   map[string]claudeModelUsage `json:"modelUsage"`
}

// claudeModelUsage is the per-model summary in Claude Code's terminating
// stream-json result. A turn can include helper/subagent models, so callers
// must select the resolved primary model rather than summing these windows.
type claudeModelUsage struct {
	ContextWindow int64 `json:"contextWindow"`
}

// streamEnvelope is the outer shape shared by every stream-json line.
type streamEnvelope struct {
	Type            string `json:"type"`
	Model           string `json:"model"`
	SessionID       string `json:"session_id"`
	ParentToolUseID string `json:"parent_tool_use_id"`
	Event           struct {
		Type         string       `json:"type"`
		ContentBlock contentBlock `json:"content_block"`
	} `json:"event"`
	Message struct {
		Model   string         `json:"model"`
		Content []contentBlock `json:"content"`
		Usage   claudeUsage    `json:"usage"`
	} `json:"message"`
}

// claudeUsage is the live context footprint returned with every assistant
// response. Cache reads and writes count as input context in Claude Code.
type claudeUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

func (u claudeUsage) contextTokens() int64 {
	return u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
}

type contentBlock struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	IsError bool            `json:"is_error"`
}

func (h *claudeHarness) RunTurn(ctx context.Context, prompt, sessionID, model, effort string, onEvent func(string)) (TurnResult, error) {
	if onEvent != nil {
		original := onEvent
		first := true
		onEvent = func(text string) {
			if first {
				debuglog.Event("provider.first_progress", "item", ctx.Value(agentItemIDContextKey{}))
				first = false
			}
			defer debuglog.Span("provider.progress", "item", ctx.Value(agentItemIDContextKey{}), "bytes", len(text))()
			original(text)
		}
	}

	defer debuglog.Span("provider.claude.turn", "item", ctx.Value(agentItemIDContextKey{}), "resumed", sessionID != "", "model", model)()
	// stream-json (with --verbose, which it requires) emits one JSON object
	// per line as the turn runs, rather than a single blob at the end — that
	// is what makes a live progress view possible. --brief additionally gives
	// the agent a tool for pushing deliberate updates mid-turn.
	args := claudeRunArgs(prompt, sessionID, model, effort)

	cmd := exec.CommandContext(ctx, h.bin, args...)
	cmd.Env = agentCommandEnv(ctx)
	detachProcessGroup(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return TurnResult{}, fmt.Errorf("claude: stdout pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return TurnResult{}, fmt.Errorf("claude: start: %w", err)
	}
	h.process.attach(cmd)
	defer h.process.clear(cmd)

	var raw claudeJSONResult
	var sawResult bool
	var telemetry TurnResult
	var tail bytes.Buffer // kept only for the error message when parsing fails

	// bufio.Reader rather than Scanner: a single tool_result line can exceed
	// any fixed token size, and a dropped line would silently lose the result.
	r := bufio.NewReader(stdout)
	var stdoutErr error
	for {
		line, readErr := r.ReadString('\n')
		if len(line) > 0 {
			if tail.Len() < 2000 {
				tail.WriteString(line)
			}
			if res, ok := parseClaudeStreamLine(line, &telemetry, onEvent); ok {
				raw, sawResult = res, true
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				stdoutErr = readErr
			}
			break
		}
	}
	runErr := cmd.Wait()
	if stdoutErr != nil {
		stderr.WriteString("\nstdout read error: " + stdoutErr.Error())
	}

	if !sawResult {
		// The telemetry gathered so far still goes back, even though the turn
		// did not finish. A turn stopped part-way — Shutdown cancelling it, the
		// agent dying — has a real session behind it, and its id is the only
		// way to resume the work it did before it stopped.
		return telemetry, fmt.Errorf("claude: no result event in output (run err=%v, stderr=%q, stdout=%q)",
			runErr, truncate(stderr.String(), 500), truncate(tail.String(), 500))
	}

	result := TurnResult{
		SessionID:    raw.SessionID,
		Model:        telemetry.Model,
		ResultText:   raw.Result,
		TrailingText: telemetry.TrailingText,
		IsError:      raw.IsError,
		ErrorText:    raw.Result,
		DurationMs:   raw.DurationMs,
		TotalCostUSD: raw.TotalCostUSD,
		NumTurns:     raw.NumTurns,
		Context:      telemetry.Context,
	}
	applyClaudeResultTelemetry(&result, raw)
	if runErr != nil {
		return result, fmt.Errorf("claude exited with error: %w (stderr=%q)", runErr, truncate(stderr.String(), 500))
	}
	if result.IsError {
		return result, fmt.Errorf("claude: turn failed: %s", turnErrorText(result))
	}
	// A successful result can carry the closing answer even when no complete
	// assistant text block survived the stream's reply-boundary checks.
	if raw.Subtype == "success" && result.TrailingText == "" {
		result.TrailingText = strings.TrimSpace(raw.Result)
	}
	return result, nil
}

func claudeRunArgs(prompt, sessionID, model, effort string) []string {
	args := []string{
		"-p", prompt,
		"--output-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
		"--brief",
		"--dangerously-skip-permissions",
	}
	if sessionID != "" {
		args = append(args, "--resume", sessionID)
	} else {
		// A resumed session keeps whatever model it already started with —
		// the flag only makes sense on a fresh launch.
		if model != "" {
			args = append(args, "--model", model)
		}
		if effort != "" {
			args = append(args, "--effort", effort)
		}
	}
	return args
}

func applyClaudeResultTelemetry(result *TurnResult, raw claudeJSONResult) {
	// modelUsage is a result-only field, whereas Claude emits the primary
	// model and current token footprint earlier in the stream. Join them here
	// once both are known. Older Claude versions may omit either signal.
	if usage, ok := raw.ModelUsage[result.Model]; ok {
		result.Context.WindowTokens = usage.ContextWindow
	} else if len(raw.ModelUsage) == 1 {
		// A one-model turn is unambiguous even if an older init event omitted
		// its model field.
		for model, usage := range raw.ModelUsage {
			if result.Model == "" {
				result.Model = model
			}
			result.Context.WindowTokens = usage.ContextWindow
		}
	}
}

func (h *codexHarness) RunTurn(ctx context.Context, prompt, sessionID, model, effort string, onEvent func(string)) (TurnResult, error) {
	if onEvent != nil {
		original := onEvent
		first := true
		onEvent = func(text string) {
			if first {
				debuglog.Event("provider.first_progress", "item", ctx.Value(agentItemIDContextKey{}))
				first = false
			}
			defer debuglog.Span("provider.progress", "item", ctx.Value(agentItemIDContextKey{}), "bytes", len(text))()
			original(text)
		}
	}

	defer debuglog.Span("provider.codex.turn", "item", ctx.Value(agentItemIDContextKey{}), "resumed", sessionID != "", "model", model)()
	return h.runAppServer(ctx, prompt, sessionID, model, effort, onEvent)
}

// appServerMessage is deliberately a small envelope. The App Server schema is
// richer, but this adapter needs only request matching and a few event types.
type appServerMessage struct {
	ID     *int            `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// appServerConn is one JSON-RPC connection to `codex app-server --stdio`.
// RunTurn and AvailableModels each open their own — the protocol has no
// standing session independent of a thread, so there is nothing to gain by
// sharing a process across calls, and a short-lived one keeps discovery from
// needing to coordinate with an in-flight turn.
type appServerConn struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	reader  *bufio.Reader
	stderr  *appServerStderr
	writeMu sync.Mutex
}

// os/exec copies stderr concurrently with reads from the RPC stream.
type appServerStderr struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (s *appServerStderr) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buffer.Write(p)
}

func (s *appServerStderr) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buffer.String()
}

func startAppServerConn(ctx context.Context, bin string) (*appServerConn, error) {
	defer debuglog.Span("provider.codex.start")()
	cmd := exec.CommandContext(ctx, bin, "app-server", "--stdio")
	cmd.Env = agentCommandEnv(ctx)
	detachProcessGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("codex app-server: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("codex app-server: stdout pipe: %w", err)
	}
	var stderr appServerStderr
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("codex app-server: start: %w", err)
	}
	return &appServerConn{cmd: cmd, stdin: stdin, reader: bufio.NewReader(stdout), stderr: &stderr}, nil
}

func (c *appServerConn) close() {
	c.writeMu.Lock()
	_ = c.stdin.Close()
	c.writeMu.Unlock()
	if c.cmd.Process != nil {
		_ = killProcess(c.cmd)
	}
	_ = c.cmd.Wait()
}

func (c *appServerConn) send(id int, method string, params any) error {
	debuglog.Event("provider.codex.send", "connection", fmt.Sprintf("%p", c), "request_id", id, "method", method)
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return json.NewEncoder(c.stdin).Encode(struct {
		ID     int    `json:"id"`
		Method string `json:"method"`
		Params any    `json:"params"`
	}{id, method, params})
}

func (c *appServerConn) next() (appServerMessage, error) {
	line, readErr := c.reader.ReadString('\n')
	if readErr != nil && len(line) == 0 {
		return appServerMessage{}, readErr
	}
	var message appServerMessage
	if unmarshalErr := json.Unmarshal([]byte(strings.TrimSpace(line)), &message); unmarshalErr != nil {
		return appServerMessage{}, fmt.Errorf("invalid JSON-RPC output: %w", unmarshalErr)
	}
	debuglog.Event("provider.codex.receive", "connection", fmt.Sprintf("%p", c), "request_id", message.ID, "method", message.Method)
	return message, nil
}

// waitForResult reads until id's response arrives. Notifications encountered
// along the way are handed to onNotify, if given, rather than dropped —
// during a turn they carry progress events; during discovery there is
// nothing to do with them, so callers pass nil.
func (c *appServerConn) waitForResult(id int, onNotify func(appServerMessage)) (appServerMessage, error) {
	defer debuglog.Span("provider.codex.wait", "connection", fmt.Sprintf("%p", c), "request_id", id)()
	for {
		message, readErr := c.next()
		if readErr != nil {
			return appServerMessage{}, readErr
		}
		if message.Method != "" {
			if onNotify != nil {
				onNotify(message)
			}
			continue
		}
		if message.ID != nil && *message.ID == id {
			if message.Error != nil {
				return appServerMessage{}, fmt.Errorf("%s", message.Error.Message)
			}
			return message, nil
		}
	}
}

func (h *codexHarness) runAppServer(ctx context.Context, prompt, sessionID, model, effort string, onEvent func(string)) (result TurnResult, err error) {
	conn, err := startAppServerConn(ctx, h.bin)
	if err != nil {
		return result, err
	}
	h.setActive(conn, "", "")
	defer func() {
		h.clearActive(conn)
		conn.close()
	}()
	onNotify := func(message appServerMessage) {
		parseAppServerEvent(message, &result, onEvent)
		if id := appServerTurnID(message); id != "" {
			h.setTurnID(id)
		}
	}

	if err := conn.send(1, "initialize", appServerInitializeParams()); err != nil {
		return result, fmt.Errorf("codex app-server: initialize: %w", err)
	}
	if _, err := conn.waitForResult(1, onNotify); err != nil {
		return result, appServerFailure(err, conn.stderr.String())
	}

	var threadParams map[string]any
	if sessionID == "" {
		cwd, cwdErr := os.Getwd()
		if cwdErr != nil {
			return result, fmt.Errorf("codex app-server: get working directory: %w", cwdErr)
		}
		threadParams = map[string]any{"cwd": cwd}
		if model != "" {
			// A resumed session keeps whatever model it already started
			// with — the field only makes sense on a fresh thread/start.
			threadParams["model"] = model
		}
	} else {
		threadParams = map[string]any{"threadId": sessionID, "excludeTurns": true}
	}
	method := "thread/start"
	if sessionID != "" {
		method = "thread/resume"
	}
	if err := conn.send(2, method, threadParams); err != nil {
		return result, fmt.Errorf("codex app-server: %s: %w", method, err)
	}
	threadResponse, err := conn.waitForResult(2, onNotify)
	if err != nil {
		return result, appServerFailure(err, conn.stderr.String())
	}
	var thread struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(threadResponse.Result, &thread); err != nil || thread.Thread.ID == "" {
		return result, fmt.Errorf("codex app-server: %s returned no thread id", method)
	}
	result.SessionID = thread.Thread.ID
	h.setThreadID(result.SessionID)

	turnEffort := ""
	if sessionID == "" {
		turnEffort = effort
	}
	if err := conn.send(3, "turn/start", appServerTurnParams(result.SessionID, prompt, turnEffort)); err != nil {
		return result, fmt.Errorf("codex app-server: turn/start: %w", err)
	}
	turnResponse, err := conn.waitForResult(3, onNotify)
	if err != nil {
		return result, appServerFailure(err, conn.stderr.String())
	}
	if id := appServerTurnID(turnResponse); id != "" {
		h.setTurnID(id)
	}

	for {
		message, readErr := conn.next()
		if readErr != nil {
			return result, appServerFailure(readErr, conn.stderr.String())
		}
		if message.Method == "turn/completed" {
			parseAppServerEvent(message, &result, onEvent)
			if result.IsError {
				return result, fmt.Errorf("codex app-server: turn failed: %s", turnErrorText(result))
			}
			return result, nil
		}
		parseAppServerEvent(message, &result, onEvent)
	}
}

func (h *codexHarness) Interrupt() error {
	h.mu.Lock()
	conn, threadID, turnID := h.active, h.thread, h.turn
	if conn != nil && h.interrupting {
		h.mu.Unlock()
		return nil
	}
	if conn != nil {
		h.interrupting = true
	}
	h.mu.Unlock()
	if conn == nil {
		return errNoActiveProviderProcess
	}
	if threadID != "" && turnID != "" {
		if err := conn.send(4, "turn/interrupt", map[string]string{
			"threadId": threadID,
			"turnId":   turnID,
		}); err != nil {
			h.mu.Lock()
			if h.active == conn {
				h.interrupting = false
			}
			h.mu.Unlock()
			return err
		}
		// The server should report turn/completed with an interrupted status.
		// Kill the app-server only if that graceful protocol path stalls.
		h.process.scheduleKill()
		return nil
	}
	// The process may still be negotiating the thread or turn. There is no
	// protocol identity to interrupt yet, so use the provider process's
	// graceful OS signal and its hard-kill fallback.
	return h.process.interrupt()
}

func (h *codexHarness) setActive(conn *appServerConn, threadID, turnID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.active, h.thread, h.turn = conn, threadID, turnID
	h.interrupting = false
	h.process.attach(conn.cmd)
}

func (h *codexHarness) setThreadID(threadID string) {
	h.mu.Lock()
	h.thread = threadID
	h.mu.Unlock()
}

func (h *codexHarness) setTurnID(turnID string) {
	h.mu.Lock()
	h.turn = turnID
	h.mu.Unlock()
}

func (h *codexHarness) clearActive(conn *appServerConn) {
	h.mu.Lock()
	if h.active == conn {
		h.active, h.thread, h.turn, h.interrupting = nil, "", "", false
	}
	h.mu.Unlock()
	h.process.clear(conn.cmd)
}

func appServerTurnID(message appServerMessage) string {
	if len(message.Result) == 0 {
		if message.Method != "turn/started" {
			return ""
		}
		message.Result = message.Params
	}
	var payload struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if json.Unmarshal(message.Result, &payload) != nil {
		return ""
	}
	return payload.Turn.ID
}

// codexModelListResult is the subset of the App Server's model/list response
// this adapter uses. The live schema (confirmed against codex-cli 0.147.0)
// has no context-window field, unlike Claude's modelUsage — ModelOption.
// ContextWindow is left 0 for every Codex option.
type codexModelListResult struct {
	Data []struct {
		ID                        string `json:"id"`
		DisplayName               string `json:"displayName"`
		Hidden                    bool   `json:"hidden"`
		IsDefault                 bool   `json:"isDefault"`
		SupportedReasoningEfforts []struct {
			ReasoningEffort string `json:"reasoningEffort"`
		} `json:"supportedReasoningEfforts"`
		DefaultReasoningEffort string `json:"defaultReasoningEffort"`
	} `json:"data"`
	NextCursor *string `json:"nextCursor"`
}

func (h *codexHarness) AvailableModels(ctx context.Context) ([]ModelOption, error) {
	conn, err := startAppServerConn(ctx, h.bin)
	if err != nil {
		return nil, err
	}
	defer conn.close()

	if err := conn.send(1, "initialize", appServerInitializeParams()); err != nil {
		return nil, fmt.Errorf("codex app-server: initialize: %w", err)
	}
	if _, err := conn.waitForResult(1, nil); err != nil {
		return nil, appServerFailure(err, conn.stderr.String())
	}

	var options []ModelOption
	id, cursor := 2, ""
	for {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		if err := conn.send(id, "model/list", params); err != nil {
			return nil, fmt.Errorf("codex app-server: model/list: %w", err)
		}
		resp, err := conn.waitForResult(id, nil)
		if err != nil {
			return nil, appServerFailure(err, conn.stderr.String())
		}
		var raw codexModelListResult
		if err := json.Unmarshal(resp.Result, &raw); err != nil {
			return nil, fmt.Errorf("codex app-server: model/list: %w", err)
		}
		options = append(options, parseCodexModelList(raw)...)
		if raw.NextCursor == nil || *raw.NextCursor == "" {
			break
		}
		cursor = *raw.NextCursor
		id++
	}
	if len(options) == 0 {
		return []ModelOption{{ID: "", DisplayName: "Default", Default: true}}, nil
	}
	return options, nil
}

func parseCodexModelList(raw codexModelListResult) []ModelOption {
	options := make([]ModelOption, 0, len(raw.Data))
	for _, m := range raw.Data {
		if m.Hidden {
			continue
		}
		efforts := make([]string, 0, len(m.SupportedReasoningEfforts))
		for _, effort := range m.SupportedReasoningEfforts {
			efforts = append(efforts, effort.ReasoningEffort)
		}
		options = append(options, ModelOption{ID: m.ID, DisplayName: m.DisplayName, Default: m.IsDefault,
			SupportedReasoningEfforts: efforts, DefaultReasoningEffort: m.DefaultReasoningEffort})
	}
	return options
}

// appServerInitializeParams declares the optional protocol features this
// adapter uses. In particular, thread/resume.excludeTurns is experimental;
// without advertising it, the server rejects every resumed session before a
// turn can start.
func appServerInitializeParams() map[string]any {
	return map[string]any{
		"clientInfo": map[string]string{"name": "ostraka", "version": "0"},
		"capabilities": map[string]any{
			"experimentalApi": true,
		},
	}
}

// appServerTurnParams preserves the old exec adapter's noninteractive
// behaviour. Ostraka already runs inside its own sandbox, and the TUI does
// not implement App Server's approval-request protocol; accepting the default
// on-request policy would otherwise leave a turn waiting forever.
func appServerTurnParams(threadID, prompt, effort string) map[string]any {
	params := map[string]any{
		"threadId":       threadID,
		"input":          []map[string]string{{"type": "text", "text": prompt}},
		"approvalPolicy": "never",
		"sandboxPolicy":  map[string]string{"type": "dangerFullAccess"},
	}
	if effort != "" {
		params["effort"] = effort
	}
	return params
}

func appServerFailure(err error, stderr string) error {
	if stderr == "" {
		return fmt.Errorf("codex app-server: %w", err)
	}
	return fmt.Errorf("codex app-server: %w (stderr=%q)", err, truncate(stderr, 500))
}

func turnErrorText(result TurnResult) string {
	if text := strings.TrimSpace(result.ErrorText); text != "" {
		return text
	}
	if text := strings.TrimSpace(result.ResultText); text != "" {
		return text
	}
	return "provider reported an unsuccessful turn"
}

// parseAppServerEvent translates the provider's notifications into the small
// provider-neutral surface exposed by Harness. Unknown notifications are
// intentionally ignored so App Server additions do not break dispatch.
func parseAppServerEvent(message appServerMessage, result *TurnResult, onEvent func(string)) {
	switch message.Method {
	case "thread/tokenUsage/updated":
		var params struct {
			TokenUsage struct {
				// total is cumulative across the thread. last is the
				// provider's current context-window measurement for the
				// latest turn; using total here makes a long-lived thread
				// appear to have exhausted its window after enough turns.
				Last struct {
					TotalTokens int64 `json:"totalTokens"`
				} `json:"last"`
				Total struct {
					TotalTokens int64 `json:"totalTokens"`
				} `json:"total"`
				ModelContextWindow int64 `json:"modelContextWindow"`
			} `json:"tokenUsage"`
		}
		if json.Unmarshal(message.Params, &params) == nil {
			used := params.TokenUsage.Last.TotalTokens
			// Older protocol versions may omit last. A cumulative value is
			// safe as a compatibility fallback only when it fits in the
			// advertised window; otherwise it would recreate the false 0%
			// reading this field selection is meant to prevent.
			if used == 0 && params.TokenUsage.Total.TotalTokens > 0 &&
				(params.TokenUsage.ModelContextWindow <= 0 || params.TokenUsage.Total.TotalTokens <= params.TokenUsage.ModelContextWindow) {
				used = params.TokenUsage.Total.TotalTokens
			}
			result.Context = ContextUsage{
				UsedTokens:   used,
				WindowTokens: params.TokenUsage.ModelContextWindow,
			}
		}
	case "item/started":
		var params struct {
			Item struct {
				Type      string          `json:"type"`
				Command   string          `json:"command"`
				Tool      string          `json:"tool"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"item"`
		}
		if json.Unmarshal(message.Params, &params) != nil {
			return
		}
		if codexReplyBoundary(params.Item.Type) {
			result.TrailingText = ""
			result.codexFinalAnswer = false
		}
		if onEvent == nil {
			return
		}
		switch params.Item.Type {
		case "reasoning":
			onEvent(reasoningProgress)
		case "commandExecution":
			if params.Item.Command != "" {
				onEvent("⚒  shell  " + oneLine(params.Item.Command, 120))
			}
		case "mcpToolCall", "dynamicToolCall":
			if params.Item.Tool != "" {
				if summary := summarizeToolInput(params.Item.Arguments); summary != "" {
					onEvent("⚒  " + params.Item.Tool + "  " + summary)
				} else {
					onEvent("⚒  " + params.Item.Tool)
				}
			}
		}
	case "item/completed":
		// Tool calls are reported when item/started arrives, while they are
		// actually useful as live progress. Re-emitting them here would leave
		// two identical summaries for every successful call. Agent messages are
		// complete only at this point. Keep consecutive messages for reply
		// recovery while retaining the last message as the provider result.
		var params struct {
			Item struct {
				Type  string `json:"type"`
				Text  string `json:"text"`
				Phase string `json:"phase"`
			} `json:"item"`
		}
		if json.Unmarshal(message.Params, &params) != nil {
			return
		}
		if params.Item.Type != "agentMessage" {
			if !result.codexFinalAnswer && codexReplyBoundary(params.Item.Type) {
				result.TrailingText = ""
			}
			return
		}
		if text := strings.TrimSpace(params.Item.Text); text != "" {
			result.ResultText = text
			result.appendTrailingText(text)
			if params.Item.Phase == "final_answer" {
				result.codexFinalAnswer = true
			}
			if onEvent != nil {
				onEvent(text)
			}
		}
	case "turn/completed":
		var params struct {
			Turn struct {
				DurationMs int64  `json:"durationMs"`
				Status     string `json:"status"`
				Error      *struct {
					Message           string `json:"message"`
					CodexErrorInfo    string `json:"codexErrorInfo"`
					AdditionalDetails string `json:"additionalDetails"`
				} `json:"error"`
			} `json:"turn"`
		}
		if json.Unmarshal(message.Params, &params) == nil {
			result.DurationMs = params.Turn.DurationMs
			result.IsError = params.Turn.Status != "" && params.Turn.Status != "completed"
			if params.Turn.Error != nil {
				result.ErrorText = strings.TrimSpace(params.Turn.Error.Message)
				result.IsAuthenticationError = strings.EqualFold(strings.TrimSpace(params.Turn.Error.CodexErrorInfo), "unauthorized")
				if result.ErrorText == "" {
					result.ErrorText = strings.TrimSpace(params.Turn.Error.AdditionalDetails)
				}
			}
		}
		if params.Turn.Status != "completed" {
			result.TrailingText = ""
		}
	}
}

// Codex also reports lifecycle items such as contextCompaction and
// exitedReviewMode. Those events do not represent assistant work.
func codexReplyBoundary(itemType string) bool {
	switch itemType {
	case "reasoning", "plan", "commandExecution", "fileChange", "mcpToolCall",
		"dynamicToolCall", "collabAgentToolCall", "functionCallOutput",
		"webSearch", "imageView", "imageGeneration", "sleep":
		return true
	default:
		return false
	}
}

// parseStreamLine decodes one stream-json line, reporting any display-worthy
// content through onEvent. It returns the final result payload once the
// terminating "result" event arrives.
func parseStreamLine(line string, onEvent func(string)) (claudeJSONResult, bool) {
	return parseClaudeStreamLine(line, nil, onEvent)
}

// parseClaudeStreamLine translates Claude Code's stream-json protocol into
// the provider-neutral result surface. result is optional to keep the parser
// convenient for callers that only need the terminating result payload.
func parseClaudeStreamLine(line string, result *TurnResult, onEvent func(string)) (claudeJSONResult, bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return claudeJSONResult{}, false
	}
	var env streamEnvelope
	if err := json.Unmarshal([]byte(line), &env); err != nil {
		// Non-JSON noise on stdout is not fatal — the result event is what
		// matters, and dropping a garbled progress line costs nothing.
		return claudeJSONResult{}, false
	}
	if result != nil {
		// Claude stamps every event with the session id, so an interrupted turn
		// still leaves us able to resume it.
		if env.SessionID != "" {
			result.SessionID = env.SessionID
		}
		switch env.Type {
		case "system":
			// The init event's top-level model is the resolved session model.
			if env.Model != "" {
				result.Model = env.Model
			}
		case "assistant":
			// The message-level model reflects a fallback if one occurred.
			if env.Message.Model != "" {
				result.Model = env.Message.Model
			}
			if used := env.Message.Usage.contextTokens(); used > 0 {
				result.Context.UsedTokens = used
			}
		}
		if env.ParentToolUseID == "" {
			switch env.Type {
			case "stream_event":
				// Streaming block starts can invalidate a candidate before
				// Claude delivers the corresponding complete assistant block.
				if env.Event.Type == "content_block_start" && env.Event.ContentBlock.Type != "text" {
					result.TrailingText = ""
				}
			case "assistant":
				for _, block := range env.Message.Content {
					if block.Type == "text" {
						result.appendTrailingText(block.Text)
					} else {
						result.TrailingText = ""
					}
				}
			case "user":
				// Headless Claude sends tool results as user messages.
				result.TrailingText = ""
			}
		}
	}

	if env.Type == "result" {
		var raw claudeJSONResult
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			return claudeJSONResult{}, false
		}
		return raw, true
	}
	if onEvent != nil && env.Type == "stream_event" &&
		env.Event.Type == "content_block_start" && env.Event.ContentBlock.Type == "thinking" {
		// Claude normally omits the thinking text, but the block boundary still
		// gives us a reliable, single signal for each reasoning phase. Ignore
		// thinking_delta events so an append-only trace does not repeat it.
		onEvent(reasoningProgress)
	}

	if onEvent != nil && env.Type == "assistant" {
		for _, block := range env.Message.Content {
			if s := formatBlock(block); s != "" {
				onEvent(s)
			}
		}
	}
	return claudeJSONResult{}, false
}

// formatBlock renders one content block as a progress line, or "" to skip it.
// Thinking blocks are deliberately skipped: headless mode streams them with
// their text omitted, so they carry no information to show.
func formatBlock(b contentBlock) string {
	switch b.Type {
	case "text":
		return strings.TrimSpace(b.Text)
	case "tool_use":
		if summary := summarizeToolInput(b.Input); summary != "" {
			return "⚒  " + b.Name + "  " + summary
		}
		return "⚒  " + b.Name
	}
	return ""
}

// preferredInputKeys are the tool-input fields worth showing, in priority
// order — the one thing a reader wants to know is *what* the tool was pointed
// at, not the whole argument object.
var preferredInputKeys = []string{
	"description", "command", "file_path", "path", "pattern", "query", "url", "prompt", "message",
}

func summarizeToolInput(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	for _, key := range preferredInputKeys {
		if s, ok := m[key].(string); ok && strings.TrimSpace(s) != "" {
			return oneLine(s, 120)
		}
	}
	// No recognised field: show the keys so the line still says something,
	// sorted so the same call never renders two different ways.
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return oneLine(strings.Join(keys, ", "), 120)
}

func oneLine(s string, n int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	return truncate(s, n)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
