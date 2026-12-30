package provider

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/tazhate/agent-mem/internal/config"
	"github.com/tazhate/agent-mem/internal/redact"
)

var httpClient = &http.Client{Timeout: 3 * time.Minute}

func post(ctx context.Context, name, url string, headers map[string]string, body any) ([]byte, int, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, 0, permanent(name, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return nil, 0, permanent(name, err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, 0, retryable(name, err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, resp.StatusCode, retryable(name, err)
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return out, resp.StatusCode, retryable(name, fmt.Errorf("HTTP %d: %.300s", resp.StatusCode, out))
	case accountProblem(resp.StatusCode, out):
		// A bad key or an empty balance is fixed by the user, not by dropping the batch: keep
		// it queued and retry with backoff.
		return out, resp.StatusCode, retryable(name, fmt.Errorf("HTTP %d (check the key and billing): %.300s", resp.StatusCode, out))
	case resp.StatusCode >= 400:
		return out, resp.StatusCode, permanent(name, fmt.Errorf("HTTP %d: %.300s", resp.StatusCode, out))
	}
	return out, resp.StatusCode, nil
}

// accountProblem reports auth and billing failures.
func accountProblem(status int, body []byte) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden:
		return true
	case http.StatusBadRequest:
		return mentions(body, "credit balance", "billing", "insufficient_quota")
	}
	return false
}

// errTruncated is output cut off by the token limit; retrying the same request gets the same.
var errTruncated = errors.New("output truncated by the token limit; raise max_tokens")

// --- Anthropic Messages -----------------------------------------------------

type anthropic struct {
	name, base, key, model string
	maxTokens              int
}

func (a *anthropic) Name() string { return a.name }

func (a *anthropic) Complete(ctx context.Context, req Request) (json.RawMessage, error) {
	url := cmp.Or(a.base, "https://api.anthropic.com") + "/v1/messages"
	headers := map[string]string{"x-api-key": a.key, "anthropic-version": "2023-06-01"}
	// The schema rides in output_config AND in the system prompt. Gateways
	// exist that accept output_config with a 200 and then ignore it (z.ai with
	// GLM models); without the prompt-side copy the model never sees any
	// format instruction and answers in markdown.
	system := req.System + schemaPrompt(req.Schema)
	body := map[string]any{
		"model":      cmp.Or(a.model, "claude-haiku-4-5"),
		"max_tokens": cmp.Or(a.maxTokens, req.MaxTokens, 4096),
		"system":     system,
		"messages":   []map[string]any{{"role": "user", "content": req.User}},
		"output_config": map[string]any{
			"format": map[string]any{"type": "json_schema", "schema": req.Schema},
		},
	}
	out, status, err := post(ctx, a.name, url, headers, body)
	if err != nil && status == http.StatusBadRequest && strings.Contains(string(out), "output_config") {
		// Models or gateways without structured outputs: the prompt-side schema
		// copy is already in the system message, just drop the config.
		delete(body, "output_config")
		out, _, err = post(ctx, a.name, url, headers, body)
	}
	if err != nil {
		return nil, err
	}
	var resp struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, retryable(a.name, err)
	}
	if resp.StopReason == "max_tokens" {
		return nil, permanent(a.name, errTruncated)
	}
	var text strings.Builder
	for _, c := range resp.Content {
		if c.Type == "text" {
			text.WriteString(c.Text)
		}
	}
	raw, err := extractJSON(text.String())
	if err != nil {
		return nil, permanent(a.name, err)
	}
	return raw, nil
}

// --- OpenAI-compatible chat completions --------------------------------------

type openai struct {
	name, base, key, model string
	maxTokens              int
}

func (o *openai) Name() string { return o.name }

func (o *openai) Complete(ctx context.Context, req Request) (json.RawMessage, error) {
	url := cmp.Or(o.base, "https://api.openai.com/v1") + "/chat/completions"
	headers := map[string]string{}
	if o.key != "" {
		headers["Authorization"] = "Bearer " + o.key
	}
	body := map[string]any{
		"model": cmp.Or(o.model, "gpt-5-mini"),
		"messages": []map[string]string{
			{"role": "system", "content": req.System},
			{"role": "user", "content": req.User},
		},
		"response_format": map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name": cmp.Or(req.SchemaName, "result"), "strict": true, "schema": req.Schema,
			},
		},
	}
	// max_tokens is rejected by GPT-5 and o-series models; max_completion_tokens is the
	// current name and OpenAI-compatible servers that predate it ignore unknown fields.
	if n := cmp.Or(o.maxTokens, req.MaxTokens); n > 0 {
		body["max_completion_tokens"] = n
	}
	out, status, err := post(ctx, o.name, url, headers, body)
	if err != nil && status == http.StatusBadRequest && mentions(out, "max_completion_tokens") {
		if n, ok := body["max_completion_tokens"]; ok {
			delete(body, "max_completion_tokens")
			body["max_tokens"] = n
			out, status, err = post(ctx, o.name, url, headers, body)
		}
	}
	// Downgrade the schema only when the server complains about it, not on any 400
	// (context length, bad model name...).
	if err != nil && status == http.StatusBadRequest && mentions(out, "response_format", "json_schema", "strict") {
		// Many local servers only know json_object (or nothing): put the schema in the prompt.
		body["response_format"] = map[string]any{"type": "json_object"}
		body["messages"] = []map[string]string{
			{"role": "system", "content": req.System + schemaPrompt(req.Schema)},
			{"role": "user", "content": req.User},
		}
		out, status, err = post(ctx, o.name, url, headers, body)
		if err != nil && status == http.StatusBadRequest && mentions(out, "response_format", "json_object") {
			delete(body, "response_format")
			out, _, err = post(ctx, o.name, url, headers, body)
		}
	}
	if err != nil {
		return nil, err
	}
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, retryable(o.name, err)
	}
	if len(resp.Choices) == 0 {
		return nil, retryable(o.name, errors.New("empty choices"))
	}
	if resp.Choices[0].FinishReason == "length" {
		return nil, permanent(o.name, errTruncated)
	}
	raw, err := extractJSON(resp.Choices[0].Message.Content)
	if err != nil {
		return nil, permanent(o.name, err)
	}
	return raw, nil
}

// --- exec: any CLI on a subscription ------------------------------------------

// Placeholders in exec command arguments.
const (
	PhSchema     = "{schema}"      // schema JSON inline
	PhSchemaFile = "{schema_file}" // path of a temp file holding the schema
	PhOutFile    = "{out_file}"    // the CLI writes its final message here; read instead of stdout
	PhModel      = "{model}"
)

type execProvider struct {
	name    string
	command []string
	model   string
	unset   []string
	workDir string
}

// ClaudeSubscriptionUnset keeps `claude -p` on the user's own login: with any of these set it
// would bill an API key or talk to another backend (z.ai, a proxy) with other model names.
var ClaudeSubscriptionUnset = []string{
	"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "ANTHROPIC_MODEL",
	"ANTHROPIC_SMALL_FAST_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL",
	"ANTHROPIC_DEFAULT_OPUS_MODEL", "CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT",
}

func (e *execProvider) Name() string { return e.name }

func (e *execProvider) Complete(ctx context.Context, req Request) (json.RawMessage, error) {
	workDir := e.workDir
	if workDir == "" {
		workDir = filepath.Join(config.Home(), "exec-cwd")
	}
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return nil, permanent(e.name, err)
	}
	dir, err := os.MkdirTemp("", "amem-exec-")
	if err != nil {
		return nil, permanent(e.name, err)
	}
	defer os.RemoveAll(dir)
	schema, _ := json.Marshal(req.Schema)
	schemaFile := filepath.Join(dir, "schema.json")
	outFile := filepath.Join(dir, "out.txt")
	usesSchema, usesOut := false, false
	args := make([]string, 0, len(e.command))
	for i, a := range e.command {
		if a == PhModel && e.model == "" {
			// No model configured: drop "--model {model}" and let the CLI use its default.
			if i > 0 && strings.HasPrefix(e.command[i-1], "-") && len(args) > 0 {
				args = args[:len(args)-1]
			}
			continue
		}
		if strings.Contains(a, PhSchema) || strings.Contains(a, PhSchemaFile) {
			usesSchema = true
		}
		if strings.Contains(a, PhOutFile) {
			usesOut = true
		}
		a = strings.NewReplacer(PhSchema, string(schema), PhSchemaFile, schemaFile, PhOutFile, outFile, PhModel, e.model).Replace(a)
		args = append(args, a)
	}
	if err := os.WriteFile(schemaFile, schema, 0o600); err != nil {
		return nil, permanent(e.name, err)
	}
	prompt := req.System + "\n\n" + req.User
	if !usesSchema {
		prompt += schemaPrompt(req.Schema)
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir = workDir
	// CLIs spawn helpers that inherit stdout; kill the whole process group on timeout and stop
	// waiting for pipes shortly after, or one hung grandchild blocks the observer forever.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	cmd.Stdin = strings.NewReader(prompt)
	// The observer's own CLI session must not trigger amem hooks again.
	env := os.Environ()
	if len(e.unset) > 0 {
		env = withoutVars(env, e.unset)
	}
	cmd.Env = append(env, "AMEM_DISABLE=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	if cmd.Process != nil {
		// Children that outlived the CLI (and may hold stdout open) go with it.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		err = nil // the CLI answered and exited 0; only a lingering child kept stdout open
	}
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil, permanent(e.name, err)
		}
		return nil, retryable(e.name, fmt.Errorf("%v: %s", err, cliFailure(stdout.String(), stderr.String())))
	}
	text := stdout.String()
	if usesOut {
		if b, err := os.ReadFile(outFile); err == nil {
			text = string(b)
		}
	}
	// claude -p --output-format json wraps the answer: prefer structured_output, then result.
	var wrapped struct {
		StructuredOutput json.RawMessage `json:"structured_output"`
		Result           *string         `json:"result"`
		IsError          bool            `json:"is_error"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(text)), &wrapped) == nil {
		switch {
		case wrapped.IsError:
			return nil, retryable(e.name, fmt.Errorf("cli reported error: %s", cliFailure(text, stderr.String())))
		case len(wrapped.StructuredOutput) > 0 && string(wrapped.StructuredOutput) != "null":
			return wrapped.StructuredOutput, nil
		case wrapped.Result != nil:
			text = *wrapped.Result
		}
	}
	raw, err := extractJSON(text)
	if err != nil {
		return nil, permanent(e.name, err)
	}
	return raw, nil
}

// cliFailure says why a CLI failed. claude -p prints one JSON object on stdout whose cause
// (result, subtype, API error status) comes after a long usage block, so the cause is picked
// out instead of showing the head of the object. stderr is kept too: claude may put the only
// real message there, and always prints a connectors warning there even when stdout has the
// error, so neither stream may hide the other.
func cliFailure(stdout, stderr string) string {
	var parts []string
	if out := strings.TrimSpace(stdout); out != "" {
		parts = append(parts, cmp.Or(jsonCause(out), brief(out, 300)))
	}
	if note := strings.TrimSpace(stderr); note != "" {
		parts = append(parts, brief(note, 200))
	}
	if len(parts) == 0 {
		return "no output"
	}
	return secrets.Clean(strings.Join(parts, "; "))
}

// jsonCause is the readable cause of a JSON error envelope on a CLI's stdout, or "".
func jsonCause(out string) string {
	var env struct {
		Result         *string `json:"result"`
		Subtype        string  `json:"subtype"`
		APIErrorStatus *int    `json:"api_error_status"`
		APIErrorType   string  `json:"api_error_type"`
	}
	if json.Unmarshal([]byte(out), &env) != nil {
		return ""
	}
	var b strings.Builder
	if env.APIErrorStatus != nil {
		fmt.Fprintf(&b, "api error %d", *env.APIErrorStatus)
	}
	if env.APIErrorType != "" {
		fmt.Fprintf(&b, " %s", env.APIErrorType)
	}
	if env.Subtype != "" && env.Subtype != "success" {
		fmt.Fprintf(&b, " (%s)", env.Subtype)
	}
	if env.Result != nil {
		fmt.Fprintf(&b, ": %s", brief(*env.Result, 300))
	}
	return strings.TrimSpace(b.String())
}

// brief makes CLI output fit one log line: one line, at most n runes.
func brief(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		s = string(r[:n]) + "…"
	}
	return s
}

// secrets masks keys and tokens in what a CLI printed before it reaches the log.
var secrets = redact.New(true)

// Presets are ready-made exec commands for subscription CLIs.
var Presets = map[string][]string{
	"claude": {"claude", "-p", "--output-format", "json", "--model", PhModel, "--no-session-persistence",
		"--strict-mcp-config", "--settings", `{"disableAllHooks":true}`, "--tools", "", "--json-schema", PhSchema},
	"codex": {"codex", "exec", "--skip-git-repo-check", "--ephemeral", "--sandbox", "read-only",
		"--model", PhModel, "--output-schema", PhSchemaFile, "-o", PhOutFile, "-"},
	"gemini": {"gemini", "-m", PhModel, "-p", "Answer with the JSON object only."},
}

// PresetModels are cheap, fast defaults per CLI.
var PresetModels = map[string]string{"claude": "haiku", "codex": "", "gemini": "gemini-2.5-flash"}

func mentions(body []byte, words ...string) bool {
	low := strings.ToLower(string(body))
	for _, w := range words {
		if strings.Contains(low, w) {
			return true
		}
	}
	return false
}

func withoutVars(env, names []string) []string {
	out := env[:0:0]
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(names, name) {
			out = append(out, kv)
		}
	}
	return out
}
