package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// hexExitNoSpeech is `hex transcribe`'s documented exit code when no speech was heard.
const hexExitNoSpeech = 4

var (
	allowedAudioExt = map[string]bool{
		".wav": true, ".m4a": true, ".mp4": true, ".mov": true, ".caf": true, ".aiff": true,
		".mp3": true, ".flac": true, ".ogg": true, ".webm": true,
	}
	languagePattern = regexp.MustCompile(`^[A-Za-z]{2,3}([_-][A-Za-z0-9]{2,8})?$`)
)

// HexRunner transcribes audio with Hex's selected local model via `hex transcribe --json`.
type HexRunner struct {
	Bin     string
	Timeout time.Duration
	Environ []string // overrides os.Environ() (tests)
}

func (h *HexRunner) Probe(ctx context.Context) error {
	bin, err := exec.LookPath(h.Bin)
	if err != nil {
		return fmt.Errorf("hex CLI not found: %w", err)
	}
	h.Bin = bin
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pctx, bin, "transcribe", "--help")
	cmd.Env = h.childEnv()
	if out, err := cmd.Output(); err != nil || !bytes.Contains(out, []byte("--json")) {
		return fmt.Errorf("this hex build has no `transcribe --json`: %v", err)
	}
	return nil
}

func (h *HexRunner) childEnv() []string {
	env := h.Environ
	if env == nil {
		env = os.Environ()
	}
	return MinimalChildEnv(env)
}

// Transcribe writes the upload to a private temp file and returns Hex's transcript. No speech is
// not an error: it returns "".
func (h *HexRunner) Transcribe(ctx context.Context, audio io.Reader, ext, language string) (string, error) {
	ext = strings.ToLower(strings.TrimSpace(ext))
	if ext == "" {
		ext = ".wav"
	}
	if !allowedAudioExt[ext] {
		return "", fmt.Errorf("unsupported audio type %q", ext)
	}
	dir, err := os.MkdirTemp("", "dive-hex-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "audio"+ext)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(f, audio); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}

	args := []string{"transcribe", "--json"}
	if lang := strings.TrimSpace(language); lang != "" && lang != "system" && lang != "auto" {
		if !languagePattern.MatchString(lang) {
			return "", fmt.Errorf("invalid language %q", lang)
		}
		args = append(args, "--language", lang)
	}
	args = append(args, path)

	if h.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, h.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, h.Bin, args...)
	cmd.Env = h.childEnv()
	cmd.Dir = dir
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr boundedBuffer
	stdout.limit, stderr.limit = 1<<20, 16<<10
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return parseHexTranscribe([]byte(stdout.String()), exitCode(runErr), stderr.String())
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// parseHexTranscribe reads hex's versioned JSON reply. Success carries "text"; failures carry
// status "error" with a code and message.
func parseHexTranscribe(out []byte, code int, stderr string) (string, error) {
	var reply struct {
		Status  string `json:"status"`
		Code    string `json:"code"`
		Message string `json:"message"`
		Text    string `json:"text"`
	}
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) > 0 && trimmed[0] == '{' && json.Unmarshal(trimmed, &reply) == nil {
		if reply.Code == "no-speech" || code == hexExitNoSpeech {
			return "", nil
		}
		if reply.Status == "error" || code != 0 {
			msg := reply.Message
			if msg == "" {
				msg = reply.Code
			}
			return "", fmt.Errorf("hex: %s", firstLine(msg))
		}
		return strings.TrimSpace(reply.Text), nil
	}
	if code == hexExitNoSpeech {
		return "", nil
	}
	if code != 0 {
		msg := firstLine(stderr)
		if msg == "" {
			msg = fmt.Sprintf("exit status %d", code)
		}
		return "", fmt.Errorf("hex: %s", msg)
	}
	// Older builds without --json support print plain text.
	return strings.TrimSpace(string(trimmed)), nil
}
