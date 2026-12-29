package mcp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/execbus"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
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
			name: "full L2 token without skills:read or triage:delegate hides skill and delegate/cancel triage tools",
			tok: &store.ServiceToken{
				MaxRiskLevel:     store.RiskLevelL2,
				CapabilitiesJSON: `["history:search","nodes:read","exec:propose","audit:read"]`,
			},
			want: []string{
				ToolNameCancelExec,
				ToolNameExecMutate,
				ToolNameExecReadonly,
				ToolNameGetExecStatus,
				ToolNameGetTriageStatus,
				ToolNameListCronJobs,
				ToolNameListCronRuns,
				ToolNameListNodes,
				ToolNameSearchHistory,
			},
		},
		{
			name: "full L2 token with skills:read, triage:delegate, and cron:read exposes all 13 tools in ASCII order",
			tok: &store.ServiceToken{
				MaxRiskLevel:     store.RiskLevelL2,
				CapabilitiesJSON: `["history:search","nodes:read","exec:propose","audit:read","skills:read","triage:delegate","cron:read"]`,
			},
			want: []string{
				ToolNameCancelExec,
				ToolNameCancelTriage,
				ToolNameDelegateTriage,
				ToolNameExecMutate,
				ToolNameExecReadonly,
				ToolNameGetExecStatus,
				ToolNameGetSkill,
				ToolNameGetTriageStatus,
				ToolNameListCronJobs,
				ToolNameListCronRuns,
				ToolNameListNodes,
				ToolNameListSkills,
				ToolNameSearchHistory,
			},
		},
		{
			name: "cron:read only exposes apis_list_cron_jobs and apis_list_cron_runs",
			tok: &store.ServiceToken{
				MaxRiskLevel:     store.RiskLevelL1,
				CapabilitiesJSON: `["cron:read"]`,
			},
			want: []string{
				ToolNameListCronJobs,
				ToolNameListCronRuns,
			},
		},
		{
			name: "triage:delegate only exposes all 3 triage tools",
			tok: &store.ServiceToken{
				MaxRiskLevel:     store.RiskLevelL1,
				CapabilitiesJSON: `["triage:delegate"]`,
			},
			want: []string{
				ToolNameCancelTriage,
				ToolNameDelegateTriage,
				ToolNameGetTriageStatus,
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
				ToolNameGetTriageStatus,
				ToolNameListCronJobs,
				ToolNameListCronRuns,
				ToolNameListNodes,
				ToolNameSearchHistory,
			},
		},
		{
			name: "audit:read only exposes get_exec_status, get_triage_status, and cron read tools",
			tok: &store.ServiceToken{
				MaxRiskLevel:     store.RiskLevelL2,
				CapabilitiesJSON: `["audit:read"]`,
			},
			want: []string{
				ToolNameGetExecStatus,
				ToolNameGetTriageStatus,
				ToolNameListCronJobs,
				ToolNameListCronRuns,
			},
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

func TestMCPTriageToolsCapabilityFirstAndOwnership(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	// Seed token A and a triage run owned by token A.
	if err := st.ServiceTokens().Create(ctx, &store.ServiceToken{
		ID:               "st_owner_a",
		Name:             "owner-a",
		ActorLabel:       "dsh:a",
		TokenHash:        store.HashServiceToken("apis_st_owner_a_secret"),
		TokenPrefix:      "apis_st_owner_",
		NodeScopeJSON:    `["node_1"]`,
		MaxRiskLevel:     store.RiskLevelL1,
		L2ApprovalPolicy: store.L2ApprovalPolicyAPISOOB,
		CapabilitiesJSON: `["triage:delegate"]`,
		ExpiresAt:        stNowPlusHour(),
		CreatedBy:        "admin",
	}); err != nil {
		t.Fatalf("create token A: %v", err)
	}
	ownerA := "st_owner_a"
	if err := st.Triage().CreateRun(ctx, &store.TriageRun{
		ID:                   "trg_owned_by_a",
		OriginKind:           store.TriageOriginExternalMCP,
		ServiceTokenID:       &ownerA,
		ActorLabel:           "dsh:a",
		NodeIDsJSON:          `["node_1"]`,
		SkillSlugsJSON:       `[]`,
		Objective:            "check cpu",
		Status:               store.TriageRunStatusCompleted,
		StepsUsed:            2,
		MaxSteps:             8,
		SummaryMarkdown:      "cpu ok",
		SuggestedActionsJSON: `[]`,
	}); err != nil {
		t.Fatalf("create triage run: %v", err)
	}

	svc, err := NewService(ServiceConfig{
		Store: st,
		ApprovalBaseURL: func(context.Context) string {
			return "https://apis.internal.example/"
		},
	})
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

	// 1. Capability check MUST happen before JSON argument decoding (even malformed non-object/unknown-field args).
	activeTok = &store.ServiceToken{
		ID:               "st_no_triage",
		MaxRiskLevel:     store.RiskLevelL2,
		CapabilitiesJSON: `["nodes:read","exec:propose"]`,
	}
	for _, reqBody := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"apis_delegate_triage","arguments":["malformed_array"]}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"apis_delegate_triage","arguments":{"unknown_field":123}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"apis_get_triage_status","arguments":"not-an-object"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"apis_cancel_triage","arguments":{"bad":true}}}`,
	} {
		resp := call(reqBody)
		if resp.Error != nil {
			t.Fatalf("expected CAPABILITY_FORBIDDEN tool result (not rpc error), got %+v for %s", resp.Error, reqBody)
		}
		rawRes, _ := json.Marshal(resp.Result)
		var cr CallToolResult
		if err := json.Unmarshal(rawRes, &cr); err != nil || !cr.IsError {
			t.Fatalf("expected IsError=true, got %+v", cr)
		}
		rawErr, _ := json.Marshal(cr.StructuredContent)
		var payload ToolErrorPayload
		_ = json.Unmarshal(rawErr, &payload)
		if payload.ErrorCode != CodeCapabilityForbidden {
			t.Fatalf("error_code = %q, want %q for %s", payload.ErrorCode, CodeCapabilityForbidden, reqBody)
		}
	}

	// 2. Token B with triage:delegate querying or canceling Token A's run gets identical TRIAGE_NOT_FOUND as missing ID.
	activeTok = &store.ServiceToken{
		ID:               "st_owner_b",
		MaxRiskLevel:     store.RiskLevelL1,
		CapabilitiesJSON: `["triage:delegate"]`,
	}
	crossGet := call(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"apis_get_triage_status","arguments":{"triage_id":"trg_owned_by_a"}}}`)
	missingGet := call(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"apis_get_triage_status","arguments":{"triage_id":"trg_does_not_exist"}}}`)
	rawCross, _ := json.Marshal(crossGet.Result)
	rawMissing, _ := json.Marshal(missingGet.Result)
	if !bytes.Equal(rawCross, rawMissing) {
		t.Fatalf("cross-token vs missing get responses differ:\ncross  =%s\nmissing=%s", rawCross, rawMissing)
	}
	var crNotFound CallToolResult
	_ = json.Unmarshal(rawCross, &crNotFound)
	rawNF, _ := json.Marshal(crNotFound.StructuredContent)
	var nfPayload ToolErrorPayload
	_ = json.Unmarshal(rawNF, &nfPayload)
	if !crNotFound.IsError || nfPayload.ErrorCode != CodeTriageNotFound {
		t.Fatalf("expected TRIAGE_NOT_FOUND, got %+v", nfPayload)
	}

	// 3. Token A (or audit:read owned by A) gets its run + trusted triage_url.
	activeTok = &store.ServiceToken{
		ID:               "st_owner_a",
		MaxRiskLevel:     store.RiskLevelL1,
		CapabilitiesJSON: `["audit:read"]`,
	}
	okGet := call(`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"apis_get_triage_status","arguments":{"triage_id":"trg_owned_by_a"}}}`)
	rawOK, _ := json.Marshal(okGet.Result)
	var okCR CallToolResult
	if err := json.Unmarshal(rawOK, &okCR); err != nil || okCR.IsError {
		t.Fatalf("expected success for owner A with audit:read, got %+v", okCR)
	}
	rawDTO, _ := json.Marshal(okCR.StructuredContent)
	var dto TriageRunResultDTO
	if err := json.Unmarshal(rawDTO, &dto); err != nil {
		t.Fatalf("decode TriageRunResultDTO: %v", err)
	}
	wantURL := "https://apis.internal.example/audit?tab=triage&run=trg_owned_by_a"
	if dto.TriageURL != wantURL {
		t.Fatalf("triage_url = %q, want %q", dto.TriageURL, wantURL)
	}
}

func TestMCPCronToolsCapabilityPrecheckAndScopeFiltering(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC()
	nextRun := now.Add(time.Hour)
	for _, job := range []*store.CronTriageJob{
		{
			ID:                "crn_in_scope",
			Name:              "In Scope Job",
			CronExpr:          "0 * * * *",
			Timezone:          "Asia/Shanghai",
			NodeIDsJSON:       `["node_a"]`,
			SkillSlugsJSON:    `[]`,
			Objective:         "Check node_a disk",
			MaxSteps:          6,
			TimeoutSec:        120,
			NotifyMinSeverity: store.CronNotifyMinWarning,
			Enabled:           true,
			LastRunStatus:     "completed",
			LastSeverity:      "warning",
			NextRunAt:         &nextRun,
			CreatedAt:         now,
			UpdatedAt:         now,
		},
		{
			ID:                "crn_partial_cross_scope",
			Name:              "Mixed Scope Job",
			CronExpr:          "0 * * * *",
			Timezone:          "Asia/Shanghai",
			NodeIDsJSON:       `["node_a","node_b"]`,
			SkillSlugsJSON:    `[]`,
			Objective:         "Check node_a and node_b",
			MaxSteps:          6,
			TimeoutSec:        120,
			NotifyMinSeverity: store.CronNotifyMinWarning,
			Enabled:           true,
			NextRunAt:         &nextRun,
			CreatedAt:         now,
			UpdatedAt:         now,
		},
		{
			ID:                "crn_disabled_in_scope",
			Name:              "Disabled In Scope",
			CronExpr:          "0 * * * *",
			Timezone:          "Asia/Shanghai",
			NodeIDsJSON:       `["node_a"]`,
			SkillSlugsJSON:    `[]`,
			Objective:         "Disabled check",
			MaxSteps:          6,
			TimeoutSec:        120,
			NotifyMinSeverity: store.CronNotifyMinWarning,
			Enabled:           false,
			CreatedAt:         now,
			UpdatedAt:         now,
		},
	} {
		if err := st.CronJobs().Create(ctx, job); err != nil {
			t.Fatalf("create cron job %s: %v", job.ID, err)
		}
	}

	finishedAt := now
	for _, run := range []*store.TriageRun{
		{
			ID:                   "trg_cron_in_scope",
			OriginKind:           store.TriageOriginCron,
			ActorLabel:           "cron:In Scope Job",
			CronJobID:            "crn_in_scope",
			Severity:             store.TriageSeverityWarning,
			NodeIDsJSON:          `["node_a"]`,
			SkillSlugsJSON:       `[]`,
			Objective:            "Check node_a disk",
			Status:               store.TriageRunStatusCompleted,
			MaxSteps:             6,
			SummaryMarkdown:      "Disk at 85% on node_a",
			SuggestedActionsJSON: `[]`,
			StartedAt:            now,
			FinishedAt:           &finishedAt,
			CreatedAt:            now,
		},
		{
			ID:                   "trg_cron_cross_scope",
			OriginKind:           store.TriageOriginCron,
			ActorLabel:           "cron:Mixed Scope Job",
			CronJobID:            "crn_partial_cross_scope",
			Severity:             store.TriageSeverityCritical,
			NodeIDsJSON:          `["node_a","node_b"]`,
			SkillSlugsJSON:       `[]`,
			Objective:            "Check node_a and node_b",
			Status:               store.TriageRunStatusCompleted,
			MaxSteps:             6,
			SummaryMarkdown:      "Secret node_b detail",
			SuggestedActionsJSON: `[]`,
			StartedAt:            now,
			FinishedAt:           &finishedAt,
			CreatedAt:            now,
		},
	} {
		if err := st.Triage().CreateRun(ctx, run); err != nil {
			t.Fatalf("create cron triage run %s: %v", run.ID, err)
		}
	}

	svc, err := NewService(ServiceConfig{
		Store: st,
		ApprovalBaseURL: func(context.Context) string {
			return "https://apis.internal.example"
		},
	})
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

	// 1. Missing cron:read and audit:read MUST return CAPABILITY_FORBIDDEN BEFORE JSON decoding even on malformed args.
	activeTok = &store.ServiceToken{
		ID:               "st_no_cron",
		NodeScopeJSON:    `["node_a"]`,
		MaxRiskLevel:     store.RiskLevelL1,
		CapabilitiesJSON: `["nodes:read","exec:propose"]`,
	}
	for _, reqBody := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"apis_list_cron_jobs","arguments":["malformed"]}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"apis_list_cron_jobs","arguments":{"unknown":1}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"apis_list_cron_runs","arguments":"not-an-object"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"apis_list_cron_runs","arguments":{"limit":"bad"}}}`,
	} {
		resp := call(reqBody)
		if resp.Error != nil {
			t.Fatalf("expected tool CAPABILITY_FORBIDDEN (not rpc error), got %+v for %s", resp.Error, reqBody)
		}
		rawRes, _ := json.Marshal(resp.Result)
		var cr CallToolResult
		if err := json.Unmarshal(rawRes, &cr); err != nil || !cr.IsError {
			t.Fatalf("expected IsError=true, got %+v", cr)
		}
		rawErr, _ := json.Marshal(cr.StructuredContent)
		var payload ToolErrorPayload
		_ = json.Unmarshal(rawErr, &payload)
		if payload.ErrorCode != CodeCapabilityForbidden {
			t.Fatalf("error_code = %q, want %q for %s", payload.ErrorCode, CodeCapabilityForbidden, reqBody)
		}
	}

	// 2. Token with cron:read and scope [node_a] sees ONLY strict subset jobs & runs;
	// cross-scope cron_job_id returns empty list (anti-enumeration).
	activeTok = &store.ServiceToken{
		ID:               "st_cron_node_a",
		NodeScopeJSON:    `["node_a"]`,
		MaxRiskLevel:     store.RiskLevelL1,
		CapabilitiesJSON: `["cron:read"]`,
	}

	jobsResp := call(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"apis_list_cron_jobs","arguments":{"enabled_only":true}}}`)
	rawJobs, _ := json.Marshal(jobsResp.Result)
	var jobsCR CallToolResult
	if err := json.Unmarshal(rawJobs, &jobsCR); err != nil || jobsCR.IsError {
		t.Fatalf("list cron jobs failed: %+v", jobsCR)
	}
	rawJobsData, _ := json.Marshal(jobsCR.StructuredContent)
	var jobsOut ListCronJobsResult
	if err := json.Unmarshal(rawJobsData, &jobsOut); err != nil {
		t.Fatalf("decode ListCronJobsResult: %v", err)
	}
	if len(jobsOut.Jobs) != 1 || jobsOut.Jobs[0].ID != "crn_in_scope" {
		t.Fatalf("expected only crn_in_scope, got %+v", jobsOut.Jobs)
	}

	runsResp := call(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"apis_list_cron_runs","arguments":{}}}`)
	rawRuns, _ := json.Marshal(runsResp.Result)
	var runsCR CallToolResult
	if err := json.Unmarshal(rawRuns, &runsCR); err != nil || runsCR.IsError {
		t.Fatalf("list cron runs failed: %+v", runsCR)
	}
	rawRunsData, _ := json.Marshal(runsCR.StructuredContent)
	var runsOut ListCronRunsResult
	if err := json.Unmarshal(rawRunsData, &runsOut); err != nil {
		t.Fatalf("decode ListCronRunsResult: %v", err)
	}
	if len(runsOut.Runs) != 1 || runsOut.Runs[0].TriageID != "trg_cron_in_scope" {
		t.Fatalf("expected only trg_cron_in_scope, got %+v", runsOut.Runs)
	}
	if runsOut.Runs[0].TriageURL != "https://apis.internal.example/audit?tab=triage&run=trg_cron_in_scope" {
		t.Fatalf("unexpected triage_url: %q", runsOut.Runs[0].TriageURL)
	}

	// Out-of-scope cron_job_id returns empty list identically to non-existent ID.
	crossResp := call(`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"apis_list_cron_runs","arguments":{"cron_job_id":"crn_partial_cross_scope"}}}`)
	missingResp := call(`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"apis_list_cron_runs","arguments":{"cron_job_id":"crn_nonexistent"}}}`)
	rawCross, _ := json.Marshal(crossResp.Result)
	rawMissing, _ := json.Marshal(missingResp.Result)
	if !bytes.Equal(rawCross, rawMissing) {
		t.Fatalf("cross-scope vs missing cron_job_id responses differ:\ncross  =%s\nmissing=%s", rawCross, rawMissing)
	}
}

func stNowPlusHour() time.Time {
	return time.Now().UTC().Add(time.Hour)
}

type captureMCPToolSink struct {
	mu     sync.Mutex
	events []store.ToolUsageEvent
}

func (c *captureMCPToolSink) Record(ev store.ToolUsageEvent) {
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
}

func (c *captureMCPToolSink) Snapshot() []store.ToolUsageEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]store.ToolUsageEvent, len(c.events))
	copy(out, c.events)
	return out
}

type stubMCPTask struct {
	ch chan hub.TaskResult
}

func (s *stubMCPTask) Done() <-chan hub.TaskResult { return s.ch }
func (s *stubMCPTask) Wait(ctx context.Context) (hub.TaskResult, error) {
	select {
	case res := <-s.ch:
		return res, nil
	case <-ctx.Done():
		return hub.TaskResult{}, ctx.Err()
	}
}

type stubMCPDispatcher struct{}

func (d *stubMCPDispatcher) DispatchCommand(
	ctx context.Context,
	nodeID string,
	req protocol.ExecReqPayload,
	handler hub.TaskHandler,
) (execbus.DispatchedTask, error) {
	ch := make(chan hub.TaskResult, 1)
	ch <- hub.TaskResult{
		TaskID:     req.TaskID,
		NodeID:     nodeID,
		ExitCode:   0,
		Status:     string(protocol.ExecStatusCompleted),
		DurationMS: 18,
	}
	close(ch)
	return &stubMCPTask{ch: ch}, nil
}

func (d *stubMCPDispatcher) CancelCommand(ctx context.Context, nodeID, taskID string) error {
	return nil
}

func TestMCPService_ToolUsageAndNoDoubleCountForExec(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "mcp_usage.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	if err := st.Nodes().Create(ctx, &store.Node{
		ID:         "node_mcp_1",
		Name:       "mcp-node-1",
		SecretHash: "hash_mcp_1",
		Status:     store.NodeStatusOnline,
		CreatedAt:  now,
	}); err != nil {
		t.Fatalf("create node: %v", err)
	}

	tok := &store.ServiceToken{
		ID:               "st_mcp_usage",
		Name:             "mcp-usage-token",
		ActorLabel:       "agent-mcp",
		TokenHash:        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		TokenPrefix:      "apis_st_mcpuse",
		NodeScopeJSON:    `["node_mcp_1"]`,
		MaxRiskLevel:     store.RiskLevelL2,
		L2ApprovalPolicy: store.L2ApprovalPolicyClientDelegated,
		CapabilitiesJSON: `["nodes:read","exec:propose","audit:read","skills:read"]`,
		ExpiresAt:        now.Add(24 * time.Hour),
		CreatedBy:        "admin",
		CreatedAt:        now,
	}
	if err := st.ServiceTokens().Create(ctx, tok); err != nil {
		t.Fatalf("create service token: %v", err)
	}

	sink := &captureMCPToolSink{}
	bus, err := execbus.New(execbus.Config{
		Store:         st,
		Dispatcher:    &stubMCPDispatcher{},
		Guard:         guard.NewDefault(),
		ToolUsageSink: sink,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("execbus.New: %v", err)
	}
	defer func() { _ = bus.Close() }()

	// Intentionally omit ToolUsageSink in ServiceConfig to also verify automatic
	// inheritance from ExecBus.ToolUsageSink().
	svc, err := NewService(ServiceConfig{
		Store:   st,
		ExecBus: bus,
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// 1. Read-only MCP tool -> emits 1 ToolCategoryMCP event with origin=mcp.
	if _, err := svc.ListNodes(ctx, tok, "all"); err != nil {
		t.Fatalf("ListNodes: %v", err)
	}
	// 2. Failing MCP tool (missing skill) -> emits 1 ToolCategoryMCP error event with whitelisted error_code=not_found.
	if _, err := svc.GetSkill(ctx, tok, "nonexistent-skill"); err == nil {
		t.Fatal("expected error for missing skill")
	}

	// 3. ExecReadonly via MCP -> delegates to execbus; MUST emit EXACTLY 1 ToolCategoryExec event
	//    with origin=mcp and ZERO ToolCategoryMCP events (anti-double-counting redline).
	waitMS := 5000
	execRes, err := svc.ExecReadonly(ctx, tok, store.ExternalOriginMCP, ExecReadonlyInput{
		NodeID:  "node_mcp_1",
		Command: "journalctl -u nginx -n 50",
		Reason:  "check nginx logs",
		WaitMS:  &waitMS,
	})
	if err != nil || execRes.Status != store.ExternalExecStatusCompleted {
		t.Fatalf("ExecReadonly err=%v res=%+v", err, execRes)
	}

	// Wait briefly for execbus async result collector if needed.
	deadline := time.Now().Add(2 * time.Second)
	for len(sink.Snapshot()) < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)

	evs := sink.Snapshot()
	if len(evs) != 3 {
		t.Fatalf("expected exactly 3 events total (ListNodes + GetSkill + 1 execbus event), got %d: %+v", len(evs), evs)
	}

	if evs[0].Origin != store.ToolUsageOriginMCP || evs[0].ToolCategory != store.ToolCategoryMCP || evs[0].ToolName != ToolNameListNodes || evs[0].Status != store.ToolStatusOK {
		t.Fatalf("unexpected ListNodes event: %+v", evs[0])
	}
	if evs[1].Origin != store.ToolUsageOriginMCP || evs[1].ToolCategory != store.ToolCategoryMCP || evs[1].ToolName != ToolNameGetSkill || evs[1].Status != store.ToolStatusError || evs[1].ErrorCode != store.ToolErrorCodeNotFound {
		t.Fatalf("unexpected GetSkill error event: %+v", evs[1])
	}
	if evs[2].Origin != store.ToolUsageOriginMCP || evs[2].ToolCategory != store.ToolCategoryExec || evs[2].ToolName != ToolNameExecReadonly || evs[2].CommandKey != "journalctl" || evs[2].Status != store.ToolStatusOK {
		t.Fatalf("unexpected ExecReadonly execbus event: %+v", evs[2])
	}
}

func TestMCPService_ToolUsage_H01_RejectsUnauthorizedAndOversizedNodeID(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "mcp_h01_poison.db")
	st, err := store.OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC)
	rec := usage.NewToolUsageRecorder(st.ToolUsage(), usage.ToolRecorderConfig{
		QueueCapacity: 64,
		MaxBatchSize:  8,
		FlushInterval: 10 * time.Millisecond,
		WriteTimeout:  5 * time.Second,
		RetentionDays: 0,
		Now:           func() time.Time { return now },
	})

	svc, err := NewService(ServiceConfig{
		Store:         st,
		ToolUsageSink: rec,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Read-only token lacking both history:search and triage:delegate capabilities.
	roTok := &store.ServiceToken{
		ID:               "st_h01_ro",
		Name:             "ro-token",
		ActorLabel:       "ro-agent",
		NodeScopeJSON:    `["node_legit_1"]`,
		MaxRiskLevel:     store.RiskLevelL1,
		CapabilitiesJSON: `["nodes:read"]`,
		ExpiresAt:        now.Add(time.Hour),
	}

	h, err := NewHandler(svc, func(context.Context) (*store.ServiceToken, bool) {
		return roTok, true
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	oversizedNodeID := strings.Repeat("X", 100_000)

	// 1. Direct / REST service calls with 100,000-byte node_id must return 403 CAPABILITY_FORBIDDEN.
	_, err = svc.SearchHistory(ctx, roTok, SearchHistoryInput{
		Query:  "nginx",
		NodeID: oversizedNodeID,
	})
	var se *ServiceError
	if !errors.As(err, &se) || se.HTTPStatus != http.StatusForbidden || se.Code != CodeCapabilityForbidden {
		t.Fatalf("SearchHistory unauthorized expected 403/%s, got %v", CodeCapabilityForbidden, err)
	}

	_, err = svc.DelegateTriage(ctx, roTok, store.TriageOriginExternalREST, DelegateTriageInput{
		NodeIDs:   []string{oversizedNodeID},
		Objective: "check disk",
	})
	se = nil
	if !errors.As(err, &se) || se.HTTPStatus != http.StatusForbidden || se.Code != CodeCapabilityForbidden {
		t.Fatalf("DelegateTriage REST unauthorized expected 403/%s, got %v", CodeCapabilityForbidden, err)
	}

	_, err = svc.DelegateTriage(ctx, roTok, store.TriageOriginExternalMCP, DelegateTriageInput{
		NodeIDs:   []string{oversizedNodeID},
		Objective: "check cpu",
	})
	se = nil
	if !errors.As(err, &se) || se.HTTPStatus != http.StatusForbidden || se.Code != CodeCapabilityForbidden {
		t.Fatalf("DelegateTriage MCP unauthorized expected 403/%s, got %v", CodeCapabilityForbidden, err)
	}

	// 2. MCP JSON-RPC tools/call path with 100,000-byte node_id must also return CAPABILITY_FORBIDDEN.
	callMCP := func(toolName string, args map[string]any) {
		t.Helper()
		payload, mErr := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      toolName,
				"arguments": args,
			},
		})
		if mErr != nil {
			t.Fatalf("marshal mcp request: %v", mErr)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("MCP %s HTTP status = %d, want 200 (body=%s)", toolName, w.Code, w.Body.String())
		}
		var resp JSONRPCResponse
		if uErr := json.Unmarshal(w.Body.Bytes(), &resp); uErr != nil {
			t.Fatalf("unmarshal jsonrpc: %v", uErr)
		}
		if resp.Error != nil {
			t.Fatalf("MCP %s unexpected rpc error: %+v", toolName, resp.Error)
		}
		rawRes, _ := json.Marshal(resp.Result)
		var cr CallToolResult
		if uErr := json.Unmarshal(rawRes, &cr); uErr != nil || !cr.IsError {
			t.Fatalf("MCP %s expected IsError=true, got %+v", toolName, cr)
		}
		rawErr, _ := json.Marshal(cr.StructuredContent)
		var errPayload ToolErrorPayload
		_ = json.Unmarshal(rawErr, &errPayload)
		if errPayload.ErrorCode != CodeCapabilityForbidden {
			t.Fatalf("MCP %s error_code = %q, want %q", toolName, errPayload.ErrorCode, CodeCapabilityForbidden)
		}
	}

	callMCP(ToolNameSearchHistory, map[string]any{
		"query":   "error",
		"node_id": oversizedNodeID,
	})
	callMCP(ToolNameDelegateTriage, map[string]any{
		"node_ids":  []string{oversizedNodeID},
		"objective": "check memory",
	})

	// 3. Even with history:search capability, an out-of-scope or oversized node_id must NOT be written.
	searchTok := &store.ServiceToken{
		ID:               "st_h01_search",
		Name:             "search-token",
		ActorLabel:       "search-agent",
		NodeScopeJSON:    `["node_legit_1"]`,
		MaxRiskLevel:     store.RiskLevelL1,
		CapabilitiesJSON: `["history:search"]`,
		ExpiresAt:        now.Add(time.Hour),
	}
	_, err = svc.SearchHistory(ctx, searchTok, SearchHistoryInput{
		Query:  "nginx",
		NodeID: oversizedNodeID,
	})
	se = nil
	if !errors.As(err, &se) || se.HTTPStatus != http.StatusForbidden || se.Code != CodeScopeForbidden {
		t.Fatalf("SearchHistory out-of-scope expected 403/%s, got %v", CodeScopeForbidden, err)
	}

	shutCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := rec.Shutdown(shutCtx); err != nil {
		t.Fatalf("recorder Shutdown: %v", err)
	}

	// 4. Verify persisted tool_usage_events and tool_usage_daily have ZERO oversized/dirty node_id rows.
	topNodes, err := st.ToolUsage().GetToolTopNodes(ctx, store.ToolUsageFilter{
		FromDay: "2026-12-29",
		ToDay:   "2026-12-29",
	}, 20)
	if err != nil {
		t.Fatalf("GetToolTopNodes: %v", err)
	}
	if len(topNodes) != 0 {
		t.Fatalf("H-01 VIOLATION: GetToolTopNodes returned dirty nodes: %+v", topNodes)
	}

	rawDB, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatalf("open raw sqlite db: %v", err)
	}
	defer func() { _ = rawDB.Close() }()

	var dirtyEvents, dirtyDaily, totalEvents int
	if err := rawDB.QueryRowContext(ctx, `SELECT COUNT(1) FROM tool_usage_events`).Scan(&totalEvents); err != nil {
		t.Fatalf("count tool_usage_events: %v", err)
	}
	if totalEvents == 0 {
		t.Fatal("expected rejected MCP telemetry events to be recorded with empty node_id")
	}
	if err := rawDB.QueryRowContext(ctx, `SELECT COUNT(1) FROM tool_usage_events WHERE node_id != '' OR length(node_id) > 128`).Scan(&dirtyEvents); err != nil {
		t.Fatalf("query dirty tool_usage_events: %v", err)
	}
	if err := rawDB.QueryRowContext(ctx, `SELECT COUNT(1) FROM tool_usage_daily WHERE node_id != '' OR length(node_id) > 128`).Scan(&dirtyDaily); err != nil {
		t.Fatalf("query dirty tool_usage_daily: %v", err)
	}
	if dirtyEvents != 0 || dirtyDaily != 0 {
		t.Fatalf("H-01 VIOLATION: found dirty node_id rows (events=%d, daily=%d)", dirtyEvents, dirtyDaily)
	}
}
