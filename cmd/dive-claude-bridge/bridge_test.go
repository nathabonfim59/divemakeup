package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const testToken = "dcb_test_token_0123456789abcdef0123456789"

func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func skipOnWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fakes need a POSIX shell")
	}
}

func TestToTurnFlattensHistoryAndKeepsScreenshot(t *testing.T) {
	body := `{"model":"default","system":"SYS","max_tokens":1024,"messages":[
		{"role":"user","content":"where is save"},
		{"role":"assistant","content":"top left"},
		{"role":"user","content":[
			{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"QUJD"}},
			{"type":"text","text":"[Screen observation_id=o1 size=640x360]\nand export?"}]}]}`
	var req MessagesRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	turn, err := req.ToTurn()
	if err != nil {
		t.Fatal(err)
	}
	if turn.System != "SYS" || turn.ImageB64 != "QUJD" || turn.ImageType != "image/jpeg" {
		t.Fatalf("unexpected turn: %+v", turn)
	}
	if len(turn.History) != 2 || turn.History[1].Role != "assistant" {
		t.Fatalf("history not flattened: %+v", turn.History)
	}
	msg, err := turn.streamUserMessage()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"type":"user"`, `User: where is save`, `You: top left`, `"media_type":"image/jpeg"`, `and export?`} {
		if !bytes.Contains(msg, []byte(want)) {
			t.Errorf("stream message missing %q: %s", want, msg)
		}
	}
}

func TestToTurnRejectsBadInput(t *testing.T) {
	cases := map[string]string{
		"no messages":    `{"model":"x","messages":[]}`,
		"last not user":  `{"messages":[{"role":"assistant","content":"hi"}]}`,
		"bad image type": `{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/svg+xml","data":"x"}}]}]}`,
		"bad role":       `{"messages":[{"role":"system","content":"x"},{"role":"user","content":"y"}]}`,
	}
	for name, body := range cases {
		var req MessagesRequest
		if err := json.Unmarshal([]byte(body), &req); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := req.ToTurn(); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestArgsUseUserDefaultModelAndLockTools(t *testing.T) {
	c := &ClaudeRunner{}
	for _, m := range []string{"", "default", "DEFAULT", "claude-vision-default"} {
		args, err := c.Args(Turn{Model: m, System: "S"})
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(args, "--model") {
			t.Errorf("model %q must defer to the user's default, got %v", m, args)
		}
		i := slices.Index(args, "--tools")
		if i < 0 || args[i+1] != "" {
			t.Errorf("--tools \"\" lock missing: %v", args)
		}
		for _, f := range []string{"--strict-mcp-config", "--disable-slash-commands", "--no-session-persistence"} {
			if !slices.Contains(args, f) {
				t.Errorf("missing %s in %v", f, args)
			}
		}
		if j := slices.Index(args, "--permission-mode"); j < 0 || args[j+1] != "plan" {
			t.Errorf("plan mode missing: %v", args)
		}
	}
	for in, want := range map[string]string{"sonnet": "sonnet", "claude-sonnet": "sonnet", "claude-opus": "opus", "claude-haiku-vision": "haiku", "claude-opus-5-5": "claude-opus-5-5"} {
		args, _ := c.Args(Turn{Model: in})
		if j := slices.Index(args, "--model"); j < 0 || args[j+1] != want {
			t.Errorf("model %q: want --model %s, got %v", in, want, args)
		}
	}
	var args []string
	for _, evil := range []string{"--dangerously-skip-permissions", "-x", "a b", "x;rm"} {
		if _, err := c.Args(Turn{Model: evil}); err == nil {
			t.Errorf("model %q should be rejected", evil)
		}
	}
	forced := &ClaudeRunner{ForcedModel: "opus"}
	args, _ = forced.Args(Turn{Model: "haiku"})
	if j := slices.Index(args, "--model"); j < 0 || args[j+1] != "opus" {
		t.Errorf("forced model ignored: %v", args)
	}
}

func TestMinimalChildEnvStripsSecrets(t *testing.T) {
	env := MinimalChildEnv([]string{"HOME=/h", "PATH=/b", "ANTHROPIC_API_KEY=sk", "OPENAI_API_KEY=x", "GITHUB_TOKEN=t", "CLAUDE_CONFIG_DIR=/c"})
	if slices.ContainsFunc(env, func(kv string) bool { return strings.Contains(kv, "KEY") || strings.Contains(kv, "TOKEN") }) {
		t.Fatalf("secret leaked: %v", env)
	}
	if !slices.Contains(env, "HOME=/h") || !slices.Contains(env, "CLAUDE_CONFIG_DIR=/c") {
		t.Fatalf("needed vars dropped: %v", env)
	}
}

func TestParseStreamJSON(t *testing.T) {
	ok := `{"type":"system","subtype":"init","model":"claude-x","tools":[],"mcp_servers":[]}
{"type":"assistant","message":{}}
{"type":"result","subtype":"success","is_error":false,"result":"Click File.","usage":{"input_tokens":3,"cache_read_input_tokens":10,"output_tokens":5}}
`
	res, err := parseStreamJSON(strings.NewReader(ok))
	if err != nil || res.Text != "Click File." || res.Model != "claude-x" || res.InputTokens != 13 || res.OutputTokens != 5 {
		t.Fatalf("got %+v, %v", res, err)
	}
	withTools := `{"type":"system","subtype":"init","tools":["Bash"],"mcp_servers":[]}` + "\n"
	if _, err := parseStreamJSON(strings.NewReader(withTools)); !errors.Is(err, ErrClaudeToolsNotLocked) {
		t.Fatalf("tools must fail closed, got %v", err)
	}
	withMCP := `{"type":"system","subtype":"init","tools":[],"mcp_servers":[{"name":"x"}]}` + "\n"
	if _, err := parseStreamJSON(strings.NewReader(withMCP)); !errors.Is(err, ErrClaudeToolsNotLocked) {
		t.Fatalf("MCP must fail closed, got %v", err)
	}
	if _, err := parseStreamJSON(strings.NewReader(`{"type":"result","is_error":true,"result":"Not logged in"}` + "\n")); err == nil || !strings.Contains(err.Error(), "Not logged in") {
		t.Fatalf("error result not surfaced: %v", err)
	}
	if _, err := parseStreamJSON(strings.NewReader("")); !errors.Is(err, ErrClaudeNoResult) {
		t.Fatalf("expected no-result, got %v", err)
	}
}

func TestParseHexTranscribe(t *testing.T) {
	if s, err := parseHexTranscribe([]byte(`{"version":4,"status":"ok","text":" open settings "}`), 0, ""); err != nil || s != "open settings" {
		t.Fatalf("got %q %v", s, err)
	}
	if s, err := parseHexTranscribe([]byte(`{"version":4,"status":"error","code":"no-speech","message":"m"}`), 4, ""); err != nil || s != "" {
		t.Fatalf("no-speech should be empty, got %q %v", s, err)
	}
	if _, err := parseHexTranscribe([]byte(`{"version":4,"status":"error","code":"busy","message":"Hex is busy"}`), 1, ""); err == nil {
		t.Fatal("expected error")
	}
	if _, err := parseHexTranscribe(nil, 3, "Hex isn't running"); err == nil || !strings.Contains(err.Error(), "running") {
		t.Fatalf("expected stderr surfaced, got %v", err)
	}
	if s, _ := parseHexTranscribe([]byte("plain text\n"), 0, ""); s != "plain text" {
		t.Fatalf("plain fallback: %q", s)
	}
}

// newTestServer wires fake claude and hex scripts that record their argv/stdin/env.
func newTestServer(t *testing.T) (*Server, string) {
	skipOnWindows(t)
	dir := t.TempDir()
	rec := filepath.Join(dir, "rec")
	if err := os.Mkdir(rec, 0o700); err != nil {
		t.Fatal(err)
	}
	claude := writeScript(t, dir, "claude", `
printf '%s\n' "$@" > "`+rec+`/claude.args"
env > "`+rec+`/claude.env"
pwd > "`+rec+`/claude.pwd"
cat > "`+rec+`/claude.stdin"
echo '{"type":"system","subtype":"init","model":"claude-test","tools":[],"mcp_servers":[]}'
echo '{"type":"result","subtype":"success","is_error":false,"result":"Click **Export**.\n`+"```dive-annotations"+`\n{}\n`+"```"+`","usage":{"input_tokens":7,"output_tokens":4}}'
`)
	hexBin := writeScript(t, dir, "hex", `
printf '%s\n' "$@" > "`+rec+`/hex.args"
for last; do :; done
cp "$last" "`+rec+`/hex.audio"
echo '{"version":4,"status":"ok","text":"where is export"}'
`)
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "ANTHROPIC_API_KEY=sk-should-not-leak"}
	s := &Server{
		Claude: &ClaudeRunner{Bin: claude, Timeout: 10 * time.Second, Environ: env},
		Hex:    &HexRunner{Bin: hexBin, Timeout: 10 * time.Second, Environ: env},
		Token:  testToken,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	return s, rec
}

func do(t *testing.T, h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestGuard(t *testing.T) {
	s, _ := newTestServer(t)
	h := s.Handler()
	mk := func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/v1/models", nil)
		r.Header.Set("x-api-key", testToken)
		return r
	}
	if rr := do(t, h, mk()); rr.Code != 200 {
		t.Fatalf("authorized request failed: %d %s", rr.Code, rr.Body)
	}
	r := mk()
	r.Header.Del("x-api-key")
	r.Header.Set("Authorization", "Bearer "+testToken)
	if rr := do(t, h, r); rr.Code != 200 {
		t.Fatalf("bearer auth failed: %d", rr.Code)
	}
	r = mk()
	r.Header.Set("x-api-key", "wrong")
	if rr := do(t, h, r); rr.Code != 401 {
		t.Fatalf("wrong token accepted: %d", rr.Code)
	}
	r = mk()
	r.Header.Set("Origin", "https://evil.example")
	if rr := do(t, h, r); rr.Code != 403 {
		t.Fatalf("browser origin accepted: %d", rr.Code)
	}
	r = mk()
	r.Host = "evil.example:8765"
	if rr := do(t, h, r); rr.Code != 403 {
		t.Fatalf("rebinding host accepted: %d", rr.Code)
	}
	s.NoAuth = true
	r = mk()
	r.Header.Del("x-api-key")
	if rr := do(t, h, r); rr.Code != 200 {
		t.Fatalf("no-auth mode rejected: %d", rr.Code)
	}
}

func TestMessagesEndToEndWithFakeClaude(t *testing.T) {
	s, rec := newTestServer(t)
	body := `{"model":"default","system":"TUTOR","max_tokens":1024,"messages":[{"role":"user","content":[
		{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"QUJD"}},
		{"type":"text","text":"where is export"}]}]}`
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/v1/messages", strings.NewReader(body))
	r.Header.Set("x-api-key", testToken)
	r.Header.Set("anthropic-version", "2023-06-01")
	rr := do(t, s.Handler(), r)
	if rr.Code != 200 {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var resp struct {
		Type    string `json:"type"`
		Content []struct {
			Type, Text string
		} `json:"content"`
		Usage struct {
			InputTokens  int64 `json:"input_tokens"`
			OutputTokens int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Type != "message" || len(resp.Content) != 1 || !strings.Contains(resp.Content[0].Text, "```dive-annotations") || resp.Usage.InputTokens != 7 {
		t.Fatalf("unexpected response: %s", rr.Body)
	}
	args, _ := os.ReadFile(filepath.Join(rec, "claude.args"))
	if !strings.Contains(string(args), "TUTOR") || strings.Contains(string(args), "--model") {
		t.Errorf("bad claude args:\n%s", args)
	}
	envOut, _ := os.ReadFile(filepath.Join(rec, "claude.env"))
	if strings.Contains(string(envOut), "sk-should-not-leak") {
		t.Error("ANTHROPIC_API_KEY leaked into claude's environment")
	}
	stdin, _ := os.ReadFile(filepath.Join(rec, "claude.stdin"))
	if !bytes.Contains(stdin, []byte(`"data":"QUJD"`)) {
		t.Errorf("screenshot not forwarded: %s", stdin)
	}
	pwd, _ := os.ReadFile(filepath.Join(rec, "claude.pwd"))
	if !strings.Contains(string(pwd), "dive-claude-ro-") {
		t.Errorf("claude not run in the read-only workdir: %s", pwd)
	}
}

func TestTranscriptionsEndToEndWithFakeHex(t *testing.T) {
	s, rec := newTestServer(t)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "audio.wav")
	_, _ = fw.Write([]byte("RIFFfakewav"))
	_ = mw.WriteField("model", "hex")
	_ = mw.WriteField("language", "en")
	_ = mw.WriteField("response_format", "json")
	_ = mw.Close()
	r := httptest.NewRequest(http.MethodPost, "http://localhost:8765/v1/audio/transcriptions", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.Header.Set("Authorization", "Bearer "+testToken)
	rr := do(t, s.Handler(), r)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"text":"where is export"`) {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	args, _ := os.ReadFile(filepath.Join(rec, "hex.args"))
	if !strings.HasPrefix(string(args), "transcribe\n--json\n--language\nen\n") {
		t.Errorf("bad hex args:\n%s", args)
	}
	audio, _ := os.ReadFile(filepath.Join(rec, "hex.audio"))
	if string(audio) != "RIFFfakewav" {
		t.Errorf("audio not passed through: %q", audio)
	}
}

func TestRequireLoopbackAddr(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:8765", "[::1]:1", "localhost:9"} {
		if err := requireLoopbackAddr(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"0.0.0.0:8765", ":8765", "192.168.1.2:1"} {
		if err := requireLoopbackAddr(bad); err == nil {
			t.Errorf("%s should be rejected", bad)
		}
	}
}

func TestLoadOrCreateTokenIsStableAndPrivate(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a", "token")
	a, err := loadOrCreateToken(p)
	if err != nil {
		t.Fatal(err)
	}
	b, err := loadOrCreateToken(p)
	if err != nil || a != b || !strings.HasPrefix(a, "dcb_") {
		t.Fatalf("token not stable: %q %q %v", a, b, err)
	}
	if runtime.GOOS != "windows" {
		fi, _ := os.Stat(p)
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("token mode %v", fi.Mode().Perm())
		}
	}
}
