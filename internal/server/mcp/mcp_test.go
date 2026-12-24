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
			name: "full L2 token without skills:read hides skill tools",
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
			name: "full L2 token with skills:read exposes all 8 tools in ASCII order",
			tok: &store.ServiceToken{
				MaxRiskLevel:     store.RiskLevelL2,
				CapabilitiesJSON: `["history:search","nodes:read","exec:propose","audit:read","skills:read"]`,
			},
			want: []string{
				ToolNameCancelExec,
				ToolNameExecMutate,
				ToolNameExecReadonly,
				ToolNameGetExecStatus,
				ToolNameGetSkill,
				ToolNameListNodes,
				ToolNameListSkills,
				ToolNameSearchHistory,
			},
		},
		{
			name: "skills:read only exposes apis_get_skill and apis_list_skills",
			tok: &store.ServiceToken{
				MaxRiskLevel:     store.RiskLevelL1,
				CapabilitiesJSON: `["skills:read"]`,
			},
			want: []string{
				ToolNameGetSkill,
				ToolNameListSkills,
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

func TestMCPSkillsToolsVisibilityAndEnforcement(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	// Enable one builtin skill; leave the remaining 4 disabled.
	enabledBuiltin, err := st.Skills().GetBySlug(ctx, "linux-high-load-oom")
	if err != nil {
		t.Fatalf("GetBySlug builtin: %v", err)
	}
	if err := st.Skills().SetEnabled(ctx, enabledBuiltin.ID, true, enabledBuiltin.UpdatedAt); err != nil {
		t.Fatalf("SetEnabled builtin: %v", err)
	}

	svc, err := NewService(ServiceConfig{Store: st})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	var activeTok *store.ServiceToken
	h, err := NewHandler(svc, func(context.Context) (*store.ServiceToken, bool) {
		return activeTok, activeTok != nil
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	call := func(body string) JSONRPCResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("HTTP status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var resp JSONRPCResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal jsonrpc: %v", err)
		}
		return resp
	}

	// 1. Token without skills:read cannot call apis_list_skills or apis_get_skill.
	activeTok = &store.ServiceToken{
		ID:               "st_no_skills",
		MaxRiskLevel:     store.RiskLevelL1,
		CapabilitiesJSON: `["nodes:read"]`,
	}
	for _, reqBody := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"apis_list_skills","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"apis_get_skill","arguments":{"slug":"linux-high-load-oom"}}}`,
	} {
		resp := call(reqBody)
		if resp.Error != nil {
			t.Fatalf("expected tool-level error result, got rpc error: %+v", resp.Error)
		}
		rawResult, _ := json.Marshal(resp.Result)
		var callRes CallToolResult
		if err := json.Unmarshal(rawResult, &callRes); err != nil {
			t.Fatalf("decode CallToolResult: %v", err)
		}
		if !callRes.IsError {
			t.Fatalf("expected IsError=true, got %+v", callRes)
		}
		rawErr, _ := json.Marshal(callRes.StructuredContent)
		var payload ToolErrorPayload
		if err := json.Unmarshal(rawErr, &payload); err != nil {
			t.Fatalf("decode ToolErrorPayload: %v", err)
		}
		if payload.ErrorCode != CodeCapabilityForbidden {
			t.Fatalf("error_code = %q, want %q", payload.ErrorCode, CodeCapabilityForbidden)
		}
	}

	// 2. Token with skills:read lists only enabled skills without body_markdown.
	activeTok = &store.ServiceToken{
		ID:               "st_with_skills",
		MaxRiskLevel:     store.RiskLevelL1,
		CapabilitiesJSON: `["skills:read"]`,
	}
	listResp := call(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"apis_list_skills","arguments":{"tag":"oom"}}}`)
	rawList, _ := json.Marshal(listResp.Result)
	if bytes.Contains(rawList, []byte("body_markdown")) {
		t.Fatalf("apis_list_skills leaked body_markdown: %s", string(rawList))
	}
	var listCallRes CallToolResult
	if err := json.Unmarshal(rawList, &listCallRes); err != nil || listCallRes.IsError {
		t.Fatalf("apis_list_skills failed: %+v, err=%v", listCallRes, err)
	}
	rawSC, _ := json.Marshal(listCallRes.StructuredContent)
	var listData ListSkillsResult
	if err := json.Unmarshal(rawSC, &listData); err != nil {
		t.Fatalf("decode ListSkillsResult: %v", err)
	}
	if len(listData.Skills) != 1 || listData.Skills[0].Slug != "linux-high-load-oom" {
		t.Fatalf("listData.Skills = %+v, want only linux-high-load-oom", listData.Skills)
	}

	// 3. Enabled skill returns detail; disabled and non-existent return identical SKILL_NOT_FOUND.
	getEnabledResp := call(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"apis_get_skill","arguments":{"slug":"linux-high-load-oom"}}}`)
	rawGetEnabled, _ := json.Marshal(getEnabledResp.Result)
	var getEnabledRes CallToolResult
	if err := json.Unmarshal(rawGetEnabled, &getEnabledRes); err != nil || getEnabledRes.IsError {
		t.Fatalf("apis_get_skill enabled failed: %+v", getEnabledRes)
	}
	rawDetail, _ := json.Marshal(getEnabledRes.StructuredContent)
	var detail ExternalSkillDetailDTO
	if err := json.Unmarshal(rawDetail, &detail); err != nil {
		t.Fatalf("decode ExternalSkillDetailDTO: %v", err)
	}
	if detail.Slug != "linux-high-load-oom" || detail.BodyMarkdown == "" || detail.ContentSHA256 == "" {
		t.Fatalf("unexpected detail: %+v", detail)
	}

	disabledResp := call(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"apis_get_skill","arguments":{"slug":"docker-container-triage"}}}`)
	missingResp := call(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"apis_get_skill","arguments":{"slug":"non-existent-skill"}}}`)
	rawDisabled, _ := json.Marshal(disabledResp.Result)
	rawMissing, _ := json.Marshal(missingResp.Result)
	if !bytes.Equal(rawDisabled, rawMissing) {
		t.Fatalf("disabled vs non-existent responses differ (enumeration risk):\ndisabled=%s\nmissing =%s", rawDisabled, rawMissing)
	}
	var nfRes CallToolResult
	if err := json.Unmarshal(rawDisabled, &nfRes); err != nil || !nfRes.IsError {
		t.Fatalf("expected IsError=true for disabled skill: %+v", nfRes)
	}
	rawNFErr, _ := json.Marshal(nfRes.StructuredContent)
	var nfPayload ToolErrorPayload
	_ = json.Unmarshal(rawNFErr, &nfPayload)
	if nfPayload.ErrorCode != CodeSkillNotFound {
		t.Fatalf("error_code = %q, want %q", nfPayload.ErrorCode, CodeSkillNotFound)
	}
}
