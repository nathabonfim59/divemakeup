// Command dive-claude-bridge is a loopback-only sidecar that lets Dive Makeup run entirely on a
// Claude subscription with local speech recognition:
//
//	mic (Dive Makeup) ──PCM/WAV──► POST /v1/audio/transcriptions ──► `hex transcribe`   (local STT)
//	transcript + screenshot ─────► POST /v1/messages             ──► `claude -p`        (subscription)
//	reply text + dive-annotations ◄──────────────────────────────────┘
//
// Dive Makeup talks to it through its existing Custom provider (Anthropic-compatible protocol)
// and its OpenAI-compatible STT slot, so ./cmd/dive keeps its zero-os/exec guarantee (ADR-0006):
// every child process lives here, in a separate binary. See docs/adr/0007-hex-claude-bridge.md.
package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const defaultAddr = "127.0.0.1:8765"

func main() {
	addr := flag.String("addr", defaultAddr, "Loopback listen address (host must be 127.0.0.1, ::1 or localhost)")
	tokenFile := flag.String("token-file", "", "Bridge token file (default <UserConfigDir>/DiveMakeup/state/claude-bridge/token)")
	claudeBin := flag.String("claude", "claude", "Path to the official claude CLI")
	hexBin := flag.String("hex", "hex", "Path to the hex CLI")
	model := flag.String("model", "", "Force a claude --model for every turn (default: the model Dive Makeup asks for; \"default\" or empty uses your Claude Code default)")
	timeout := flag.Duration("timeout", 120*time.Second, "Upper bound for one claude or hex invocation")
	noAuth := flag.Bool("insecure-no-auth", false, "Accept requests without the bridge token (any local process could then spend your subscription)")
	printToken := flag.Bool("print-token", false, "Print the bridge token (creating it if needed) and exit")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	tf := strings.TrimSpace(*tokenFile)
	if tf == "" {
		def, err := defaultTokenPath()
		if err != nil {
			fatal(logger, "resolve token path", err)
		}
		tf = def
	}
	token, err := loadOrCreateToken(tf)
	if err != nil {
		fatal(logger, "load bridge token", err)
	}
	if *printToken {
		fmt.Println(token)
		return
	}

	if err := requireLoopbackAddr(*addr); err != nil {
		fatal(logger, "listen address", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	claude := &ClaudeRunner{Bin: *claudeBin, ForcedModel: *model, Timeout: *timeout}
	probeCtx, cancelProbe := context.WithTimeout(ctx, 15*time.Second)
	if err := claude.Probe(probeCtx); err != nil {
		cancelProbe()
		fatal(logger, "claude CLI probe", err)
	}
	cancelProbe()
	hexr := &HexRunner{Bin: *hexBin, Timeout: *timeout}
	if err := hexr.Probe(ctx); err != nil {
		// Not fatal: chat still works, and Hex may be installed or started later.
		logger.Warn("hex CLI unavailable; voice transcription will fail until it is", "err", err)
	}

	srv := &Server{Claude: claude, Hex: hexr, Token: token, NoAuth: *noAuth, Logger: logger}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		fatal(logger, "listen", err)
	}
	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      *timeout + 15*time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()

	base := "http://" + ln.Addr().String() + "/v1"
	logger.Info("dive-claude-bridge ready",
		"base_url", base,
		"token_file", tf,
		"auth", !*noAuth,
	)
	fmt.Fprintf(os.Stderr, "\nConfigure Dive Makeup → Custom provider:\n  protocol: Anthropic-compatible\n  base URL: %s\n  model:    claude-vision-default (or default)\n  API key:  contents of %s\nSpeech → STT: OpenAI-compatible, base URL %s, model hex\n\n", base, tf, base)

	if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fatal(logger, "serve", err)
	}
}

func fatal(logger *slog.Logger, what string, err error) {
	logger.Error(what, "err", err)
	os.Exit(1)
}

func requireLoopbackAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("%q is not a loopback address; the bridge never listens beyond this machine", host)
	}
	return nil
}

func defaultTokenPath() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(base) == "" {
		return "", fmt.Errorf("resolve user config dir: %w", err)
	}
	return filepath.Join(base, "DiveMakeup", "state", "claude-bridge", "token"), nil
}

// loadOrCreateToken returns the persistent bridge token, creating a fresh 256-bit one (0600) when absent.
// The token is stable across restarts so it only has to be pasted into Dive Makeup once.
func loadOrCreateToken(path string) (string, error) {
	if raw, err := os.ReadFile(path); err == nil {
		if tok := strings.TrimSpace(string(raw)); len(tok) >= 32 {
			return tok, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	tok := "dcb_" + hex.EncodeToString(buf)
	if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
		return "", err
	}
	return tok, nil
}

// Server is the HTTP surface: an Anthropic Messages subset and an OpenAI transcription subset.
type Server struct {
	Claude *ClaudeRunner
	Hex    *HexRunner
	Token  string
	NoAuth bool
	Logger *slog.Logger
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /v1/models", s.guard(s.handleModels))
	mux.HandleFunc("POST /v1/messages", s.guard(s.handleMessages))
	mux.HandleFunc("POST /v1/audio/transcriptions", s.guard(s.handleTranscriptions))
	return mux
}

// guard rejects non-loopback Host headers (DNS rebinding), browser-originated requests (CSRF), and
// requests without the bridge token.
func (s *Server) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host) {
			writeError(w, http.StatusForbidden, "permission_error", "non-loopback Host header")
			return
		}
		if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
			writeError(w, http.StatusForbidden, "permission_error", "browser requests are not accepted")
			return
		}
		if !s.NoAuth && !s.authorized(r) {
			writeError(w, http.StatusUnauthorized, "authentication_error", "missing or wrong bridge token")
			return
		}
		next(w, r)
	}
}

func (s *Server) authorized(r *http.Request) bool {
	got := strings.TrimSpace(r.Header.Get("x-api-key"))
	if got == "" {
		if b, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			got = strings.TrimSpace(b)
		}
	}
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(s.Token)) == 1
}

func loopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) handleModels(w http.ResponseWriter, _ *http.Request) {
	data := make([]map[string]any, 0, len(ModelAliases))
	for _, a := range ModelAliases {
		name := "Claude Code default model"
		if a.Arg != "" {
			name = "Claude " + a.Arg
		}
		data = append(data, map[string]any{"id": a.ID, "type": "model", "object": "model", "display_name": name})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data, "object": "list", "has_more": false})
}

const maxMessagesBody = 8 << 20

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxMessagesBody)
	var req MessagesRequest
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "malformed JSON body")
		return
	}
	if req.Stream {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "streaming is not supported by the bridge")
		return
	}
	turn, err := req.ToTurn()
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	start := time.Now()
	res, err := s.Claude.Run(r.Context(), turn)
	if err != nil {
		if r.Context().Err() != nil {
			return // Dive Makeup cancelled the turn; the child was killed with the request context.
		}
		s.Logger.Warn("claude turn failed", "err", err, "elapsed", time.Since(start).Round(time.Millisecond))
		status := http.StatusBadGateway
		if errors.Is(err, ErrClaudeBusy) {
			status = http.StatusTooManyRequests
		}
		writeError(w, status, "api_error", err.Error())
		return
	}
	s.Logger.Info("claude turn", "model", res.Model, "elapsed", time.Since(start).Round(time.Millisecond),
		"in_tokens", res.InputTokens, "out_tokens", res.OutputTokens, "image", turn.ImageB64 != "")
	writeJSON(w, http.StatusOK, map[string]any{
		"id":            "msg_bridge_" + randomID(),
		"type":          "message",
		"role":          "assistant",
		"model":         res.Model,
		"content":       []map[string]any{{"type": "text", "text": res.Text}},
		"stop_reason":   "end_turn",
		"stop_sequence": nil,
		"usage": map[string]any{
			"input_tokens":  res.InputTokens,
			"output_tokens": res.OutputTokens,
		},
	})
}

const maxAudioBody = 32 << 20

func (s *Server) handleTranscriptions(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAudioBody)
	if err := r.ParseMultipartForm(maxAudioBody); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "expected multipart/form-data with a file field")
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	f, hdr, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "missing file field")
		return
	}
	defer f.Close()
	start := time.Now()
	text, err := s.Hex.Transcribe(r.Context(), f, filepath.Ext(hdr.Filename), r.FormValue("language"))
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		s.Logger.Warn("hex transcription failed", "err", err)
		writeError(w, http.StatusBadGateway, "api_error", err.Error())
		return
	}
	s.Logger.Info("hex transcription", "elapsed", time.Since(start).Round(time.Millisecond), "chars", len(text))
	writeJSON(w, http.StatusOK, map[string]any{"text": text})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, typ, msg string) {
	writeJSON(w, status, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": typ, "message": msg},
	})
}

func randomID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
