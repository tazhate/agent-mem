package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tazhate/agent-mem/internal/config"
)

var schema = map[string]any{"type": "object", "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}, "required": []string{"ok"}}

func TestAnthropicFallback(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("x-api-key") != "k" || r.URL.Path != "/v1/messages" {
			w.WriteHeader(401)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "output_config") {
			w.WriteHeader(400)
			w.Write([]byte(`{"error":{"message":"output_config: not supported"}}`))
			return
		}
		w.Write([]byte(`{"content":[{"type":"text","text":"Here:\n` + "```json\\n{\\\"ok\\\":true}\\n```" + `"}]}`))
	}))
	defer srv.Close()
	p, _ := New(t.Context(), config.ProviderConfig{Kind: "anthropic", BaseURL: srv.URL, Key: "k"})
	out, err := p.Complete(t.Context(), Request{System: "s", User: "u", Schema: schema})
	if err != nil || string(out) != `{"ok":true}` || calls.Load() != 2 {
		t.Fatalf("out=%s err=%v calls=%d", out, err, calls.Load())
	}
}

func TestAnthropicGatewayIgnoresOutputConfig(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			System any `json:"system"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(400)
			return
		}
		// A gateway (z.ai with GLM) accepts output_config with a 200 and silently ignores it:
		// the schema must reach the model through the system prompt in that first request.
		var system string
		switch s := req.System.(type) {
		case string:
			system = s
		case []any:
			for _, part := range s {
				if m, _ := part.(map[string]any); m != nil {
					system += fmt.Sprint(m["text"])
				}
			}
		}
		if !strings.Contains(system, `"ok"`) {
			t.Errorf("first request carried no prompt-side schema: %q", system)
		}
		w.Write([]byte(`{"content":[{"type":"text","text":"Here:\n` + "```json\\n{\\\"ok\\\":true}\\n```" + `"}]}`))
	}))
	defer srv.Close()
	p, _ := New(t.Context(), config.ProviderConfig{Kind: "anthropic", BaseURL: srv.URL, Key: "k"})
	out, err := p.Complete(t.Context(), Request{System: "s", User: "u", Schema: schema})
	if err != nil || string(out) != `{"ok":true}` || calls.Load() != 1 {
		t.Fatalf("out=%s err=%v calls=%d", out, err, calls.Load())
	}
}

func TestOpenAIAndChain(t *testing.T) {
	fail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(429) }))
	defer fail.Close()
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		if rf, _ := req["response_format"].(map[string]any); rf["type"] != "json_schema" {
			t.Errorf("response_format: %v", rf)
		}
		w.Write([]byte(`{"choices":[{"message":{"content":"{\"ok\":true}"}}]}`))
	}))
	defer ok.Close()
	ch, err := NewChain(t.Context(), []config.ProviderConfig{
		{Name: "a", Kind: "openai", BaseURL: fail.URL},
		{Name: "b", Kind: "openai", BaseURL: ok.URL, Key: "env:AMEM_TEST_KEY_UNSET_OK"},
		{Name: "c", Kind: "openai", BaseURL: ok.URL},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ch.Name() != "a>c" {
		t.Fatalf("misconfigured provider not skipped: %s", ch.Name())
	}
	out, err := ch.Complete(t.Context(), Request{Schema: schema})
	if err != nil || string(out) != `{"ok":true}` {
		t.Fatalf("%s %v", out, err)
	}
}

func TestExec(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-cli")
	// Echoes a claude -p style envelope and proves the schema placeholder and env were set.
	os.WriteFile(script, []byte(`#!/bin/sh
cat > /dev/null
[ "$AMEM_DISABLE" = 1 ] || exit 3
case "$2" in *'"ok"'*) ;; *) exit 4;; esac
echo '{"type":"result","is_error":false,"result":"x","structured_output":{"ok":true}}'
`), 0o755)
	p, _ := newProvider(t.Context(), config.ProviderConfig{Kind: "exec", Command: []string{script, "--json-schema", PhSchema, "--model", PhModel}}, dir)
	out, err := p.Complete(t.Context(), Request{System: "s", User: "u", Schema: schema})
	if err != nil || string(out) != `{"ok":true}` {
		t.Fatalf("%s %v", out, err)
	}
}

func TestExecUsesStableWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	scratch := filepath.Join(dir, "tmp")
	projects := filepath.Join(dir, "projects")
	if err := os.MkdirAll(scratch, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(projects, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", scratch)
	t.Setenv("AMEM_TEST_CWD_LOG", filepath.Join(dir, "cwds"))
	t.Setenv("AMEM_TEST_PROJECTS", projects)
	script := filepath.Join(dir, "fake-cli")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
cat > /dev/null
printf '%s\n' "$PWD" >> "$AMEM_TEST_CWD_LOG"
mkdir -p "$AMEM_TEST_PROJECTS/$(pwd | tr '/' '-')"
echo '{"ok":true}'
`), 0o755); err != nil {
		t.Fatal(err)
	}
	p, err := newProvider(t.Context(), config.ProviderConfig{Kind: "exec", Command: []string{script}}, dir)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := p.Complete(t.Context(), Request{Schema: schema}); err != nil {
			t.Fatal(err)
		}
	}
	body, err := os.ReadFile(filepath.Join(dir, "cwds"))
	if err != nil {
		t.Fatal(err)
	}
	cwds := strings.Split(strings.TrimSpace(string(body)), "\n")
	workDir := filepath.Join(dir, "exec-cwd")
	if len(cwds) != 2 || cwds[0] != workDir || cwds[1] != workDir {
		t.Fatalf("working directories = %q, want two calls in %q", cwds, workDir)
	}
	entries, err := os.ReadDir(projects)
	if err != nil || len(entries) != 1 {
		t.Fatalf("fake CLI project directories = %d, %v", len(entries), err)
	}
	leftovers, err := os.ReadDir(scratch)
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("per-call scratch directories left behind = %d, %v", len(leftovers), err)
	}
	if st, err := os.Stat(workDir); err != nil || !st.IsDir() {
		t.Fatalf("stable working directory removed: %v", err)
	}
}

func TestExtractJSONProseWithBraces(t *testing.T) {
	for in, want := range map[string]string{
		`Here is {the} answer: {"ok":true}`: `{"ok":true}`,
		"{} then {\"ok\":true}":             `{"ok":true}`,
		"```json\n{\"a\":{\"b\":1}}\n```":   `{"a":{"b":1}}`,
		`{}`:                                `{}`,
	} {
		got, err := extractJSON(in)
		if err != nil || string(got) != want {
			t.Errorf("extractJSON(%q) = %s, %v; want %s", in, got, err, want)
		}
	}
}

func TestOpenAIMaxCompletionTokens(t *testing.T) {
	var sawLegacy bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		if _, ok := req["max_tokens"]; ok {
			sawLegacy = true
		}
		if _, ok := req["max_completion_tokens"]; !ok {
			t.Error("max_completion_tokens not sent")
		}
		w.Write([]byte(`{"choices":[{"message":{"content":"{\"ok\":true}"}}]}`))
	}))
	defer srv.Close()
	p, _ := New(t.Context(), config.ProviderConfig{Kind: "openai", BaseURL: srv.URL})
	if _, err := p.Complete(t.Context(), Request{Schema: schema, MaxTokens: 100}); err != nil || sawLegacy {
		t.Fatalf("err=%v legacy=%v", err, sawLegacy)
	}
}

func TestExecKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "hang")
	// A grandchild keeps stdout open; without killing the group Run would wait for it.
	os.WriteFile(script, []byte("#!/bin/sh\nsleep 30 &\nsleep 30\n"), 0o755)
	p, _ := newProvider(t.Context(), config.ProviderConfig{Kind: "exec", Command: []string{script}}, dir)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := p.Complete(ctx, Request{Schema: schema}); err == nil {
		t.Fatal("expected timeout error")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("exec timeout took %s", d)
	}
}

func TestChainPerProviderTimeout(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer slow.Close()
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"{\"ok\":true}"}}]}`))
	}))
	defer ok.Close()
	ch, _ := NewChain(t.Context(), []config.ProviderConfig{{Kind: "openai", BaseURL: slow.URL}, {Kind: "openai", BaseURL: ok.URL}})
	ch.Timeout = 300 * time.Millisecond
	if out, err := ch.Complete(t.Context(), Request{Schema: schema}); err != nil || string(out) != `{"ok":true}` {
		t.Fatalf("fallback after timeout: %s %v", out, err)
	}
}

func TestClaudePresetUsesSubscriptionEnv(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "claude") // the preset is recognized by the command name
	os.WriteFile(script, []byte(`#!/bin/sh
cat > /dev/null
[ -z "$ANTHROPIC_BASE_URL$ANTHROPIC_API_KEY$ANTHROPIC_DEFAULT_HAIKU_MODEL" ] || { echo "leaked: $ANTHROPIC_BASE_URL" >&2; exit 5; }
echo '{"type":"result","is_error":false,"structured_output":{"ok":true}}'
`), 0o755)
	t.Setenv("ANTHROPIC_BASE_URL", "https://api.z.ai/api/anthropic")
	t.Setenv("ANTHROPIC_API_KEY", "sk-test")
	t.Setenv("ANTHROPIC_DEFAULT_HAIKU_MODEL", "glm-5.3-flash")
	p, _ := newProvider(t.Context(), config.ProviderConfig{Kind: "exec", Command: []string{script}}, dir)
	if out, err := p.Complete(t.Context(), Request{Schema: schema}); err != nil || string(out) != `{"ok":true}` {
		t.Fatalf("%s %v", out, err)
	}
}

func TestAccountTruncationAndMaxTokens(t *testing.T) {
	var status atomic.Int32
	var sentMax atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MaxTokens int64 `json:"max_tokens"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		sentMax.Store(req.MaxTokens)
		if code := int(status.Load()); code != 200 {
			w.WriteHeader(code)
			w.Write([]byte(`{"error":{"message":"invalid x-api-key"}}`))
			return
		}
		w.Write([]byte(`{"content":[{"type":"text","text":"{\"ok\":"}],"stop_reason":"max_tokens"}`))
	}))
	defer srv.Close()
	p, _ := New(t.Context(), config.ProviderConfig{Kind: "anthropic", BaseURL: srv.URL, MaxTokens: 50})
	status.Store(401)
	_, err := p.Complete(t.Context(), Request{Schema: schema, MaxTokens: 4096})
	if pe, ok := errors.AsType[*Error](err); !ok || !pe.Retryable {
		t.Fatalf("401 must keep the batch (retryable): %v", err)
	}
	if sentMax.Load() != 50 {
		t.Fatalf("config max_tokens ignored: sent %d", sentMax.Load())
	}
	status.Store(200)
	_, err = p.Complete(t.Context(), Request{Schema: schema})
	if pe, ok := errors.AsType[*Error](err); !ok || pe.Retryable || !errors.Is(err, errTruncated) {
		t.Fatalf("truncated output must be permanent: %v", err)
	}
}

func TestExecLingeringChildKeepsAnswer(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "linger")
	// Answers and exits 0, but a background child keeps stdout open past WaitDelay.
	os.WriteFile(script, []byte("#!/bin/sh\necho '{\"ok\":true}'\nsleep 30 &\nexit 0\n"), 0o755)
	p, _ := newProvider(t.Context(), config.ProviderConfig{Kind: "exec", Command: []string{script}}, dir)
	out, err := p.Complete(t.Context(), Request{Schema: schema})
	if err != nil || !strings.Contains(string(out), "ok") {
		t.Fatalf("answer lost: %v %s", err, out)
	}
}

// connectWarn is what claude -p prints on stderr whenever an API key or another auth source
// is set. In the November outage it was the only text that reached the log.
const connectWarn = "⚠ claude.ai connectors are disabled because ANTHROPIC_API_KEY or another auth source is set and takes precedence over your claude.ai login · Unset it to load your organization's connectors"

func execScript(t *testing.T, body string) Provider {
	t.Helper()
	script := filepath.Join(t.TempDir(), "fake-cli")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat > /dev/null\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return &execProvider{name: "claude-cli", command: []string{script}}
}

func TestExecFailureKeepsStdoutAndStderr(t *testing.T) {
	// The real message is on stdout; stderr only carries claude's connectors warning.
	p := execScript(t, `echo 'Error: not logged in · please run /login' >&2
echo "Payment required: credit balance is too low"
exit 1
`)
	_, err := p.Complete(t.Context(), Request{Schema: schema})
	want := "claude-cli: exit status 1: Payment required: credit balance is too low; Error: not logged in"
	if err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("stdout cause hidden by stderr:\n got %q\nwant prefix %q", err, want)
	}
}

func TestExecFailureJSONEnvelope(t *testing.T) {
	// claude -p --output-format json on a failed call: the cause comes after a long usage
	// block, far beyond any cut of the head. This is the December outage's log line.
	p := execScript(t, `echo '{"duration_api_ms":0,"stop_reason":"stop_sequence","session_id":"c1c57a84-a5a3-423c-993b-3c97b7d0141c","total_cost_usd":0,"usage":{"output_tokens_details":{"thinking_tokens":0},"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0,"server_tool_use":{"web_search_requests":0}},"modelUsage":{"claude-haiku":{"inputTokens":0,"outputTokens":0}},"is_error":true,"num_turns":1,"subtype":"success","api_error_status":529,"api_error_type":"overloaded_error","result":"Overloaded","type":"result"}'
exit 1
`)
	_, err := p.Complete(t.Context(), Request{Schema: schema})
	want := "claude-cli: exit status 1: api error 529 overloaded_error: Overloaded"
	if err == nil || err.Error() != want {
		t.Fatalf("\n got %q\nwant %q", err, want)
	}
}

func TestExecErrorEnvelopeOnExitZero(t *testing.T) {
	// claude exits 0 and reports the failure inside the envelope.
	p := execScript(t, `echo '{"type":"result","subtype":"error_during_execution","is_error":true,"result":"Credit balance is too low","usage":{"input_tokens":4200}}'
`)
	_, err := p.Complete(t.Context(), Request{Schema: schema})
	want := "claude-cli: cli reported error: (error_during_execution): Credit balance is too low"
	if err == nil || err.Error() != want {
		t.Fatalf("\n got %q\nwant %q", err, want)
	}
}

func TestExecFailureBothStreamsAndWarning(t *testing.T) {
	// November form, end to end: stdout holds the cause, stderr the warning that used to
	// replace it. The warning travels by variable: it holds an apostrophe.
	t.Setenv("AMEM_TEST_WARN", connectWarn)
	p := execScript(t, `echo "$AMEM_TEST_WARN" >&2
echo "Invalid API key · Please run /login"
exit 1
`)
	_, err := p.Complete(t.Context(), Request{Schema: schema})
	got := err.Error()
	if !strings.HasPrefix(got, "claude-cli: exit status 1: Invalid API key · Please run /login; ⚠ claude.ai connectors are disabled") {
		t.Fatalf("cause or warning lost: %q", got)
	}
	if strings.Contains(got, "connectors are disabled because") && len(got) > 420 {
		t.Fatalf("stderr not bounded: %d bytes", len(got))
	}
}

func TestExecFailureMasksSecretsAndBoundsOutput(t *testing.T) {
	p := execScript(t, `echo "ANTHROPIC_API_KEY=sk-ant-abcdefghijklmnopqrstuvwxyz0123 invalid" >&2
echo "`+strings.Repeat("x", 5000)+` prompt echo"
exit 1
`)
	_, err := p.Complete(t.Context(), Request{Schema: schema})
	got := ""
	if err != nil {
		got = err.Error()
	}
	if strings.Contains(got, "sk-ant-abcdef") || !strings.Contains(got, "[REDACTED:") {
		t.Fatalf("secret reached the error text: %q", got)
	}
	if len(got) > 420 {
		t.Fatalf("output not bounded: %d bytes", len(got))
	}
}
