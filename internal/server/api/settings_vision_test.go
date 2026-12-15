package api_test

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/providers"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
)

func TestSettingsAPI_SupportsVisionFieldsAndTriStateOverride(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("AdminPass!1234")

	// 1. Presets endpoint must expose supports_vision on recommended models.
	presetResp, presetRaw := env.doJSON(http.MethodGet, "/api/v1/settings/llm-providers/presets", token, nil)
	if presetResp.StatusCode != http.StatusOK {
		t.Fatalf("GET presets failed: %d %s", presetResp.StatusCode, string(presetRaw))
	}
	var catalog providers.PresetsCatalog
	if err := json.Unmarshal(presetRaw, &catalog); err != nil {
		t.Fatalf("unmarshal presets: %v", err)
	}
	if len(catalog.Presets) == 0 {
		t.Fatalf("expected non-empty presets")
	}
	for _, p := range catalog.Presets {
		for _, rm := range p.RecommendedModels {
			if rm.SupportsVision == nil {
				t.Errorf("preset %q model %q missing supports_vision", p.ProviderType, rm.ID)
			}
		}
	}

	// 2. Create a DeepSeek text-only provider without override -> detected=false, override=null, effective=false.
	createResp, createRaw := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers", token, map[string]any{
		"name":          "DeepSeek Main",
		"provider_type": "deepseek",
		"model_id":      "deepseek-chat",
		"api_key":       "sk-ds-test-key-123456",
		"extra_config": map[string]any{
			"max_tokens": 4096,
		},
	})
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create deepseek provider failed: %d %s", createResp.StatusCode, string(createRaw))
	}
	if !strings.Contains(string(createRaw), `"supports_vision_override":null`) {
		t.Fatalf("expected explicit supports_vision_override:null in JSON, got %s", string(createRaw))
	}

	var ds api.LLMProviderResponse
	if err := json.Unmarshal(createRaw, &ds); err != nil {
		t.Fatalf("unmarshal create response: %v", err)
	}
	if ds.SupportsVision || ds.SupportsVisionDetected || ds.SupportsVisionOverride != nil {
		t.Fatalf("unexpected initial deepseek vision flags: effective=%v detected=%v override=%v",
			ds.SupportsVision, ds.SupportsVisionDetected, ds.SupportsVisionOverride)
	}

	// 3. Update via extra_config.supports_vision = true -> effective=true, override=true, detected=false.
	updTrueResp, updTrueRaw := env.doJSON(http.MethodPut, "/api/v1/settings/llm-providers/"+ds.ID, token, map[string]any{
		"extra_config": map[string]any{
			"max_tokens":      4096,
			"supports_vision": true,
		},
	})
	if updTrueResp.StatusCode != http.StatusOK {
		t.Fatalf("update supports_vision=true failed: %d %s", updTrueResp.StatusCode, string(updTrueRaw))
	}
	var dsTrue api.LLMProviderResponse
	if err := json.Unmarshal(updTrueRaw, &dsTrue); err != nil {
		t.Fatalf("unmarshal update true: %v", err)
	}
	if !dsTrue.SupportsVision || dsTrue.SupportsVisionDetected || dsTrue.SupportsVisionOverride == nil || !*dsTrue.SupportsVisionOverride {
		t.Fatalf("unexpected vision flags after override=true: effective=%v detected=%v override=%v",
			dsTrue.SupportsVision, dsTrue.SupportsVisionDetected, dsTrue.SupportsVisionOverride)
	}

	// 4. Reset back to auto (null) via top-level supports_vision_override=null while preserving max_tokens.
	updNullResp, updNullRaw := env.doJSON(http.MethodPut, "/api/v1/settings/llm-providers/"+ds.ID, token, map[string]any{
		"supports_vision_override": nil,
	})
	if updNullResp.StatusCode != http.StatusOK {
		t.Fatalf("update supports_vision_override=null failed: %d %s", updNullResp.StatusCode, string(updNullRaw))
	}
	var dsAuto api.LLMProviderResponse
	if err := json.Unmarshal(updNullRaw, &dsAuto); err != nil {
		t.Fatalf("unmarshal update null: %v", err)
	}
	if dsAuto.SupportsVision || dsAuto.SupportsVisionOverride != nil || dsAuto.ExtraConfig.MaxTokens != 4096 {
		t.Fatalf("expected auto reset preserving max_tokens=4096, got %+v", dsAuto)
	}

	// 5. Create vision model (gpt-4o) with manual override false -> detected=true, override=false, effective=false.
	gptResp, gptRaw := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers", token, map[string]any{
		"name":          "OpenAI GPT-4o Disabled Vision",
		"provider_type": "openai",
		"model_id":      "gpt-4o",
		"api_key":       "sk-oai-test-key-123456",
		"extra_config": map[string]any{
			"supports_vision": false,
		},
	})
	if gptResp.StatusCode != http.StatusCreated {
		t.Fatalf("create gpt-4o failed: %d %s", gptResp.StatusCode, string(gptRaw))
	}
	var gpt api.LLMProviderResponse
	if err := json.Unmarshal(gptRaw, &gpt); err != nil {
		t.Fatalf("unmarshal gpt-4o: %v", err)
	}
	if gpt.SupportsVision || !gpt.SupportsVisionDetected || gpt.SupportsVisionOverride == nil || *gpt.SupportsVisionOverride {
		t.Fatalf("expected gpt-4o override=false -> effective=false detected=true override=false, got %+v", gpt)
	}

	// 6. Verify list endpoint reflects persisted vision flags accurately.
	listResp, listRaw := env.doJSON(http.MethodGet, "/api/v1/settings/llm-providers", token, nil)
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("list providers failed: %d %s", listResp.StatusCode, string(listRaw))
	}
	var listed struct {
		Providers []api.LLMProviderResponse `json:"providers"`
	}
	if err := json.Unmarshal(listRaw, &listed); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if len(listed.Providers) < 2 {
		t.Fatalf("expected at least 2 providers, got %d", len(listed.Providers))
	}

	// 7. Verify upload endpoint respects ResolveSupportsVision gate.
	sessResp, sessRaw := env.doJSON(http.MethodPost, "/api/v1/sessions", token, map[string]any{
		"title":           "Vision Gate Check",
		"llm_provider_id": ds.ID,
	})
	if sessResp.StatusCode != http.StatusCreated {
		t.Fatalf("create session failed: %d %s", sessResp.StatusCode, string(sessRaw))
	}
	var createdSess struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(sessRaw, &createdSess); err != nil {
		t.Fatalf("unmarshal session: %v", err)
	}

	tinyPNG := makeTinyTestPNG(t)
	// Text-only deepseek-chat -> 400 vision_not_supported.
	upRec := uploadTinyPNG(t, env.srv.Handler(), token, createdSess.ID, tinyPNG)
	if upRec.Code != http.StatusBadRequest || !strings.Contains(upRec.Body.String(), "vision_not_supported") {
		t.Fatalf("expected 400 vision_not_supported, got %d %s", upRec.Code, upRec.Body.String())
	}

	// Override deepseek-chat supports_vision=true -> 201 Created.
	updOnResp, _ := env.doJSON(http.MethodPut, "/api/v1/settings/llm-providers/"+ds.ID, token, map[string]any{
		"supports_vision_override": true,
	})
	if updOnResp.StatusCode != http.StatusOK {
		t.Fatalf("enable vision override failed: %d", updOnResp.StatusCode)
	}
	upRecOK := uploadTinyPNG(t, env.srv.Handler(), token, createdSess.ID, tinyPNG)
	if upRecOK.Code != http.StatusCreated {
		t.Fatalf("expected 201 after enabling supports_vision override, got %d %s", upRecOK.Code, upRecOK.Body.String())
	}
}

func makeTinyTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{R: 10, G: 200, B: 100, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func uploadTinyPNG(t *testing.T, handler http.Handler, token, sessionID string, payload []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Disposition", `form-data; name="file"; filename="test.png"`)
	hdr.Set("Content-Type", "image/png")
	pw, err := mw.CreatePart(hdr)
	if err != nil {
		t.Fatalf("create multipart part: %v", err)
	}
	if _, err := pw.Write(payload); err != nil {
		t.Fatalf("write multipart payload: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/"+sessionID+"/attachments", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}
