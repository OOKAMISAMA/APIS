package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestVisibleToolsForTokenPruningAndASCIISort(t *testing.T) {
	cases := []struct {
		name string
		tok  *store.ServiceToken
		want []string
	}{
		{
			name: "nil token",
			tok:  nil,
			want: []string{},
		},
		{
			name: "full L2 token",
			tok: &store.ServiceToken{
				MaxRiskLevel:     store.RiskLevelL2,
				CapabilitiesJSON: `["history:search","nodes:read","exec:propose","audit:read"]`,
			},
			want: []string{
				ToolNameCancelExec,
				ToolNameExecMutate,
				ToolNameExecReadonly,
				ToolNameGetExecStatus,
				ToolNameListNodes,
				ToolNameSearchHistory,
			},
		},
		{
			name: "L1 token hides apis_exec_mutate",
			tok: &store.ServiceToken{
				MaxRiskLevel:     store.RiskLevelL1,
				CapabilitiesJSON: `["nodes:read","exec:propose","audit:read","history:search"]`,
			},
			want: []string{
				ToolNameCancelExec,
				ToolNameExecReadonly,
				ToolNameGetExecStatus,
				ToolNameListNodes,
				ToolNameSearchHistory,
			},
		},
		{
			name: "audit:read only exposes get_exec_status",
			tok: &store.ServiceToken{
				MaxRiskLevel:     store.RiskLevelL2,
				CapabilitiesJSON: `["audit:read"]`,
			},
			want: []string{ToolNameGetExecStatus},
		},
		{
			name: "history:search only",
			tok: &store.ServiceToken{
				MaxRiskLevel:     store.RiskLevelL1,
				CapabilitiesJSON: `["history:search"]`,
			},
			want: []string{ToolNameSearchHistory},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tools := VisibleToolsForToken(tc.tok)
			got := make([]string, len(tools))
			for i, def := range tools {
				got[i] = def.Name
			}
			if !sort.StringsAreSorted(got) {
				t.Fatalf("tools not sorted ASCII ascending: %v", got)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("tools = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("tools[%d] = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestSliceOutputUTF8Safe(t *testing.T) {
	input := "你好abc" // "你"=3 bytes, "好"=3 bytes, "abc"=3 bytes (total 9)

	out, eff, total := sliceOutputUTF8Safe(input, 0)
	if out != input || eff != 0 || total != 9 {
		t.Fatalf("offset=0 got (%q, %d, %d)", out, eff, total)
	}

	// Mid-rune byte offset 1 advances to next rune start at byte 3 ("好abc").
	out, eff, total = sliceOutputUTF8Safe(input, 1)
	if out != "好abc" || eff != 3 || total != 9 {
		t.Fatalf("offset=1 got (%q, %d, %d)", out, eff, total)
	}

	// Exact rune boundary at byte 6 ("abc").
	out, eff, total = sliceOutputUTF8Safe(input, 6)
	if out != "abc" || eff != 6 || total != 9 {
		t.Fatalf("offset=6 got (%q, %d, %d)", out, eff, total)
	}

	// Past-end offset returns empty without panic.
	out, eff, total = sliceOutputUTF8Safe(input, 999)
	if out != "" || eff != 999 || total != 9 {
		t.Fatalf("offset=999 got (%q, %d, %d)", out, eff, total)
	}
}

func TestMCPHandlerProtocolEdgeCases(t *testing.T) {
	st, err := store.OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	svc, err := NewService(ServiceConfig{Store: st})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	tok := &store.ServiceToken{
		ID:               "st_unit",
		ActorLabel:       "unit",
		MaxRiskLevel:     store.RiskLevelL1,
		CapabilitiesJSON: `["nodes:read"]`,
	}
	h, err := NewHandler(svc, func(context.Context) (*store.ServiceToken, bool) {
		return tok, true
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	call := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Unknown method -> -32601
	recUnknown := call(`{"jsonrpc":"2.0","id":1,"method":"resources/list"}`)
	var rpcUnknown JSONRPCResponse
	if err := json.Unmarshal(recUnknown.Body.Bytes(), &rpcUnknown); err != nil || rpcUnknown.Error == nil || rpcUnknown.Error.Code != ErrCodeMethodNotFound {
		t.Fatalf("unknown method resp = %s, want -32601", recUnknown.Body.String())
	}

	// Explicit id:null with valid method -> JSON-RPC result (not 202 notification)
	recNullID := call(`{"jsonrpc":"2.0","id":null,"method":"ping"}`)
	if recNullID.Code != http.StatusOK {
		t.Fatalf("explicit null id status = %d, want 200", recNullID.Code)
	}

	// Unknown tool name -> -32602
	recBadTool := call(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"apis_nonexistent","arguments":{}}}`)
	var rpcBadTool JSONRPCResponse
	if err := json.Unmarshal(recBadTool.Body.Bytes(), &rpcBadTool); err != nil || rpcBadTool.Error == nil || rpcBadTool.Error.Code != ErrCodeInvalidParams {
		t.Fatalf("unknown tool resp = %s, want -32602", recBadTool.Body.String())
	}

	// Trailing JSON object -> -32700
	recTrailing := call(`{"jsonrpc":"2.0","id":3,"method":"ping"}{"extra":1}`)
	var rpcTrailing JSONRPCResponse
	if err := json.Unmarshal(recTrailing.Body.Bytes(), &rpcTrailing); err != nil || rpcTrailing.Error == nil || rpcTrailing.Error.Code != ErrCodeParseError {
		t.Fatalf("trailing JSON resp = %s, want -32700", recTrailing.Body.String())
	}
}
