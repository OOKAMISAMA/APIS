import { useCallback, useEffect, useMemo, useState } from "react";
import {
  AlertTriangle,
  CheckCircle2,
  ChevronDown,
  Cloud,
  Eye,
  EyeOff,
  Info,
  Loader2,
  PlugZap,
  RotateCcw,
  Server,
  ShieldCheck,
  SlidersHorizontal,
  Sparkles,
  X,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  api,
  APIError,
  type AuthType,
  type CacheTTLOption,
  type CreateLLMProviderRequest,
  type LLMConnectionTestResult,
  type LLMProviderDTO,
  type ModelSource,
  type PromptCacheKeyMode,
  type ProviderCatalogDTO,
  type ProviderExtraConfig,
  type ProviderType,
  type ReasoningSummaryLevel,
  type RecommendedModelDTO,
  type ThinkingLevel,
  type UpdateLLMProviderRequest,
  type WireAPI,
} from "@/lib/api";
import { cn } from "@/lib/utils";
import { CodexOAuthCard, type CodexOAuthState } from "./CodexOAuthCard";
import { ModelCombobox } from "./ModelCombobox";
import {
  FALLBACK_PRESET_CATALOG,
  findPreset,
  isOllamaCloudUrl,
  isPlaintextHttpUrl,
  OLLAMA_CLOUD_BASE_URL,
  OLLAMA_SELF_HOSTED_BASE_URL,
  PROVIDER_BADGE_META,
  PROVIDER_ORDER,
  REASONING_SUMMARY_OPTIONS,
  resolveEffectiveVisionStatus,
  resolveOpenCodeGoRule,
  serializeVisionOverrideForProviderPayload,
  THINKING_LEVEL_OPTIONS,
  VISION_OVERRIDE_OPTIONS,
  visionOverrideToMode,
  WIRE_API_META,
  type VisionOverrideMode,
} from "./providerMeta";
import {
  fetchLLMProviderModels,
  getLLMProviderPresets,
  isValidHttpUrl,
  testLLMProviderConfig,
} from "./settingsApi";
import { evaluateCrossOriginCredentialGuard } from "./providerOriginGuard";

interface LLMProviderModalProps {
  open: boolean;
  editingProvider: LLMProviderDTO | null;
  onClose: () => void;
  onSaved: (saved: LLMProviderDTO) => void;
  /** Called when an in-place OAuth bind/revoke mutates a persisted provider immediately. */
  onOAuthChanged?: () => void;
}

interface FormErrors {
  name?: string;
  base_url?: string;
  model_id?: string;
  temperature?: string;
  max_tool_steps?: string;
  max_tokens?: string;
  thinking_budget?: string;
  num_ctx?: string;
  context_window?: string;
  session_affinity_header?: string;
}

const RESERVED_AFFINITY_HEADERS = new Set([
  "authorization",
  "x-api-key",
  "host",
  "content-type",
  "content-length",
  "connection",
  "cookie",
  "transfer-encoding",
  "chatgpt-account-id",
]);

function isValidHeaderName(name: string): boolean {
  return /^[!#$%&'*+\-.^_`|~0-9A-Za-z]+$/.test(name);
}

const EMPTY_OAUTH_STATE: CodexOAuthState = {
  connected: false,
  accountMasked: "",
  expiresAt: null,
  status: "disconnected",
  pendingOAuthId: null,
  isPersisted: false,
};

function parseOptionalNonNegInt(
  raw: string
): { valid: boolean; value?: number } {
  const trimmed = raw.trim();
  if (!trimmed) return { valid: true, value: undefined };
  const n = Number(trimmed);
  if (!Number.isInteger(n) || n < 0) {
    return { valid: false };
  }
  return { valid: true, value: n };
}

export function LLMProviderModal({
  open,
  editingProvider,
  onClose,
  onSaved,
  onOAuthChanged,
}: LLMProviderModalProps) {
  const isEditing = Boolean(editingProvider);

  const [catalog, setCatalog] = useState<ProviderCatalogDTO>(
    FALLBACK_PRESET_CATALOG
  );
  const [catalogLoaded, setCatalogLoaded] = useState(false);

  // Core provider spec fields
  const [providerType, setProviderType] = useState<ProviderType>("openai");
  const [wireApi, setWireApi] = useState<WireAPI>("openai_chat");
  const [authType, setAuthType] = useState<AuthType>("api_key");
  const [name, setName] = useState("");
  const [baseUrl, setBaseUrl] = useState("");
  const [modelId, setModelId] = useState("");

  // Credentials (strictly held in memory; cleared on close/unmount)
  const [apiKey, setApiKey] = useState("");
  const [showApiKey, setShowApiKey] = useState(false);
  const [clearApiKey, setClearApiKey] = useState(false);
  const [oauthState, setOAuthState] =
    useState<CodexOAuthState>(EMPTY_OAUTH_STATE);

  // OpenCode Go auto-match state
  const [manualOverride, setManualOverride] = useState(false);
  const [openCodeMatchNote, setOpenCodeMatchNote] = useState<string | null>(
    null
  );

  // Advanced protocol & inference settings
  const [advancedOpen, setAdvancedOpen] = useState(false);
  const [temperature, setTemperature] = useState(0.1);
  const [maxToolSteps, setMaxToolSteps] = useState("15");
  const [isDefault, setIsDefault] = useState(false);
  const [thinkingLevel, setThinkingLevel] = useState<ThinkingLevel | "">("");
  const [thinkingBudget, setThinkingBudget] = useState("");
  const [maxTokens, setMaxTokens] = useState("");
  const [numCtx, setNumCtx] = useState("");
  const [promptCaching, setPromptCaching] = useState<boolean | undefined>(
    undefined
  );
  const [cacheTTL, setCacheTTL] = useState<CacheTTLOption | "">("");
  const [promptCacheKeyMode, setPromptCacheKeyMode] = useState<
    PromptCacheKeyMode | ""
  >("");
  const [sessionAffinityHeader, setSessionAffinityHeader] = useState("");
  const [contextWindow, setContextWindow] = useState("");
  const [reasoningSummary, setReasoningSummary] = useState<
    ReasoningSummaryLevel | ""
  >("");
  const [visionOverrideMode, setVisionOverrideMode] =
    useState<VisionOverrideMode>("auto");
  const [preservedCustomHeaders, setPreservedCustomHeaders] = useState<
    Record<string, string> | undefined
  >(undefined);

  // Model discovery state
  const [fetchedModels, setFetchedModels] = useState<
    RecommendedModelDTO[] | null
  >(null);
  const [modelSource, setModelSource] = useState<ModelSource | null>(null);
  const [modelWarning, setModelWarning] = useState<string | null>(null);
  const [modelFetchError, setModelFetchError] = useState<string | null>(null);
  const [fetchingModels, setFetchingModels] = useState(false);

  // Form / test submission state
  const [errors, setErrors] = useState<FormErrors>({});
  const [submitError, setSubmitError] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);

  const [testing, setTesting] = useState(false);
  const [testResult, setTestResult] = useState<LLMConnectionTestResult | null>(
    null
  );
  const [testError, setTestError] = useState<string | null>(null);

  const currentPreset = useMemo(
    () => findPreset(catalog, providerType),
    [catalog, providerType]
  );

  const openCodeRules = useMemo(() => {
    if (catalog.opencode_go_rules && catalog.opencode_go_rules.length > 0) {
      return catalog.opencode_go_rules;
    }
    return FALLBACK_PRESET_CATALOG.opencode_go_rules;
  }, [catalog.opencode_go_rules]);

  // Fetch authoritative presets catalog once when modal opens.
  useEffect(() => {
    if (!open || catalogLoaded) return;
    const controller = new AbortController();
    void getLLMProviderPresets(controller.signal)
      .then((res) => {
        if (res && Array.isArray(res.presets) && res.presets.length > 0) {
          setCatalog(res);
          setCatalogLoaded(true);
        }
      })
      .catch(() => {
        // Silently retain FALLBACK_PRESET_CATALOG on transient error.
      });
    return () => controller.abort();
  }, [open, catalogLoaded]);

  const applyExtraConfigToForm = useCallback((cfg?: ProviderExtraConfig) => {
    setThinkingLevel((cfg?.thinking_level as ThinkingLevel | "") || "");
    setThinkingBudget(
      cfg?.thinking_budget && cfg.thinking_budget > 0
        ? String(cfg.thinking_budget)
        : ""
    );
    setMaxTokens(
      cfg?.max_tokens && cfg.max_tokens > 0 ? String(cfg.max_tokens) : ""
    );
    setNumCtx(cfg?.num_ctx && cfg.num_ctx > 0 ? String(cfg.num_ctx) : "");
    setPromptCaching(
      typeof cfg?.prompt_caching === "boolean" ? cfg.prompt_caching : undefined
    );
    setCacheTTL((cfg?.cache_ttl as CacheTTLOption | "") || "");
    setPromptCacheKeyMode(
      (cfg?.prompt_cache_key_mode as PromptCacheKeyMode | "") || ""
    );
    setSessionAffinityHeader(cfg?.session_affinity_header || "");
    setContextWindow(
      cfg?.context_window && cfg.context_window > 0
        ? String(cfg.context_window)
        : ""
    );
    setReasoningSummary(
      (cfg?.reasoning_summary as ReasoningSummaryLevel | "") || ""
    );
    setVisionOverrideMode(visionOverrideToMode(cfg?.supports_vision));
    setPreservedCustomHeaders(cfg?.custom_headers);
  }, []);

  const applyPresetDefaultsForCreate = useCallback(
    (targetType: ProviderType, targetCatalog: ProviderCatalogDTO) => {
      const preset = findPreset(targetCatalog, targetType);
      setProviderType(preset.provider_type);
      setWireApi(preset.default_wire_api);
      setAuthType(preset.default_auth_type);
      setBaseUrl(preset.default_base_url);
      setModelId(preset.default_model_id);
      setTemperature(
        typeof preset.default_temperature === "number"
          ? preset.default_temperature
          : 0.1
      );
      setMaxToolSteps(String(preset.default_max_tool_steps || 15));
      applyExtraConfigToForm(preset.default_extra_config);

      setManualOverride(false);
      if (targetType === "opencode_go") {
        const rules =
          targetCatalog.opencode_go_rules?.length > 0
            ? targetCatalog.opencode_go_rules
            : FALLBACK_PRESET_CATALOG.opencode_go_rules;
        const matched = resolveOpenCodeGoRule(preset.default_model_id, rules);
        if (matched) {
          setWireApi(matched.wire_api);
          setBaseUrl(matched.base_url);
          setOpenCodeMatchNote(matched.note || null);
        } else {
          setOpenCodeMatchNote(null);
        }
      } else {
        setOpenCodeMatchNote(null);
      }

      setClearApiKey(false);
      setFetchedModels(null);
      setModelSource(null);
      setModelWarning(null);
      setModelFetchError(null);
      setTestResult(null);
      setTestError(null);
      setErrors({});
      setSubmitError(null);
    },
    [applyExtraConfigToForm]
  );

  const clearSensitiveDraftMemory = useCallback(() => {
    setApiKey("");
    setShowApiKey(false);
    setClearApiKey(false);
    setOAuthState(EMPTY_OAUTH_STATE);
  }, []);

  // Initialize form on open, and immediately wipe sensitive draft states when closed/unmounted.
  useEffect(() => {
    if (!open) {
      clearSensitiveDraftMemory();
      return;
    }

    if (editingProvider) {
      const pt: ProviderType = editingProvider.provider_type || "openai";
      const preset = findPreset(catalog, pt);
      const wa: WireAPI = editingProvider.wire_api || preset.default_wire_api;
      const at: AuthType =
        editingProvider.auth_type ||
        (editingProvider.api_key_set ? "api_key" : preset.default_auth_type);

      setProviderType(pt);
      setWireApi(wa);
      setAuthType(at);
      setName(editingProvider.name);
      setBaseUrl(editingProvider.base_url);
      // NEVER prefill existing API key; start blank to preserve encrypted key unless replaced.
      setApiKey("");
      setShowApiKey(false);
      setClearApiKey(false);
      setModelId(editingProvider.model_id);
      setTemperature(
        typeof editingProvider.temperature === "number"
          ? editingProvider.temperature
          : 0.1
      );
      setMaxToolSteps(String(editingProvider.max_tool_steps || 15));
      setIsDefault(Boolean(editingProvider.is_default));
      applyExtraConfigToForm(editingProvider.extra_config);
      setVisionOverrideMode(
        visionOverrideToMode(
          editingProvider.supports_vision_override ??
            editingProvider.extra_config?.supports_vision
        )
      );

      setOAuthState({
        connected: Boolean(editingProvider.oauth_connected),
        accountMasked: editingProvider.oauth_account_masked || "",
        expiresAt: editingProvider.oauth_expires_at ?? null,
        status: editingProvider.oauth_status || "disconnected",
        pendingOAuthId: null,
        isPersisted: Boolean(editingProvider.oauth_connected),
      });

      if (pt === "opencode_go") {
        const matched = resolveOpenCodeGoRule(
          editingProvider.model_id,
          openCodeRules
        );
        const matchesAuto =
          matched !== null &&
          matched.wire_api === wa &&
          matched.base_url.replace(/\/+$/, "") ===
            editingProvider.base_url.trim().replace(/\/+$/, "");
        setManualOverride(!matchesAuto);
        setOpenCodeMatchNote(matchesAuto ? matched?.note || null : null);
      } else {
        setManualOverride(false);
        setOpenCodeMatchNote(null);
      }

      setAdvancedOpen(false);
      setFetchedModels(null);
      setModelSource(null);
      setModelWarning(null);
      setModelFetchError(null);
      setErrors({});
      setSubmitError(null);
      setTestResult(null);
      setTestError(null);
    } else {
      setName("");
      setApiKey("");
      setShowApiKey(false);
      setClearApiKey(false);
      setOAuthState(EMPTY_OAUTH_STATE);
      setIsDefault(false);
      setAdvancedOpen(false);
      applyPresetDefaultsForCreate("openai", catalog);
    }
    // Intentionally depend on [open, editingProvider] so catalog reload doesn't wipe in-progress edits.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, editingProvider]);

  useEffect(() => {
    return () => {
      clearSensitiveDraftMemory();
    };
  }, [clearSensitiveDraftMemory]);

  // Escape key & scroll lock
  useEffect(() => {
    if (!open) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape" && !saving) {
        onClose();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    return () => {
      window.removeEventListener("keydown", onKeyDown);
      document.body.style.overflow = prevOverflow;
    };
  }, [open, saving, onClose]);

  if (!open) return null;

  const handleSelectProviderType = (nextType: ProviderType) => {
    if (nextType === providerType) return;

    if (!isEditing) {
      applyPresetDefaultsForCreate(nextType, catalog);
      return;
    }

    // Edit mode: preserve user's fields; only adapt incompatible wire_api / auth_type.
    const nextPreset = findPreset(catalog, nextType);
    setProviderType(nextType);

    if (!nextPreset.allowed_wire_apis.includes(wireApi)) {
      if (nextType === "opencode_go") {
        const matched = resolveOpenCodeGoRule(modelId, openCodeRules);
        setWireApi(matched?.wire_api ?? nextPreset.default_wire_api);
      } else {
        setWireApi(nextPreset.default_wire_api);
      }
    }

    if (!nextPreset.allowed_auth_types.includes(authType)) {
      setAuthType(nextPreset.default_auth_type);
      setClearApiKey(false);
    }

    // Keep manualOverride true in edit mode when switching into opencode_go so existing base_url isn't clobbered.
    setManualOverride(nextType === "opencode_go");
    setOpenCodeMatchNote(null);
    setFetchedModels(null);
    setModelSource(null);
    setModelWarning(null);
    setModelFetchError(null);
    setTestResult(null);
    setTestError(null);
  };

  const handleApplyPresetDefaultsInEdit = () => {
    const preset = currentPreset;
    setBaseUrl(preset.default_base_url);
    setWireApi(preset.default_wire_api);
    setAuthType(preset.default_auth_type);
    setModelId(preset.default_model_id);
    applyExtraConfigToForm(preset.default_extra_config);
    setManualOverride(false);
    if (preset.provider_type === "opencode_go") {
      const matched = resolveOpenCodeGoRule(
        preset.default_model_id,
        openCodeRules
      );
      if (matched) {
        setWireApi(matched.wire_api);
        setBaseUrl(matched.base_url);
        setOpenCodeMatchNote(matched.note || null);
      }
    } else {
      setOpenCodeMatchNote(null);
    }
    setTestResult(null);
    setTestError(null);
  };

  const handleModelIdChange = (nextModel: string) => {
    setModelId(nextModel);
    if (errors.model_id) {
      setErrors((p) => ({ ...p, model_id: undefined }));
    }
    if (providerType === "opencode_go" && !manualOverride) {
      const matched = resolveOpenCodeGoRule(nextModel, openCodeRules);
      if (matched) {
        setWireApi(matched.wire_api);
        setBaseUrl(matched.base_url);
        setOpenCodeMatchNote(matched.note || null);
      }
    }
  };

  const handleBaseUrlChange = (nextUrl: string) => {
    setBaseUrl(nextUrl);
    if (errors.base_url) {
      setErrors((p) => ({ ...p, base_url: undefined }));
    }
    if (providerType === "opencode_go") {
      setManualOverride(true);
      setOpenCodeMatchNote(null);
    }
  };

  const handleWireApiChange = (nextWire: WireAPI) => {
    setWireApi(nextWire);
    if (providerType === "opencode_go") {
      setManualOverride(true);
      setOpenCodeMatchNote(null);
    }
  };

  const handleRestoreOpenCodeAutoMatch = () => {
    setManualOverride(false);
    const matched = resolveOpenCodeGoRule(modelId, openCodeRules);
    if (matched) {
      setWireApi(matched.wire_api);
      setBaseUrl(matched.base_url);
      setOpenCodeMatchNote(matched.note || null);
    }
  };

  const handleOllamaModeSwitch = (mode: "cloud" | "self_hosted") => {
    if (mode === "cloud") {
      setBaseUrl(OLLAMA_CLOUD_BASE_URL);
      setAuthType("api_key");
      setClearApiKey(false);
    } else {
      setBaseUrl(OLLAMA_SELF_HOSTED_BASE_URL);
      // Self-hosted allows optional/no API key.
      if (!apiKey.trim() && !(isEditing && editingProvider?.api_key_set && !clearApiKey)) {
        setAuthType("none");
      }
    }
    if (errors.base_url) {
      setErrors((p) => ({ ...p, base_url: undefined }));
    }
    setFetchedModels(null);
    setModelSource(null);
    setModelWarning(null);
    setModelFetchError(null);
  };

  // Compute effective auth_type to submit (handles optional api_key for openai & ollama_pro)
  const resolveEffectiveAuthType = (): AuthType => {
    if (providerType === "codex" || authType === "oauth_codex") {
      return "oauth_codex";
    }
    if (currentPreset.allowed_auth_types.includes("none")) {
      if (clearApiKey) {
        return "none";
      }
      if (apiKey.trim()) {
        return "api_key";
      }
      if (
        isEditing &&
        editingProvider &&
        editingProvider.api_key_set &&
        editingProvider.auth_type === "api_key"
      ) {
        return "api_key";
      }
      return "none";
    }
    return "api_key";
  };

  const buildExtraConfig = (): {
    ok: boolean;
    extraConfig?: ProviderExtraConfig;
    supportsVisionOverride: boolean | null;
    extraErrors: FormErrors;
  } => {
    const extraErrors: FormErrors = {};
    const parsedMaxTokens = parseOptionalNonNegInt(maxTokens);
    if (!parsedMaxTokens.valid) {
      extraErrors.max_tokens = "Max Tokens 必须为非负整数";
    }
    const parsedThinkingBudget = parseOptionalNonNegInt(thinkingBudget);
    if (!parsedThinkingBudget.valid) {
      extraErrors.thinking_budget = "Thinking Budget 必须为非负整数";
    }
    const parsedNumCtx = parseOptionalNonNegInt(numCtx);
    if (!parsedNumCtx.valid) {
      extraErrors.num_ctx = "Num Ctx 必须为非负整数";
    }
    const parsedContextWindow = parseOptionalNonNegInt(contextWindow);
    if (!parsedContextWindow.valid) {
      extraErrors.context_window = "上下文窗口必须为非负整数";
    } else if (
      parsedContextWindow.value !== undefined &&
      parsedContextWindow.value > 0 &&
      parsedContextWindow.value < 1024
    ) {
      extraErrors.context_window = "上下文窗口至少为 1024 Token（留空则自动推断）";
    }
    const trimmedAffinityHeader = sessionAffinityHeader.trim();
    if (trimmedAffinityHeader) {
      if (!isValidHeaderName(trimmedAffinityHeader)) {
        extraErrors.session_affinity_header =
          "请求头名称只能包含合法 HTTP Header Token 字符（如 x-session-affinity）";
      } else if (
        RESERVED_AFFINITY_HEADERS.has(trimmedAffinityHeader.toLowerCase())
      ) {
        extraErrors.session_affinity_header =
          "禁止覆盖保留 HTTP 请求头（如 Authorization / Host / Content-Type）";
      }
    }

    if (Object.keys(extraErrors).length > 0) {
      return { ok: false, supportsVisionOverride: null, extraErrors };
    }

    const cfg: ProviderExtraConfig = {};
    if (parsedMaxTokens.value && parsedMaxTokens.value > 0) {
      cfg.max_tokens = parsedMaxTokens.value;
    }
    if (thinkingLevel) {
      cfg.thinking_level = thinkingLevel;
    }
    if (parsedThinkingBudget.value && parsedThinkingBudget.value > 0) {
      cfg.thinking_budget = parsedThinkingBudget.value;
    }
    if (parsedNumCtx.value && parsedNumCtx.value > 0) {
      cfg.num_ctx = parsedNumCtx.value;
    }
    if (typeof promptCaching === "boolean") {
      cfg.prompt_caching = promptCaching;
    }
    if (cacheTTL) {
      cfg.cache_ttl = cacheTTL;
    }
    if (promptCacheKeyMode) {
      cfg.prompt_cache_key_mode = promptCacheKeyMode;
    }
    if (trimmedAffinityHeader) {
      cfg.session_affinity_header = trimmedAffinityHeader;
    }
    if (parsedContextWindow.value && parsedContextWindow.value > 0) {
      cfg.context_window = parsedContextWindow.value;
    }
    if (reasoningSummary) {
      cfg.reasoning_summary = reasoningSummary;
    }
    if (
      preservedCustomHeaders &&
      Object.keys(preservedCustomHeaders).length > 0
    ) {
      cfg.custom_headers = preservedCustomHeaders;
    }

    const serializedVision = serializeVisionOverrideForProviderPayload(
      visionOverrideMode,
      cfg
    );

    return {
      ok: true,
      extraConfig: serializedVision.extra_config,
      supportsVisionOverride: serializedVision.supports_vision_override,
      extraErrors: {},
    };
  };

  const effectiveAuthType = resolveEffectiveAuthType();

  const crossOriginGuard = evaluateCrossOriginCredentialGuard({
    isEditing,
    savedBaseUrl: editingProvider?.base_url,
    draftBaseUrl: baseUrl,
    savedApiKeySet: editingProvider?.api_key_set,
    savedOAuthConnected: editingProvider?.oauth_connected,
    effectiveAuthType,
    draftApiKey: apiKey,
    clearApiKey,
    pendingOAuthId: oauthState.pendingOAuthId,
  });

  const isCrossOriginEdit = crossOriginGuard.isCrossOriginEdit;
  const showCrossOriginKeyWarning = crossOriginGuard.requiresNewApiKey;
  const showCrossOriginOAuthWarning = crossOriginGuard.requiresNewOAuth;
  const crossOriginSaveBlocked = crossOriginGuard.saveBlocked;

  const editProviderOrAuthChanged = Boolean(
    isEditing &&
      editingProvider &&
      (providerType !== editingProvider.provider_type ||
        effectiveAuthType !== editingProvider.auth_type)
  );

  const editAuthChanged = Boolean(
    isEditing &&
      editingProvider &&
      effectiveAuthType !== editingProvider.auth_type
  );

  const isOllamaSelfHosted =
    providerType === "ollama_pro" && !isOllamaCloudUrl(baseUrl);
  const isOllamaPlaintextHttp =
    providerType === "ollama_pro" && isPlaintextHttpUrl(baseUrl);
  const showOllamaCloudKeyHint = Boolean(
    providerType === "ollama_pro" &&
      isOllamaCloudUrl(baseUrl) &&
      !apiKey.trim() &&
      !(isEditing && editingProvider?.api_key_set && !clearApiKey)
  );

  const allowClearApiKey = Boolean(
    isEditing &&
      editingProvider?.api_key_set &&
      authType !== "oauth_codex" &&
      currentPreset.allowed_auth_types.includes("none")
  );

  const showThinkingBudget =
    providerType === "claude" ||
    providerType === "gemini" ||
    wireApi === "anthropic_messages" ||
    wireApi === "gemini_generate";
  const showNumCtx =
    providerType === "ollama_pro" || wireApi === "ollama_chat";
  const showPromptCaching =
    providerType === "claude" ||
    providerType === "openai" ||
    wireApi === "anthropic_messages" ||
    wireApi === "openai_responses";
  const showCacheTTL =
    providerType === "claude" || wireApi === "anthropic_messages";
  const showPromptCacheKeyMode = wireApi === "openai_chat";
  const showAffinityHeader =
    providerType !== "ollama_pro" && wireApi !== "ollama_chat";
  const showReasoningSummary =
    wireApi === "openai_responses" || providerType === "codex";

  const persistedCodexProviderId =
    isEditing &&
    editingProvider &&
    editingProvider.auth_type === "oauth_codex" &&
    !isCrossOriginEdit
      ? editingProvider.id
      : undefined;

  const handleFetchModels = async () => {
    setFetchingModels(true);
    setModelFetchError(null);
    setModelWarning(null);
    try {
      const res = await fetchLLMProviderModels({
        provider_id: editingProvider?.id,
        provider_type: providerType,
        wire_api: wireApi,
        auth_type: effectiveAuthType,
        base_url: baseUrl.trim() || undefined,
        api_key: !clearApiKey && apiKey.trim() ? apiKey.trim() : undefined,
        pending_oauth_id: oauthState.pendingOAuthId || undefined,
        model_id: modelId.trim() || undefined,
      });
      setFetchedModels(res.models ?? []);
      setModelSource(res.source);
      setModelWarning(res.warning?.trim() || null);
    } catch (err) {
      setModelFetchError(
        err instanceof APIError ? err.message : "拉取模型列表失败，请稍后重试"
      );
    } finally {
      setFetchingModels(false);
    }
  };

  const validateForSave = (): {
    ok: boolean;
    parsedSteps: number;
    extraConfig?: ProviderExtraConfig;
    supportsVisionOverride: boolean | null;
  } => {
    const nextErrors: FormErrors = {};
    if (!name.trim()) {
      nextErrors.name = "请输入模型配置名称";
    }
    if (!baseUrl.trim()) {
      nextErrors.base_url = "请输入接口 Base URL";
    } else if (!isValidHttpUrl(baseUrl)) {
      nextErrors.base_url = "Base URL 必须是有效的 http:// 或 https:// 地址";
    }
    if (!modelId.trim()) {
      nextErrors.model_id = "请输入或选择 Model ID";
    }
    if (!Number.isFinite(temperature) || temperature < 0 || temperature > 2) {
      nextErrors.temperature = "Temperature 必须在 0.0 到 2.0 之间";
    }
    const parsedSteps = Number(maxToolSteps);
    if (
      !Number.isInteger(parsedSteps) ||
      parsedSteps < 1 ||
      parsedSteps > 100
    ) {
      nextErrors.max_tool_steps = "单轮最大工具调用步数必须为 1–100 的整数";
    }

    const extraRes = buildExtraConfig();
    Object.assign(nextErrors, extraRes.extraErrors);
    if (!extraRes.ok) {
      setAdvancedOpen(true);
    }

    if (crossOriginGuard.saveBlocked && crossOriginGuard.blockReason) {
      nextErrors.base_url = crossOriginGuard.blockReason;
      setSubmitError(crossOriginGuard.blockReason);
    }

    setErrors(nextErrors);
    return {
      ok: Object.keys(nextErrors).length === 0,
      parsedSteps,
      extraConfig: extraRes.extraConfig,
      supportsVisionOverride: extraRes.supportsVisionOverride,
    };
  };

  const handleTestConnection = async () => {
    const nextErrors: FormErrors = {};
    if (!baseUrl.trim()) {
      nextErrors.base_url = "请先填写 Base URL 再测试连通性";
    } else if (!isValidHttpUrl(baseUrl)) {
      nextErrors.base_url = "Base URL 必须是有效的 http:// 或 https:// 地址";
    }
    if (!modelId.trim()) {
      nextErrors.model_id = "请先填写 Model ID 再测试连通性";
    }
    const extraRes = buildExtraConfig();
    Object.assign(nextErrors, extraRes.extraErrors);
    if (Object.keys(nextErrors).length > 0) {
      setErrors((prev) => ({ ...prev, ...nextErrors }));
      if (!extraRes.ok) setAdvancedOpen(true);
      return;
    }

    setTesting(true);
    setTestResult(null);
    setTestError(null);
    try {
      const res = await testLLMProviderConfig({
        provider_id: editingProvider?.id,
        provider_type: providerType,
        wire_api: wireApi,
        auth_type: effectiveAuthType,
        base_url: baseUrl.trim(),
        api_key: !clearApiKey && apiKey.trim() ? apiKey.trim() : undefined,
        pending_oauth_id:
          effectiveAuthType === "oauth_codex"
            ? oauthState.pendingOAuthId || undefined
            : undefined,
        model_id: modelId.trim(),
        temperature: Number(temperature.toFixed(1)),
        extra_config: extraRes.extraConfig,
      });
      setTestResult(res);
    } catch (err) {
      setTestError(
        err instanceof APIError ? err.message : "连通性测试请求失败"
      );
    } finally {
      setTesting(false);
    }
  };

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setSubmitError(null);
    const { ok, parsedSteps, extraConfig, supportsVisionOverride } =
      validateForSave();
    if (!ok) return;

    setSaving(true);
    try {
      let saved: LLMProviderDTO;
      if (editingProvider) {
        const payload: UpdateLLMProviderRequest = {
          name: name.trim(),
          provider_type: providerType,
          wire_api: wireApi,
          auth_type: effectiveAuthType,
          base_url: baseUrl.trim(),
          model_id: modelId.trim(),
          temperature: Number(temperature.toFixed(1)),
          max_tool_steps: parsedSteps,
          is_default: isDefault,
          extra_config: extraConfig ?? {},
          supports_vision_override: supportsVisionOverride,
        };

        if (effectiveAuthType === "oauth_codex") {
          if (oauthState.pendingOAuthId) {
            payload.pending_oauth_id = oauthState.pendingOAuthId;
          }
        } else if (clearApiKey) {
          payload.clear_api_key = true;
        } else if (apiKey.trim()) {
          payload.api_key = apiKey.trim();
        }

        saved = await api.settings.updateLLMProvider(
          editingProvider.id,
          payload
        );
      } else {
        const payload: CreateLLMProviderRequest = {
          name: name.trim(),
          provider_type: providerType,
          wire_api: wireApi,
          auth_type: effectiveAuthType,
          base_url: baseUrl.trim(),
          model_id: modelId.trim(),
          temperature: Number(temperature.toFixed(1)),
          max_tool_steps: parsedSteps,
          is_default: isDefault,
          extra_config: extraConfig ?? {},
          supports_vision_override: supportsVisionOverride,
        };

        if (effectiveAuthType === "oauth_codex") {
          if (oauthState.pendingOAuthId) {
            payload.pending_oauth_id = oauthState.pendingOAuthId;
          }
        } else if (apiKey.trim()) {
          payload.api_key = apiKey.trim();
        }

        saved = await api.settings.createLLMProvider(payload);
      }

      clearSensitiveDraftMemory();
      onSaved(saved);
    } catch (err) {
      setSubmitError(
        err instanceof APIError ? err.message : "保存模型配置失败，请重试"
      );
    } finally {
      setSaving(false);
    }
  };

  const existingKeyDisplay = editingProvider
    ? editingProvider.api_key_masked
      ? editingProvider.api_key_masked
      : editingProvider.api_key_set
        ? "********"
        : "未设置"
    : null;

  const availableModelsForVision =
    fetchedModels && fetchedModels.length > 0
      ? [...fetchedModels, ...currentPreset.recommended_models]
      : currentPreset.recommended_models;

  const matchesSavedVisionModel = Boolean(
    editingProvider &&
      editingProvider.provider_type === providerType &&
      editingProvider.model_id.trim().toLowerCase() ===
        modelId.trim().toLowerCase()
  );

  const visionStatus = resolveEffectiveVisionStatus({
    mode: visionOverrideMode,
    providerType,
    modelId,
    recommendedModels: availableModelsForVision,
    serverDetected: editingProvider?.supports_vision_detected,
    matchesSavedModel: matchesSavedVisionModel,
  });

  const advancedSummaryChips: string[] = [wireApi];
  if (thinkingLevel) advancedSummaryChips.push(`think:${thinkingLevel}`);
  if (maxTokens.trim()) advancedSummaryChips.push(`max:${maxTokens.trim()}`);
  if (showNumCtx && numCtx.trim())
    advancedSummaryChips.push(`ctx:${numCtx.trim()}`);
  if (showCacheTTL && cacheTTL)
    advancedSummaryChips.push(`ttl:${cacheTTL}`);
  if (showPromptCacheKeyMode && promptCacheKeyMode)
    advancedSummaryChips.push(`cache_key:${promptCacheKeyMode}`);
  if (contextWindow.trim())
    advancedSummaryChips.push(`win:${contextWindow.trim()}`);

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center p-2 sm:p-4"
      role="dialog"
      aria-modal="true"
      aria-label={isEditing ? "编辑 LLM 模型配置" : "新增 LLM 模型配置"}
      data-testid="llm-provider-modal"
    >
      <div
        onClick={() => {
          if (!saving) onClose();
        }}
        className="fixed inset-0 bg-slate-950/80 backdrop-blur-sm"
      />

      <div className="relative z-10 flex max-h-[94vh] w-full max-w-2xl flex-col overflow-hidden rounded-xl border border-border bg-card shadow-2xl">
        {/* Header */}
        <div className="flex items-center justify-between gap-2 border-b border-border px-4 py-3.5 sm:px-5">
          <div className="min-w-0">
            <h2 className="text-base font-semibold text-foreground">
              {isEditing ? "编辑 LLM 模型配置" : "新增 LLM 模型配置"}
            </h2>
            <p className="mt-0.5 truncate text-xs text-muted-foreground">
              支持 7 种主流供应商模式与 5 套纯 Go 原生协议驱动（AES-256-GCM 凭证加密）
            </p>
          </div>
          <button
            type="button"
            onClick={onClose}
            disabled={saving}
            aria-label="关闭弹窗"
            className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded-lg text-muted-foreground hover:bg-accent hover:text-foreground md:min-h-[36px] md:min-w-[36px]"
          >
            <X className="h-5 w-5" />
          </button>
        </div>

        {/* Form Body */}
        <form
          onSubmit={(e) => void handleSubmit(e)}
          className="flex flex-1 flex-col overflow-hidden"
          noValidate
        >
          <div className="flex-1 space-y-4 overflow-y-auto overflow-x-hidden px-4 py-4 sm:px-5">
            {submitError && (
              <div
                role="alert"
                className="flex items-start gap-2 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-700 dark:text-rose-300"
              >
                <XCircle className="mt-0.5 h-4 w-4 shrink-0" />
                <span className="break-words">{submitError}</span>
              </div>
            )}

            {/* 1. 7-Provider Mode Grid */}
            <div className="space-y-2">
              <div className="flex items-center justify-between gap-2">
                <span className="text-xs font-medium text-foreground">
                  供应商模式
                </span>
                <span className="font-mono text-[11px] text-muted-foreground">
                  {wireApi}
                </span>
              </div>

              <div
                role="radiogroup"
                aria-label="选择 LLM 供应商模式"
                data-testid="llm-provider-grid"
                className="grid grid-cols-2 gap-2 sm:grid-cols-3 lg:grid-cols-4"
              >
                {PROVIDER_ORDER.map((typeKey) => {
                  const meta = PROVIDER_BADGE_META[typeKey];
                  const selected = providerType === typeKey;
                  return (
                    <button
                      key={typeKey}
                      type="button"
                      role="radio"
                      aria-checked={selected}
                      onClick={() => handleSelectProviderType(typeKey)}
                      data-testid={`llm-provider-card-${typeKey}`}
                      className={cn(
                        "flex min-h-[54px] flex-col items-start justify-center rounded-lg border px-2.5 py-2 text-left transition-all",
                        selected
                          ? "border-blue-500 bg-blue-500/15 ring-1 ring-blue-500/40"
                          : "border-border bg-background/70 hover:border-slate-600 hover:bg-accent/50"
                      )}
                    >
                      <div className="flex w-full items-center justify-between gap-1">
                        <span
                          className={cn(
                            "truncate text-xs font-semibold",
                            selected ? "text-blue-700 dark:text-blue-200" : "text-foreground"
                          )}
                        >
                          {meta.shortName}
                        </span>
                        {selected && (
                          <span className="h-2 w-2 shrink-0 rounded-full bg-blue-400" />
                        )}
                      </div>
                      <span className="mt-0.5 line-clamp-1 text-[10px] text-muted-foreground">
                        {meta.tagline}
                      </span>
                    </button>
                  );
                })}
              </div>

              {/* Preset Config Hint */}
              {currentPreset.config_hint && (
                <div className="flex items-start gap-2 rounded-lg border border-blue-500/25 bg-blue-500/5 px-3 py-2 text-[11px] text-blue-700 dark:text-blue-200/90">
                  <Sparkles className="mt-0.5 h-3.5 w-3.5 shrink-0 text-blue-400" />
                  <span className="leading-relaxed">
                    {currentPreset.config_hint}
                  </span>
                </div>
              )}

              {/* Edit mode: Provider or Auth switch warning */}
              {editProviderOrAuthChanged && (
                <div
                  role="alert"
                  data-testid="llm-edit-provider-switch-warning"
                  className="flex flex-col gap-2 rounded-lg border border-amber-500/45 bg-amber-500/10 px-3.5 py-2.5 text-xs text-amber-800 dark:text-amber-200 sm:flex-row sm:items-center sm:justify-between"
                >
                  <div className="flex items-start gap-2">
                    <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-400" />
                    <span className="leading-relaxed">
                      {editAuthChanged
                        ? "认证方式已变更：保存后将自动清空原认证方式的凭证（API Key / OAuth 令牌）。表单中的自定义字段未被自动覆盖。"
                        : "已切换供应商模式：未改动字段已为你保留；如同时导致认证方式变化，保存后将清空旧凭证。"}
                    </span>
                  </div>
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    onClick={handleApplyPresetDefaultsInEdit}
                    className="min-h-[44px] shrink-0 border-amber-500/40 bg-amber-500/10 text-xs text-amber-800 hover:bg-amber-500/20 dark:text-amber-200 md:min-h-[32px]"
                  >
                    填充新模式默认值
                  </Button>
                </div>
              )}
            </div>

            {/* 2. Ollama Pro Cloud / Self-hosted quick toggle */}
            {providerType === "ollama_pro" && (
              <div
                data-testid="ollama-mode-switcher"
                className="space-y-2 rounded-lg border border-border bg-background/60 p-3"
              >
                <div className="text-xs font-medium text-foreground">
                  Ollama 接入形态快捷切换
                </div>
                <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                  <button
                    type="button"
                    onClick={() => handleOllamaModeSwitch("cloud")}
                    data-testid="ollama-mode-cloud-btn"
                    className={cn(
                      "flex min-h-[44px] items-center gap-2 rounded-lg border px-3 py-2 text-left text-xs transition-colors",
                      !isOllamaSelfHosted
                        ? "border-blue-500 bg-blue-500/15 text-blue-700 dark:text-blue-200"
                        : "border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground"
                    )}
                  >
                    <Cloud className="h-4 w-4 shrink-0" />
                    <div className="min-w-0">
                      <div className="font-medium">Ollama Pro 云端</div>
                      <div className="truncate font-mono text-[10px] opacity-80">
                        {OLLAMA_CLOUD_BASE_URL}
                      </div>
                    </div>
                  </button>

                  <button
                    type="button"
                    onClick={() => handleOllamaModeSwitch("self_hosted")}
                    data-testid="ollama-mode-self-hosted-btn"
                    className={cn(
                      "flex min-h-[44px] items-center gap-2 rounded-lg border px-3 py-2 text-left text-xs transition-colors",
                      isOllamaSelfHosted
                        ? "border-blue-500 bg-blue-500/15 text-blue-700 dark:text-blue-200"
                        : "border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground"
                    )}
                  >
                    <Server className="h-4 w-4 shrink-0" />
                    <div className="min-w-0">
                      <div className="font-medium">自托管本地 / 内网 Ollama</div>
                      <div className="truncate font-mono text-[10px] opacity-80">
                        {OLLAMA_SELF_HOSTED_BASE_URL}
                      </div>
                    </div>
                  </button>
                </div>

                {isOllamaPlaintextHttp && (
                  <p
                    data-testid="ollama-http-hint"
                    className="flex items-center gap-1.5 text-[11px] text-amber-700 dark:text-amber-300"
                  >
                    <Info className="h-3.5 w-3.5 shrink-0 text-amber-400" />
                    <span>
                      当前使用明文内网 HTTP 连接（本地/内网无鉴权模式可留空 API Key）
                    </span>
                  </p>
                )}

                {showOllamaCloudKeyHint && (
                  <p
                    data-testid="ollama-cloud-key-hint"
                    className="flex items-center gap-1.5 text-[11px] text-amber-700 dark:text-amber-300"
                  >
                    <AlertTriangle className="h-3.5 w-3.5 shrink-0 text-amber-400" />
                    <span>
                      Ollama Pro 云端（https://ollama.com）需要填写 Ollama API Key
                    </span>
                  </p>
                )}
              </div>
            )}

            {/* 3. Name */}
            <div className="space-y-1.5">
              <label
                htmlFor="llm-name"
                className="block text-xs font-medium text-foreground"
              >
                配置名称 <span className="text-rose-400">*</span>
              </label>
              <input
                id="llm-name"
                type="text"
                value={name}
                onChange={(e) => {
                  setName(e.target.value);
                  if (errors.name)
                    setErrors((p) => ({ ...p, name: undefined }));
                }}
                placeholder={`例如：${PROVIDER_BADGE_META[providerType].shortName} 生产排障`}
                data-testid="llm-input-name"
                className={cn(
                  "min-h-[44px] w-full rounded-lg border bg-background px-3 text-sm text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:min-h-[36px] md:text-xs",
                  errors.name ? "border-rose-500" : "border-input"
                )}
              />
              {errors.name && (
                <p className="text-xs text-rose-400">{errors.name}</p>
              )}
            </div>

            {/* 4. Model ID Combobox + OpenCode Go prefix auto-match hint */}
            <div className="space-y-1.5">
              <ModelCombobox
                value={modelId}
                onChange={handleModelIdChange}
                presetModels={currentPreset.recommended_models}
                fetchedModels={fetchedModels}
                source={modelSource}
                warning={modelWarning}
                fetchError={modelFetchError}
                fetching={fetchingModels}
                onFetchModels={() => void handleFetchModels()}
                error={errors.model_id}
                placeholder={`例如：${currentPreset.default_model_id}`}
                disabled={saving}
              />

              {providerType === "opencode_go" && (
                <div
                  data-testid="opencode-go-routing-hint"
                  className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-cyan-500/30 bg-cyan-500/5 px-3 py-2 text-[11px] text-cyan-800 dark:text-cyan-200"
                >
                  <div className="flex items-start gap-1.5">
                    <Info className="mt-0.5 h-3.5 w-3.5 shrink-0 text-cyan-600 dark:text-cyan-400" />
                    <span>
                      {manualOverride ? (
                        <>
                          已手动覆盖协议与接口地址（当前{" "}
                          <code className="font-mono text-cyan-900 dark:text-cyan-100">
                            {wireApi}
                          </code>
                          ），不再随模型前缀自动修改。
                        </>
                      ) : (
                        <>
                          已根据模型自动匹配协议（
                          <code className="font-mono text-cyan-900 dark:text-cyan-100">
                            {wireApi}
                          </code>
                          ），可在高级设置中覆盖
                          {openCodeMatchNote ? ` · ${openCodeMatchNote}` : ""}
                        </>
                      )}
                    </span>
                  </div>
                  {manualOverride && (
                    <button
                      type="button"
                      onClick={handleRestoreOpenCodeAutoMatch}
                      className="inline-flex min-h-[44px] items-center gap-1 rounded px-2 text-[11px] font-medium text-cyan-700 hover:bg-cyan-500/15 dark:text-cyan-300 md:min-h-[28px]"
                    >
                      <RotateCcw className="h-3 w-3" />
                      恢复自动匹配
                    </button>
                  )}
                </div>
              )}

              {/* Vision Input Capability Tri-State Selector */}
              <div
                data-testid="llm-vision-capability-section"
                className="space-y-2 rounded-lg border border-border bg-background/60 p-3"
              >
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex items-center gap-1.5">
                    <Eye className="h-3.5 w-3.5 shrink-0 text-primary" />
                    <span className="text-xs font-medium text-foreground">
                      视觉输入能力（Vision）
                    </span>
                  </div>
                  {visionOverrideMode === "auto" ? (
                    <span
                      data-testid="llm-vision-detected-badge"
                      className={cn(
                        "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium",
                        visionStatus.detected
                          ? "border border-emerald-500/35 bg-emerald-500/15 text-emerald-700 dark:text-emerald-300"
                          : "border border-border bg-muted text-muted-foreground"
                      )}
                    >
                      {visionStatus.detected
                        ? "自动识别：支持视觉"
                        : "自动识别：纯文本"}
                    </span>
                  ) : (
                    <span
                      data-testid="llm-vision-override-badge"
                      className={cn(
                        "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium",
                        visionOverrideMode === "force_on"
                          ? "border border-emerald-500/35 bg-emerald-500/15 text-emerald-700 dark:text-emerald-300"
                          : "border border-amber-500/40 bg-amber-500/15 text-amber-700 dark:text-amber-300"
                      )}
                    >
                      {visionOverrideMode === "force_on"
                        ? "已手动覆盖：支持视觉"
                        : "已手动覆盖：禁用视觉"}
                    </span>
                  )}
                </div>

                <div
                  role="radiogroup"
                  aria-label="视觉输入能力设置"
                  className="grid grid-cols-3 gap-1.5"
                >
                  {VISION_OVERRIDE_OPTIONS.map((opt) => {
                    const selected = visionOverrideMode === opt.value;
                    return (
                      <button
                        key={opt.value}
                        type="button"
                        role="radio"
                        aria-checked={selected}
                        disabled={saving}
                        onClick={() => setVisionOverrideMode(opt.value)}
                        data-testid={`llm-vision-mode-${opt.value}`}
                        className={cn(
                          "inline-flex min-h-[44px] items-center justify-center rounded-lg border px-2.5 py-1.5 text-xs font-medium transition-colors md:min-h-[34px]",
                          selected
                            ? "border-primary bg-primary/15 text-primary dark:text-blue-200"
                            : "border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground"
                        )}
                      >
                        {opt.label}
                      </button>
                    );
                  })}
                </div>

                <p className="text-[11px] leading-relaxed text-muted-foreground">
                  {
                    VISION_OVERRIDE_OPTIONS.find(
                      (o) => o.value === visionOverrideMode
                    )?.description
                  }
                </p>
              </div>
            </div>

            {/* 5. Base URL */}
            <div className="space-y-1.5">
              <label
                htmlFor="llm-base-url"
                className="block text-xs font-medium text-foreground"
              >
                Base URL <span className="text-rose-400">*</span>
              </label>
              <input
                id="llm-base-url"
                type="url"
                value={baseUrl}
                onChange={(e) => handleBaseUrlChange(e.target.value)}
                placeholder={currentPreset.default_base_url}
                data-testid="llm-input-base-url"
                className={cn(
                  "min-h-[44px] w-full rounded-lg border bg-background px-3 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:min-h-[36px]",
                  errors.base_url ? "border-rose-500" : "border-input"
                )}
              />
              {errors.base_url && (
                <p className="text-xs text-rose-400">{errors.base_url}</p>
              )}
            </div>

            {/* 6. Dynamic Credential Section */}
            {authType === "oauth_codex" ? (
              <div className="space-y-2">
                {showCrossOriginOAuthWarning && (
                  <div
                    role="alert"
                    data-testid="llm-cross-origin-oauth-warning"
                    className="flex items-start gap-2 rounded-lg border border-amber-500/45 bg-amber-500/10 px-3 py-2 text-xs text-amber-700 dark:text-amber-300"
                  >
                    <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-400" />
                    <span>
                      已变更接口地址，保存更改或测试连接前需在下方重新完成 OAuth 授权绑定，防止旧令牌跨源泄露。
                    </span>
                  </div>
                )}
                <CodexOAuthCard
                  persistedProviderId={persistedCodexProviderId}
                  state={oauthState}
                  onChange={setOAuthState}
                  onPersistedOAuthChanged={onOAuthChanged}
                  disabled={saving}
                />
              </div>
            ) : (
              <div className="space-y-2">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <label
                    htmlFor="llm-api-key"
                    className="block text-xs font-medium text-foreground"
                  >
                    API Key（AES-256-GCM 加密存储）
                    {currentPreset.allowed_auth_types.includes("none") && (
                      <span className="ml-1.5 font-normal text-muted-foreground">
                        可选
                      </span>
                    )}
                  </label>
                  {isEditing && existingKeyDisplay && (
                    <span className="font-mono text-[11px] text-muted-foreground">
                      当前：{clearApiKey ? "保存后将清除" : existingKeyDisplay}
                    </span>
                  )}
                </div>

                <div className="relative">
                  <input
                    id="llm-api-key"
                    type={showApiKey ? "text" : "password"}
                    value={apiKey}
                    disabled={saving || clearApiKey}
                    onChange={(e) => setApiKey(e.target.value)}
                    autoComplete="new-password"
                    placeholder={
                      clearApiKey
                        ? "已勾选清除已保存 API Key"
                        : isEditing && editingProvider?.api_key_set
                          ? `已配置（${existingKeyDisplay}），留空保持不变`
                          : currentPreset.allowed_auth_types.includes("none")
                            ? "输入 API Key（本地自托管 / 无鉴权网关可留空）"
                            : "输入供应商 API Key"
                    }
                    data-testid="llm-input-api-key"
                    className="min-h-[44px] w-full rounded-lg border border-input bg-background pl-3 pr-11 font-mono text-xs text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring disabled:opacity-60 md:min-h-[36px]"
                  />
                  <button
                    type="button"
                    disabled={clearApiKey}
                    onClick={() => setShowApiKey((v) => !v)}
                    aria-label={
                      showApiKey ? "隐藏当前输入密钥" : "显示当前输入密钥"
                    }
                    className="absolute right-0 top-1/2 inline-flex h-[44px] w-[44px] -translate-y-1/2 items-center justify-center rounded-md text-muted-foreground hover:bg-accent hover:text-foreground disabled:opacity-40 md:right-1 md:h-7 md:w-7"
                  >
                    {showApiKey ? (
                      <EyeOff className="h-4 w-4" />
                    ) : (
                      <Eye className="h-4 w-4" />
                    )}
                  </button>
                </div>

                {showCrossOriginKeyWarning && (
                  <div
                    role="alert"
                    data-testid="llm-cross-origin-key-warning"
                    className="flex items-start gap-2 rounded-lg border border-amber-500/45 bg-amber-500/10 px-3 py-2 text-xs text-amber-700 dark:text-amber-300"
                  >
                    <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-400" />
                    <span>
                      已变更接口地址，保存更改、测试连接或拉取模型前请重新输入 API Key（或勾选清除密钥切换为无鉴权模式），防止旧凭证跨源泄露。
                    </span>
                  </div>
                )}

                {isEditing && editingProvider?.api_key_set && !clearApiKey && (
                  <p className="flex items-center gap-1.5 text-[11px] text-muted-foreground">
                    <ShieldCheck className="h-3.5 w-3.5 shrink-0 text-emerald-400" />
                    <span>
                      已配置（
                      <code className="font-mono text-foreground">
                        {existingKeyDisplay}
                      </code>
                      ），留空保持不变，绝不明文回显。
                    </span>
                  </p>
                )}

                {allowClearApiKey && (
                  <label
                    data-testid="llm-clear-api-key-toggle"
                    className="flex min-h-[44px] cursor-pointer items-center justify-between gap-2 rounded-lg border border-border/80 bg-background/50 px-3 py-2 md:min-h-[38px]"
                  >
                    <span className="text-xs text-muted-foreground">
                      清除已保存 API Key（切换为无鉴权模式）
                    </span>
                    <input
                      type="checkbox"
                      checked={clearApiKey}
                      onChange={(e) => {
                        const checked = e.target.checked;
                        setClearApiKey(checked);
                        if (checked) {
                          setApiKey("");
                          setAuthType("none");
                        } else {
                          setAuthType("api_key");
                        }
                      }}
                      className="h-4 w-4 rounded border-input accent-primary"
                    />
                  </label>
                )}
              </div>
            )}

            {/* 7. Collapsible Advanced Protocol & Inference Settings */}
            <div className="overflow-hidden rounded-xl border border-border bg-background/50">
              <button
                type="button"
                onClick={() => setAdvancedOpen((v) => !v)}
                aria-expanded={advancedOpen}
                data-testid="llm-advanced-toggle"
                className="flex min-h-[44px] w-full items-center justify-between gap-2 px-3.5 py-2.5 text-left transition-colors hover:bg-accent/50 md:min-h-[40px]"
              >
                <div className="flex min-w-0 items-center gap-2">
                  <SlidersHorizontal className="h-4 w-4 shrink-0 text-blue-400" />
                  <span className="text-xs font-medium text-foreground">
                    高级协议与推理参数
                  </span>
                  <div className="hidden flex-wrap items-center gap-1 sm:flex">
                    {advancedSummaryChips.map((chip) => (
                      <span
                        key={chip}
                        className="rounded bg-muted px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground"
                      >
                        {chip}
                      </span>
                    ))}
                  </div>
                </div>
                <ChevronDown
                  className={cn(
                    "h-4 w-4 shrink-0 text-muted-foreground transition-transform",
                    advancedOpen && "rotate-180"
                  )}
                />
              </button>

              {advancedOpen && (
                <div
                  data-testid="llm-advanced-panel"
                  className="space-y-4 border-t border-border px-3.5 py-3.5"
                >
                  {/* Wire API + Thinking Level */}
                  <div className="grid grid-cols-1 gap-3.5 sm:grid-cols-2">
                    <div className="space-y-1.5">
                      <label
                        htmlFor="llm-wire-api"
                        className="block text-xs font-medium text-foreground"
                      >
                        底层通信协议（Wire API）
                      </label>
                      <select
                        id="llm-wire-api"
                        value={wireApi}
                        disabled={
                          saving || currentPreset.allowed_wire_apis.length <= 1
                        }
                        onChange={(e) =>
                          handleWireApiChange(e.target.value as WireAPI)
                        }
                        data-testid="llm-select-wire-api"
                        className="min-h-[44px] w-full rounded-lg border border-input bg-background px-2.5 font-mono text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring disabled:opacity-70 md:min-h-[36px]"
                      >
                        {currentPreset.allowed_wire_apis.map((w) => (
                          <option key={w} value={w}>
                            {WIRE_API_META[w]?.label ?? w}
                          </option>
                        ))}
                      </select>
                      <p className="font-mono text-[10px] text-muted-foreground">
                        {WIRE_API_META[wireApi]?.description}
                      </p>
                    </div>

                    <div className="space-y-1.5">
                      <label
                        htmlFor="llm-thinking-level"
                        className="block text-xs font-medium text-foreground"
                      >
                        推理思考强度（thinking_level）
                      </label>
                      <select
                        id="llm-thinking-level"
                        value={thinkingLevel}
                        disabled={saving}
                        onChange={(e) =>
                          setThinkingLevel(
                            e.target.value as ThinkingLevel | ""
                          )
                        }
                        data-testid="llm-select-thinking-level"
                        className="min-h-[44px] w-full rounded-lg border border-input bg-background px-2.5 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:min-h-[36px]"
                      >
                        {THINKING_LEVEL_OPTIONS.map((opt) => (
                          <option key={opt.value || "default"} value={opt.value}>
                            {opt.label}
                          </option>
                        ))}
                      </select>
                    </div>
                  </div>

                  {/* Max Tokens / Thinking Budget / Num Ctx / Reasoning Summary */}
                  <div className="grid grid-cols-1 gap-3.5 sm:grid-cols-2">
                    <div className="space-y-1.5">
                      <label
                        htmlFor="llm-max-tokens"
                        className="block text-xs font-medium text-foreground"
                      >
                        Max Tokens（可选）
                      </label>
                      <input
                        id="llm-max-tokens"
                        type="number"
                        min={0}
                        step={256}
                        value={maxTokens}
                        onChange={(e) => {
                          setMaxTokens(e.target.value);
                          if (errors.max_tokens)
                            setErrors((p) => ({ ...p, max_tokens: undefined }));
                        }}
                        placeholder={
                          providerType === "claude" ? "8192" : "留空使用默认"
                        }
                        data-testid="llm-input-max-tokens"
                        className={cn(
                          "min-h-[44px] w-full rounded-lg border bg-background px-3 font-mono text-xs text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:min-h-[36px]",
                          errors.max_tokens ? "border-rose-500" : "border-input"
                        )}
                      />
                      {errors.max_tokens && (
                        <p className="text-xs text-rose-400">
                          {errors.max_tokens}
                        </p>
                      )}
                    </div>

                    {showThinkingBudget && (
                      <div className="space-y-1.5">
                        <label
                          htmlFor="llm-thinking-budget"
                          className="block text-xs font-medium text-foreground"
                        >
                          Thinking Budget（Token 预算）
                        </label>
                        <input
                          id="llm-thinking-budget"
                          type="number"
                          min={0}
                          step={1024}
                          value={thinkingBudget}
                          onChange={(e) => {
                            setThinkingBudget(e.target.value);
                            if (errors.thinking_budget)
                              setErrors((p) => ({
                                ...p,
                                thinking_budget: undefined,
                              }));
                          }}
                          placeholder="例如：4096（留空自动）"
                          data-testid="llm-input-thinking-budget"
                          className={cn(
                            "min-h-[44px] w-full rounded-lg border bg-background px-3 font-mono text-xs text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:min-h-[36px]",
                            errors.thinking_budget
                              ? "border-rose-500"
                              : "border-input"
                          )}
                        />
                        {errors.thinking_budget && (
                          <p className="text-xs text-rose-400">
                            {errors.thinking_budget}
                          </p>
                        )}
                      </div>
                    )}

                    {showNumCtx && (
                      <div className="space-y-1.5">
                        <label
                          htmlFor="llm-num-ctx"
                          className="block text-xs font-medium text-foreground"
                        >
                          Ollama 上下文窗口（num_ctx）
                        </label>
                        <input
                          id="llm-num-ctx"
                          type="number"
                          min={0}
                          step={4096}
                          value={numCtx}
                          onChange={(e) => {
                            setNumCtx(e.target.value);
                            if (errors.num_ctx)
                              setErrors((p) => ({ ...p, num_ctx: undefined }));
                          }}
                          placeholder="推荐 32768"
                          data-testid="llm-input-num-ctx"
                          className={cn(
                            "min-h-[44px] w-full rounded-lg border bg-background px-3 font-mono text-xs text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:min-h-[36px]",
                            errors.num_ctx ? "border-rose-500" : "border-input"
                          )}
                        />
                        {errors.num_ctx && (
                          <p className="text-xs text-rose-400">
                            {errors.num_ctx}
                          </p>
                        )}
                      </div>
                    )}

                    {showReasoningSummary && (
                      <div className="space-y-1.5">
                        <label
                          htmlFor="llm-reasoning-summary"
                          className="block text-xs font-medium text-foreground"
                        >
                          推理摘要模式（reasoning_summary）
                        </label>
                        <select
                          id="llm-reasoning-summary"
                          value={reasoningSummary}
                          disabled={saving}
                          onChange={(e) =>
                            setReasoningSummary(
                              e.target.value as ReasoningSummaryLevel | ""
                            )
                          }
                          data-testid="llm-select-reasoning-summary"
                          className="min-h-[44px] w-full rounded-lg border border-input bg-background px-2.5 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:min-h-[36px]"
                        >
                          {REASONING_SUMMARY_OPTIONS.map((opt) => (
                            <option
                              key={opt.value || "default"}
                              value={opt.value}
                            >
                              {opt.label}
                            </option>
                          ))}
                        </select>
                      </div>
                    )}
                  </div>

                  {/* Prompt Caching Switch */}
                  {showPromptCaching && (
                    <label className="flex min-h-[44px] cursor-pointer items-center justify-between gap-2 rounded-lg border border-border bg-card/50 px-3 py-2">
                      <div>
                        <div className="text-xs font-medium text-foreground">
                          启用 Prompt Caching
                        </div>
                        <div className="text-[11px] text-muted-foreground">
                          缓存系统提示词与工具定义以降低多轮排障延迟与 Token 成本
                        </div>
                      </div>
                      <input
                        type="checkbox"
                        checked={promptCaching ?? providerType === "claude"}
                        onChange={(e) => setPromptCaching(e.target.checked)}
                        data-testid="llm-input-prompt-caching"
                        className="h-4 w-4 rounded border-input accent-primary"
                      />
                    </label>
                  )}

                  {/* Cache Affinity & Context Budget Controls */}
                  <div className="grid grid-cols-1 gap-3 border-t border-border/60 pt-3 sm:grid-cols-2">
                    {showCacheTTL && (
                      <div className="space-y-1.5">
                        <label
                          htmlFor="llm-cache-ttl"
                          className="block text-xs font-medium text-foreground"
                        >
                          Anthropic 缓存 TTL（cache_ttl）
                        </label>
                        <select
                          id="llm-cache-ttl"
                          value={cacheTTL}
                          disabled={saving}
                          onChange={(e) =>
                            setCacheTTL(e.target.value as CacheTTLOption | "")
                          }
                          data-testid="llm-select-cache-ttl"
                          className="min-h-[44px] w-full rounded-lg border border-input bg-background px-2.5 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:min-h-[36px]"
                        >
                          <option value="">默认（5m 标准缓存）</option>
                          <option value="5m">5m（标准 5 分钟）</option>
                          <option value="1h">1h（长效 1 小时，2× 写入计费）</option>
                        </select>
                        <p className="text-[11px] text-muted-foreground">
                          长排障会话可选 1h，注意 Anthropic 1h 缓存写入单价高于 5m
                        </p>
                      </div>
                    )}

                    {showPromptCacheKeyMode && (
                      <div className="space-y-1.5">
                        <label
                          htmlFor="llm-prompt-cache-key-mode"
                          className="block text-xs font-medium text-foreground"
                        >
                          OpenAI 亲和键模式（prompt_cache_key_mode）
                        </label>
                        <select
                          id="llm-prompt-cache-key-mode"
                          value={promptCacheKeyMode}
                          disabled={saving}
                          onChange={(e) =>
                            setPromptCacheKeyMode(
                              e.target.value as PromptCacheKeyMode | ""
                            )
                          }
                          data-testid="llm-select-prompt-cache-key-mode"
                          className="min-h-[44px] w-full rounded-lg border border-input bg-background px-2.5 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:min-h-[36px]"
                        >
                          <option value="">auto（默认，仅官方 api.openai.com 发送）</option>
                          <option value="auto">auto（仅官方域名发送，防老中转 400）</option>
                          <option value="enabled">enabled（强制发送 prompt_cache_key）</option>
                          <option value="disabled">disabled（禁用）</option>
                        </select>
                      </div>
                    )}

                    {showAffinityHeader && (
                      <div className="space-y-1.5">
                        <label
                          htmlFor="llm-session-affinity-header"
                          className="block text-xs font-medium text-foreground"
                        >
                          自定义亲和请求头（session_affinity_header）
                        </label>
                        <input
                          id="llm-session-affinity-header"
                          type="text"
                          value={sessionAffinityHeader}
                          onChange={(e) => {
                            setSessionAffinityHeader(e.target.value);
                            if (errors.session_affinity_header)
                              setErrors((p) => ({
                                ...p,
                                session_affinity_header: undefined,
                              }));
                          }}
                          placeholder="留空默认（如 x-session-affinity）"
                          data-testid="llm-input-session-affinity-header"
                          className={cn(
                            "min-h-[44px] w-full rounded-lg border bg-background px-3 font-mono text-xs text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:min-h-[36px]",
                            errors.session_affinity_header
                              ? "border-rose-500"
                              : "border-input"
                          )}
                        />
                        {errors.session_affinity_header ? (
                          <p className="text-xs text-rose-400">
                            {errors.session_affinity_header}
                          </p>
                        ) : (
                          <p className="text-[11px] text-muted-foreground">
                            面向兼容聚合网关时，写入会话亲和键以提升上游路由命中
                          </p>
                        )}
                      </div>
                    )}

                    <div className="space-y-1.5">
                      <label
                        htmlFor="llm-context-window"
                        className="block text-xs font-medium text-foreground"
                      >
                        上下文窗口上限（context_window）
                      </label>
                      <input
                        id="llm-context-window"
                        type="number"
                        min={0}
                        step={4096}
                        value={contextWindow}
                        onChange={(e) => {
                          setContextWindow(e.target.value);
                          if (errors.context_window)
                            setErrors((p) => ({
                              ...p,
                              context_window: undefined,
                            }));
                        }}
                        placeholder="留空按模型自动推断（如 128000）"
                        data-testid="llm-input-context-window"
                        className={cn(
                          "min-h-[44px] w-full rounded-lg border bg-background px-3 font-mono text-xs text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:min-h-[36px]",
                          errors.context_window
                            ? "border-rose-500"
                            : "border-input"
                        )}
                      />
                      {errors.context_window && (
                        <p className="text-xs text-rose-400">
                          {errors.context_window}
                        </p>
                      )}
                    </div>
                  </div>

                  {/* Temperature & Max Tool Steps */}
                  <div className="grid grid-cols-1 gap-4 border-t border-border/60 pt-3 sm:grid-cols-2">
                    <div className="space-y-2">
                      <div className="flex items-center justify-between">
                        <label
                          htmlFor="llm-temperature"
                          className="text-xs font-medium text-foreground"
                        >
                          Temperature
                        </label>
                        <span className="rounded bg-muted px-2 py-0.5 font-mono text-xs font-semibold text-foreground">
                          {temperature.toFixed(1)}
                        </span>
                      </div>
                      <input
                        id="llm-temperature"
                        type="range"
                        min={0}
                        max={2}
                        step={0.1}
                        value={temperature}
                        onChange={(e) => setTemperature(Number(e.target.value))}
                        data-testid="llm-input-temperature"
                        className="h-2 w-full cursor-pointer accent-primary"
                      />
                      <div className="flex justify-between font-mono text-[10px] text-muted-foreground">
                        <span>0.0 确定性</span>
                        <span>0.1 推荐</span>
                        <span>2.0 发散</span>
                      </div>
                      {errors.temperature && (
                        <p className="text-xs text-rose-400">
                          {errors.temperature}
                        </p>
                      )}
                    </div>

                    <div className="space-y-1.5">
                      <label
                        htmlFor="llm-max-steps"
                        className="block text-xs font-medium text-foreground"
                      >
                        模型步数回退值（1–100，仅未设全局步数时生效）
                      </label>
                      <input
                        id="llm-max-steps"
                        type="number"
                        min={1}
                        max={100}
                        step={1}
                        value={maxToolSteps}
                        onChange={(e) => {
                          setMaxToolSteps(e.target.value);
                          if (errors.max_tool_steps)
                            setErrors((p) => ({
                              ...p,
                              max_tool_steps: undefined,
                            }));
                        }}
                        data-testid="llm-input-max-steps"
                        className={cn(
                          "min-h-[44px] w-full rounded-lg border bg-background px-3 font-mono text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:min-h-[36px]",
                          errors.max_tool_steps
                            ? "border-rose-500"
                            : "border-input"
                        )}
                      />
                      {errors.max_tool_steps ? (
                        <p className="text-xs text-rose-400">
                          {errors.max_tool_steps}
                        </p>
                      ) : (
                        <p className="text-[11px] text-muted-foreground">
                          主交互会话优先使用「LLM 模型配置」底部的全局「最大执行步数（5 ~ 200）」；此项仅作历史模型兼容回退。
                        </p>
                      )}
                    </div>
                  </div>
                </div>
              )}
            </div>

            {/* 8. Default Toggle */}
            <label className="flex min-h-[44px] cursor-pointer items-center justify-between rounded-lg border border-border bg-background/60 px-3.5 py-2.5">
              <div>
                <div className="text-xs font-medium text-foreground">
                  设为默认模型
                </div>
                <div className="text-[11px] text-muted-foreground">
                  新建排障会话时默认使用此 LLM 配置
                </div>
              </div>
              <input
                type="checkbox"
                checked={isDefault}
                onChange={(e) => setIsDefault(e.target.checked)}
                data-testid="llm-input-default"
                className="h-4 w-4 rounded border-input accent-primary"
              />
            </label>

            {/* Test Result Feedback Banner */}
            {testResult && (
              <div
                data-testid="llm-test-feedback"
                className={cn(
                  "flex items-start gap-2.5 rounded-lg border px-3.5 py-2.5 text-xs",
                  testResult.ok
                    ? testResult.tool_calling_supported
                      ? "border-emerald-500/40 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300"
                      : "border-amber-500/40 bg-amber-500/10 text-amber-700 dark:text-amber-300"
                    : "border-rose-500/40 bg-rose-500/10 text-rose-700 dark:text-rose-300"
                )}
              >
                {testResult.ok ? (
                  testResult.tool_calling_supported ? (
                    <CheckCircle2 className="mt-0.5 h-4 w-4 shrink-0 text-emerald-400" />
                  ) : (
                    <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-400" />
                  )
                ) : (
                  <XCircle className="mt-0.5 h-4 w-4 shrink-0 text-rose-400" />
                )}
                <div className="min-w-0 space-y-0.5">
                  <div className="font-medium">
                    {testResult.ok
                      ? `连通成功 · 延迟 ${testResult.latency_ms} ms · ${
                          testResult.tool_calling_supported
                            ? "支持 Tool Calling"
                            : "不支持 Tool Calling"
                        }`
                      : `连通失败 · 延迟 ${testResult.latency_ms} ms`}
                  </div>
                  {testResult.message && (
                    <div className="break-words opacity-90">
                      {testResult.message}
                    </div>
                  )}
                </div>
              </div>
            )}

            {testError && (
              <div
                data-testid="llm-test-feedback"
                className="flex items-start gap-2.5 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-700 dark:text-rose-300"
              >
                <XCircle className="mt-0.5 h-4 w-4 shrink-0 text-rose-400" />
                <span className="break-words">{testError}</span>
              </div>
            )}
          </div>

          {/* Footer Actions */}
          <div className="flex flex-col gap-2 border-t border-border bg-card/95 px-4 py-3 sm:flex-row sm:items-center sm:justify-between sm:px-5">
            <Button
              type="button"
              variant="outline"
              onClick={() => void handleTestConnection()}
              disabled={testing || saving}
              data-testid="llm-modal-test-btn"
              className="min-h-[44px] w-full gap-1.5 sm:w-auto md:min-h-[36px]"
            >
              {testing ? (
                <Loader2 className="h-4 w-4 animate-spin" />
              ) : (
                <PlugZap className="h-4 w-4" />
              )}
              <span>测试连通性与 Tool Calling</span>
            </Button>

            <div className="flex items-center gap-2">
              <Button
                type="button"
                variant="outline"
                onClick={onClose}
                disabled={saving}
                className="min-h-[44px] flex-1 sm:flex-initial md:min-h-[36px]"
              >
                取消
              </Button>
              <Button
                type="submit"
                disabled={saving || crossOriginSaveBlocked}
                title={crossOriginGuard.blockReason ?? undefined}
                data-testid="llm-modal-save-btn"
                className="min-h-[44px] flex-1 gap-1.5 sm:flex-initial md:min-h-[36px]"
              >
                {saving && <Loader2 className="h-4 w-4 animate-spin" />}
                <span>{isEditing ? "保存更改" : "创建配置"}</span>
              </Button>
            </div>
          </div>
        </form>
      </div>
    </div>
  );
}
