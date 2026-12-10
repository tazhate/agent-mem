package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tazhate/agent-mem/internal/daemon"
)

func TestTools(t *testing.T) {
	saved := map[string]any{}
	call := func(op string, params, out any) error {
		switch op {
		case daemon.OpSave:
			saved["text"] = params.(daemon.SaveParams).Text
			saved["files"] = params.(daemon.SaveParams).Files
			if m, ok := out.(*map[string]any); ok {
				*m = map[string]any{"id": 7}
			}
		case daemon.OpSearch:
			*(out.(*[]daemon.SearchHit)) = []daemon.SearchHit{{ID: 7, Type: "gotcha", Title: "vault sealed", Date: "2026-11-05", Tokens: 40}}
		}
		return nil
	}
	ctx := t.Context()
	ct, st := mcp.NewInMemoryTransports()
	srv := New(call, "/repo")
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	tools, err := cs.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) != 5 {
		t.Fatalf("tools: %v %d", err, len(tools.Tools))
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "memory_search", Arguments: map[string]any{"query": "vault"}})
	if err != nil || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "#7") {
		t.Fatalf("search: %v %+v", err, res)
	}
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "memory_save", Arguments: map[string]any{"text": "remember this", "files": []string{"a.go", "b.go"}}})
	if err != nil || saved["text"] != "remember this" || !slices.Equal(saved["files"].([]string), []string{"a.go", "b.go"}) || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "#7") {
		t.Fatalf("save: %v %+v %v", err, res, saved)
	}
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "memory_save", Arguments: map[string]any{"text": "x", "files": `["a.go"]`}})
	if err == nil && !res.IsError {
		t.Fatal("save accepted files as a string")
	}
}

func TestSchemasHaveNoTypeUnions(t *testing.T) {
	ctx := t.Context()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := New(func(string, any, any) error { return nil }, "/repo").Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Properties map[string]map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		for name, prop := range schema.Properties {
			if _, ok := prop["type"].(string); !ok {
				t.Errorf("%s.%s: type %v, want a single type", tool.Name, name, prop["type"])
			}
		}
	}
}

func TestHTTPRequiresToken(t *testing.T) {
	h := HTTPHandler(func(string, any, any) error { return nil }, "secret-token-0123456789abcdef0123456789")
	for _, auth := range []string{"", "Bearer wrong"} {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("auth %q: status %d", auth, rec.Code)
		}
	}
	if CheckLoopback("0.0.0.0:37800") == nil || CheckLoopback("127.0.0.1:37800") != nil || CheckLoopback("[::1]:1") != nil {
		t.Fatal("loopback check")
	}
}
