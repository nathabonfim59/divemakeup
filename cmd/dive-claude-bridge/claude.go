package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

var (
	ErrClaudeToolLockUnsupported = errors.New("installed claude CLI does not support the mandatory --tools / --permission-mode lock; refusing (fail closed)")
	ErrClaudeToolsNotLocked      = errors.New("claude session reported tools or MCP servers despite the lock; aborted (fail closed)")
	ErrClaudeBusy                = errors.New("too many concurrent claude turns")
	ErrClaudeNoResult            = errors.New("claude exited without a result")
	ErrClaudeOutputTooLarge      = errors.New("claude output exceeded the safety bound")
)

const (
	maxClaudeStdout     = 4 << 20
	maxClaudeStderr     = 16 << 10
	maxSystemPromptLen  = 64 << 10
	maxConcurrentClaude = 2
	maxHistoryChars     = 24 << 10
)

// modelPattern bounds what reaches --model so a request can never smuggle another flag.
var modelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:\[\]-]{0,79}$`)

// ---- Anthropic Messages request subset (what Dive Makeup's Custom provider sends) ----

type MessagesRequest struct {
	Model     string             `json:"model"`
	System    json.RawMessage    `json:"system"`
	Messages  []AnthropicMessage `json:"messages"`
	MaxTokens int                `json:"max_tokens"`
	Stream    bool               `json:"stream"`
}

type AnthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type contentBlock struct {
	Type   string `json:"type"`
	Text   string `json:"text,omitempty"`
	Source *struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
	} `json:"source,omitempty"`
}

// Turn is one stateless claude invocation: everything the model needs travels in it.
type Turn struct {
	Model     string
	System    string
	History   []HistoryLine
	UserText  string
	ImageB64  string
	ImageType string
}

type HistoryLine struct {
	Role string
	Text string
}

func parseBlocks(raw json.RawMessage) ([]contentBlock, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		return []contentBlock{{Type: "text", Text: s}}, nil
	}
	var blocks []contentBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, err
	}
	return blocks, nil
}

func blocksText(blocks []contentBlock) string {
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// ToTurn validates the request and flattens prior turns into history; the final user message keeps
// its screenshot.
func (r MessagesRequest) ToTurn() (Turn, error) {
	var t Turn
	t.Model = strings.TrimSpace(r.Model)
	sys, err := parseBlocks(r.System)
	if err != nil {
		return t, errors.New("system must be a string or text blocks")
	}
	t.System = blocksText(sys)
	if len(t.System) > maxSystemPromptLen {
		return t, errors.New("system prompt too large")
	}
	if len(r.Messages) == 0 {
		return t, errors.New("messages is required")
	}
	last := r.Messages[len(r.Messages)-1]
	if last.Role != "user" {
		return t, errors.New("the last message must have role user")
	}
	for _, m := range r.Messages[:len(r.Messages)-1] {
		blocks, err := parseBlocks(m.Content)
		if err != nil {
			return t, fmt.Errorf("message content: %w", err)
		}
		if m.Role != "user" && m.Role != "assistant" {
			return t, fmt.Errorf("unsupported role %q", m.Role)
		}
		if txt := strings.TrimSpace(blocksText(blocks)); txt != "" {
			t.History = append(t.History, HistoryLine{Role: m.Role, Text: txt})
		}
	}
	blocks, err := parseBlocks(last.Content)
	if err != nil {
		return t, fmt.Errorf("message content: %w", err)
	}
	for _, b := range blocks {
		if b.Type == "image" && b.Source != nil && b.Source.Type == "base64" && t.ImageB64 == "" {
			switch b.Source.MediaType {
			case "image/jpeg", "image/png", "image/webp", "image/gif":
			default:
				return t, fmt.Errorf("unsupported image media type %q", b.Source.MediaType)
			}
			t.ImageB64, t.ImageType = b.Source.Data, b.Source.MediaType
		}
	}
	t.UserText = strings.TrimSpace(blocksText(blocks))
	if t.UserText == "" && t.ImageB64 == "" {
		return t, errors.New("the last user message is empty")
	}
	return t, nil
}

// streamUserMessage renders the turn as the single stream-json user message claude -p reads on stdin.
func (t Turn) streamUserMessage() ([]byte, error) {
	var content []map[string]any
	if len(t.History) > 0 {
		var b strings.Builder
		b.WriteString("Earlier in this conversation (most recent last):\n")
		hist := t.History
		// Keep the tail within budget.
		total := 0
		startIdx := len(hist)
		for i := len(hist) - 1; i >= 0; i-- {
			total += len(hist[i].Text)
			if total > maxHistoryChars {
				break
			}
			startIdx = i
		}
		for _, h := range hist[startIdx:] {
			who := "User"
			if h.Role == "assistant" {
				who = "You"
			}
			fmt.Fprintf(&b, "%s: %s\n", who, h.Text)
		}
		content = append(content, map[string]any{"type": "text", "text": b.String()})
	}
	if t.ImageB64 != "" {
		content = append(content, map[string]any{
			"type":   "image",
			"source": map[string]any{"type": "base64", "media_type": t.ImageType, "data": t.ImageB64},
		})
	}
	if t.UserText != "" {
		content = append(content, map[string]any{"type": "text", "text": t.UserText})
	}
	msg := map[string]any{
		"type":    "user",
		"message": map[string]any{"role": "user", "content": content},
	}
	out, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// ModelAliases are the ids GET /v1/models advertises. Dive Makeup's picker only lists ids that look
// vision-capable by name, so plain "haiku" or "default" would be hidden there.
var ModelAliases = []struct{ ID, Arg string }{
	{"claude-vision-default", ""}, // your Claude Code default model (no --model)
	{"claude-sonnet", "sonnet"},
	{"claude-opus", "opus"},
	{"claude-haiku-vision", "haiku"},
}

// resolveModelAlias maps a requested model to the --model argument; "" means the user's default.
func resolveModelAlias(model string) string {
	model = strings.TrimSpace(model)
	if model == "" || strings.EqualFold(model, "default") {
		return ""
	}
	for _, a := range ModelAliases {
		if strings.EqualFold(model, a.ID) {
			return a.Arg
		}
	}
	return model
}

// ---- claude CLI runner ----

type ClaudeRunner struct {
	Bin         string
	ForcedModel string
	Timeout     time.Duration
	// Environ overrides os.Environ() (tests).
	Environ []string

	semOnce sync.Once
	sem     chan struct{}
}

type ClaudeResult struct {
	Text         string
	Model        string
	InputTokens  int64
	OutputTokens int64
}

// Probe confirms the installed claude CLI supports the read-only lock flags (ADR-0006 §2).
func (c *ClaudeRunner) Probe(ctx context.Context) error {
	bin, err := exec.LookPath(c.Bin)
	if err != nil {
		return fmt.Errorf("claude CLI not found: %w", err)
	}
	c.Bin = bin
	cmd := exec.CommandContext(ctx, bin, "--help")
	cmd.Env = c.childEnv()
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("%w: claude --help: %v", ErrClaudeToolLockUnsupported, err)
	}
	help := string(out)
	for _, flag := range []string{"--tools", "--permission-mode", "--input-format", "--strict-mcp-config", "--system-prompt"} {
		if !strings.Contains(help, flag) {
			return fmt.Errorf("%w (missing %s)", ErrClaudeToolLockUnsupported, flag)
		}
	}
	return nil
}

func (c *ClaudeRunner) childEnv() []string {
	env := c.Environ
	if env == nil {
		env = os.Environ()
	}
	out := MinimalChildEnv(env)
	// Belt and braces: auto-memory is pointless for a stateless, tool-less turn.
	return append(out, "CLAUDE_CODE_DISABLE_AUTO_MEMORY=1")
}

// Args returns the locked-down claude invocation. No --model unless one is named, so the user's own
// Claude Code default model, effort and settings apply.
func (c *ClaudeRunner) Args(t Turn) ([]string, error) {
	args := []string{
		"-p",
		"--tools", "",
		"--permission-mode", "plan",
		"--strict-mcp-config",
		"--disable-slash-commands",
		"--no-session-persistence",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
	}
	if t.System != "" {
		args = append(args, "--system-prompt", t.System)
	}
	model := strings.TrimSpace(c.ForcedModel)
	if model == "" {
		model = t.Model
	}
	model = resolveModelAlias(model)
	if model != "" {
		if !modelPattern.MatchString(model) {
			return nil, fmt.Errorf("invalid model name %q", model)
		}
		args = append(args, "--model", model)
	}
	return args, nil
}

func (c *ClaudeRunner) acquire(ctx context.Context) (func(), error) {
	c.semOnce.Do(func() { c.sem = make(chan struct{}, maxConcurrentClaude) })
	select {
	case c.sem <- struct{}{}:
		return func() { <-c.sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(5 * time.Second):
		return nil, ErrClaudeBusy
	}
}

func (c *ClaudeRunner) Run(ctx context.Context, t Turn) (ClaudeResult, error) {
	release, err := c.acquire(ctx)
	if err != nil {
		return ClaudeResult{}, err
	}
	defer release()

	args, err := c.Args(t)
	if err != nil {
		return ClaudeResult{}, err
	}
	stdin, err := t.streamUserMessage()
	if err != nil {
		return ClaudeResult{}, err
	}
	workdir, cleanup, err := prepareReadOnlyWorkdir()
	if err != nil {
		return ClaudeResult{}, err
	}
	defer cleanup()

	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, c.Bin, args...)
	cmd.Env = c.childEnv()
	cmd.Dir = workdir
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.WaitDelay = 3 * time.Second
	var stderr boundedBuffer
	stderr.limit = maxClaudeStderr
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return ClaudeResult{}, err
	}
	if err := cmd.Start(); err != nil {
		return ClaudeResult{}, err
	}
	res, parseErr := parseStreamJSON(io.LimitReader(stdout, maxClaudeStdout+1))
	if errors.Is(parseErr, ErrClaudeToolsNotLocked) || errors.Is(parseErr, ErrClaudeOutputTooLarge) {
		_ = cmd.Process.Kill()
	}
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return ClaudeResult{}, ctx.Err()
	}
	if parseErr != nil {
		return ClaudeResult{}, parseErr
	}
	if waitErr != nil && res.Text == "" {
		return ClaudeResult{}, fmt.Errorf("claude exited: %v: %s", waitErr, firstLine(stderr.String()))
	}
	return res, nil
}

// parseStreamJSON reads claude's stream-json events, failing closed if the session advertises any
// tool or MCP server, and returns the final result.
func parseStreamJSON(r io.Reader) (ClaudeResult, error) {
	var res ClaudeResult
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxClaudeStdout)
	read := 0
	gotResult := false
	for sc.Scan() {
		line := sc.Bytes()
		read += len(line) + 1
		if read > maxClaudeStdout {
			return res, ErrClaudeOutputTooLarge
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var ev struct {
			Type       string            `json:"type"`
			Subtype    string            `json:"subtype"`
			Model      string            `json:"model"`
			Tools      []json.RawMessage `json:"tools"`
			MCPServers []json.RawMessage `json:"mcp_servers"`
			Result     string            `json:"result"`
			IsError    bool              `json:"is_error"`
			Usage      struct {
				InputTokens              int64 `json:"input_tokens"`
				OutputTokens             int64 `json:"output_tokens"`
				CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
				CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(line, &ev); err != nil {
			continue // tolerate non-JSON noise
		}
		switch ev.Type {
		case "system":
			if ev.Subtype == "init" {
				if len(ev.Tools) > 0 || len(ev.MCPServers) > 0 {
					return res, ErrClaudeToolsNotLocked
				}
				res.Model = ev.Model
			}
		case "result":
			gotResult = true
			if ev.IsError {
				msg := strings.TrimSpace(ev.Result)
				if msg == "" {
					msg = ev.Subtype
				}
				return res, fmt.Errorf("claude reported an error: %s", firstLine(msg))
			}
			res.Text = ev.Result
			res.InputTokens = ev.Usage.InputTokens + ev.Usage.CacheCreationInputTokens + ev.Usage.CacheReadInputTokens
			res.OutputTokens = ev.Usage.OutputTokens
		}
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return res, ErrClaudeOutputTooLarge
		}
		return res, err
	}
	if !gotResult {
		return res, ErrClaudeNoResult
	}
	return res, nil
}

// ---- shared child-process hygiene (mirrors cmd/dive-runtime/cli_bridge.go, ADR-0006 §3) ----

var safeChildEnvAllowlist = map[string]struct{}{
	"PATH": {}, "HOME": {}, "USER": {}, "LOGNAME": {}, "LANG": {}, "LC_ALL": {}, "LC_CTYPE": {},
	"TERM": {}, "TMPDIR": {}, "XDG_CONFIG_HOME": {}, "XDG_CACHE_HOME": {}, "XDG_STATE_HOME": {},
	"XDG_DATA_HOME": {}, "XDG_RUNTIME_DIR": {}, "CLAUDE_CONFIG_DIR": {},
	"USERPROFILE": {}, "APPDATA": {}, "LOCALAPPDATA": {}, "SYSTEMROOT": {}, "COMSPEC": {}, "WINDIR": {},
}

// MinimalChildEnv keeps only non-secret OS variables. Stripping ANTHROPIC_* in particular means
// claude always runs on the signed-in subscription, never on a stray API key.
func MinimalChildEnv(environ []string) []string {
	out := make([]string, 0, 16)
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, allowed := safeChildEnvAllowlist[strings.ToUpper(strings.TrimSpace(k))]; allowed {
			out = append(out, kv)
		}
	}
	return out
}

func prepareReadOnlyWorkdir() (string, func(), error) {
	tmp, err := os.MkdirTemp("", "dive-claude-ro-*")
	if err != nil {
		return "", nil, err
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(tmp, 0o500); err != nil {
			_ = os.RemoveAll(tmp)
			return "", nil, err
		}
	}
	return tmp, func() {
		if runtime.GOOS != "windows" {
			_ = os.Chmod(tmp, 0o700)
		}
		_ = os.RemoveAll(tmp)
	}, nil
}

type boundedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string { return b.buf.String() }

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}
