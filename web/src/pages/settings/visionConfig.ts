import type {
  ProviderExtraConfig,
  ProviderType,
  RecommendedModelDTO,
} from "@/lib/api";

export type VisionOverrideMode = "auto" | "force_on" | "force_off";

export const VISION_OVERRIDE_OPTIONS: Array<{
  value: VisionOverrideMode;
  label: string;
  description: string;
}> = [
  {
    value: "auto",
    label: "自动识别",
    description: "按内置模型目录自动判断是否支持视觉输入",
  },
  {
    value: "force_on",
    label: "强制开启",
    description: "手动标记支持图片输入（适用于自定义模型名或中转别名）",
  },
  {
    value: "force_off",
    label: "强制关闭",
    description: "禁止当前配置上传图片，历史图片自动降级为文本占位",
  },
];

export function visionOverrideToMode(
  override: boolean | null | undefined
): VisionOverrideMode {
  if (override === true) return "force_on";
  if (override === false) return "force_off";
  return "auto";
}

export function visionModeToOverride(mode: VisionOverrideMode): boolean | null {
  if (mode === "force_on") return true;
  if (mode === "force_off") return false;
  return null;
}

/**
 * Serializes the tri-state vision toggle into both `extra_config` and
 * `supports_vision_override` so create and update requests cleanly persist
 * `null` (auto), `true` (force_on), or `false` (force_off) on the backend.
 */
export function serializeVisionOverrideForProviderPayload(
  mode: VisionOverrideMode,
  extraConfig: ProviderExtraConfig
): {
  extra_config: ProviderExtraConfig;
  supports_vision_override: boolean | null;
} {
  const nextExtra: ProviderExtraConfig = { ...extraConfig };
  const override = visionModeToOverride(mode);
  if (override === null) {
    delete nextExtra.supports_vision;
  } else {
    nextExtra.supports_vision = override;
  }
  return {
    extra_config: nextExtra,
    supports_vision_override: override,
  };
}

function isNonVisionSpecializedModel(m: string): boolean {
  return (
    m.includes("embedding") ||
    m.includes("embed-") ||
    m.startsWith("whisper") ||
    m.startsWith("tts-") ||
    m.includes("moderation") ||
    m.startsWith("dall-e") ||
    m.startsWith("aqa")
  );
}

function detectAnthropicVision(m: string): boolean {
  if (
    m.startsWith("claude-2") ||
    m.startsWith("claude-instant") ||
    m.startsWith("claude-1")
  ) {
    return false;
  }
  return (
    m.startsWith("claude-3-") ||
    m.startsWith("claude-3.5-") ||
    m.startsWith("claude-3.7-") ||
    m.startsWith("claude-4") ||
    m.startsWith("claude-5") ||
    m.startsWith("claude-sonnet-") ||
    m.startsWith("claude-opus-") ||
    m.startsWith("claude-haiku-")
  );
}

function detectGeminiVision(m: string): boolean {
  if (m.startsWith("text-embedding") || m.includes("embedding")) {
    return false;
  }
  return (
    m.startsWith("gemini-1.5-") ||
    m.startsWith("gemini-2.") ||
    m.startsWith("gemini-2-") ||
    m.startsWith("gemini-3.") ||
    m.startsWith("gemini-3-") ||
    m.startsWith("gemini-4.") ||
    m.startsWith("gemini-4-") ||
    m.startsWith("gemini-pro-vision")
  );
}

function detectOpenSourceVLModel(m: string): boolean {
  if (
    m.startsWith("qwen") &&
    (m.includes("-vl") ||
      m.includes("2.5vl") ||
      m.includes("3vl") ||
      m.includes("2vl"))
  ) {
    return true;
  }
  if (
    m.startsWith("glm-4v") ||
    m.startsWith("glm-4.5v") ||
    m.startsWith("glm-4.6v") ||
    m.startsWith("kimi-vl") ||
    m.startsWith("kimi-k2.5") ||
    m.startsWith("internvl") ||
    m.startsWith("pixtral") ||
    m.startsWith("gemma-3") ||
    m.startsWith("gemma3") ||
    m.startsWith("minicpm-v") ||
    m.startsWith("llama-4") ||
    m.startsWith("llama4")
  ) {
    return true;
  }
  if (
    (m.startsWith("llama-3.2") || m.startsWith("llama3.2")) &&
    m.includes("vision")
  ) {
    return true;
  }
  return false;
}

function detectOpenAICompatVision(m: string): boolean {
  if (
    m.startsWith("gpt-3.5") ||
    m === "o1-mini" ||
    m.startsWith("o1-mini-") ||
    m === "o1-preview" ||
    m.startsWith("o1-preview-") ||
    m.startsWith("deepseek-") ||
    m.startsWith("qwen3-coder")
  ) {
    return false;
  }
  if (
    m.startsWith("gpt-4o") ||
    m.startsWith("chatgpt-4o") ||
    m.startsWith("gpt-4.1") ||
    m.startsWith("gpt-4.5") ||
    m.startsWith("gpt-5") ||
    m.startsWith("gpt-6") ||
    m === "o1" ||
    m.startsWith("o1-") ||
    m === "o3" ||
    m.startsWith("o3-") ||
    m === "o4-mini" ||
    m.startsWith("o4-mini-") ||
    m.startsWith("gpt-4-turbo") ||
    m.startsWith("gpt-4-vision") ||
    m.startsWith("gpt-4-1106-vision")
  ) {
    return true;
  }
  if (detectAnthropicVision(m) || detectGeminiVision(m)) {
    return true;
  }
  return detectOpenSourceVLModel(m);
}

function detectCodexVision(m: string): boolean {
  if (
    m.startsWith("gpt-3.5") ||
    m === "o1-mini" ||
    m.startsWith("o1-mini-") ||
    m === "o1-preview" ||
    m.startsWith("o1-preview-") ||
    m.startsWith("code-davinci") ||
    m.startsWith("text-davinci")
  ) {
    return false;
  }
  return (
    m.startsWith("gpt-5") || m.startsWith("gpt-6") || m.startsWith("codex-mini")
  );
}

function detectOpenCodeGoVision(m: string): boolean {
  if (
    m.startsWith("deepseek-") ||
    m.startsWith("glm-5") ||
    m.startsWith("minimax-m2.") ||
    m.startsWith("mimo-v2-") ||
    m.startsWith("qwen3.5-plus") ||
    m.startsWith("qwen3.6-plus")
  ) {
    return false;
  }
  if (m === "kimi-k2.5" || m.startsWith("kimi-k2.5-")) {
    return true;
  }
  if (detectAnthropicVision(m) || detectGeminiVision(m)) {
    return true;
  }
  if (
    m.startsWith("gpt-4o") ||
    m.startsWith("gpt-4.1") ||
    m.startsWith("gpt-4.5") ||
    m.startsWith("gpt-5") ||
    m.startsWith("gpt-6") ||
    m === "o3" ||
    m.startsWith("o3-") ||
    m === "o4-mini" ||
    m.startsWith("o4-mini-")
  ) {
    return true;
  }
  return detectOpenSourceVLModel(m);
}

function detectOllamaVision(rawModel: string, baseModel: string): boolean {
  const colonIdx = baseModel.indexOf(":");
  const nameOnly = colonIdx >= 0 ? baseModel.slice(0, colonIdx) : baseModel;
  const visionSubstrings = [
    "-vl",
    "qwen2.5vl",
    "qwen3vl",
    "qwen2vl",
    "llava",
    "bakllava",
    "moondream",
    "minicpm-v",
    "llama3.2-vision",
    "llama-3.2-vision",
    "llama4",
    "llama-4",
    "gemma3",
    "gemma-3",
    "pixtral",
    "mistral-small3.1",
    "mistral-small-3.1",
    "internvl",
  ];
  return visionSubstrings.some(
    (sub) => nameOnly.includes(sub) || rawModel.includes(sub)
  );
}

/**
 * Mirrors backend `providers.DetectSupportsVision` deterministically so the
 * settings modal can display an accurate live auto-detection badge while typing.
 */
export function detectModelSupportsVision(
  providerType: ProviderType | string,
  modelId: string,
  recommendedModels?: ReadonlyArray<RecommendedModelDTO>
): boolean {
  const trimmedModel = modelId.trim();
  if (!trimmedModel) return false;

  const rawLower = trimmedModel.toLowerCase();
  if (recommendedModels && recommendedModels.length > 0) {
    const matched = recommendedModels.find(
      (item) => item.id.trim().toLowerCase() === rawLower
    );
    if (matched && typeof matched.supports_vision === "boolean") {
      return matched.supports_vision;
    }
  }

  const pt = String(providerType || "").trim().toLowerCase();
  const slashIdx = rawLower.lastIndexOf("/");
  const baseModel =
    slashIdx >= 0 && slashIdx + 1 < rawLower.length
      ? rawLower.slice(slashIdx + 1)
      : rawLower;

  if (isNonVisionSpecializedModel(baseModel)) {
    return false;
  }

  switch (pt) {
    case "openai":
    case "openai_responses":
    case "openai_compatible":
    case "openai_chat":
      return detectOpenAICompatVision(baseModel);
    case "codex":
    case "openai_codex":
      return detectCodexVision(baseModel);
    case "claude":
    case "anthropic":
    case "anthropic_messages":
      return detectAnthropicVision(baseModel);
    case "gemini":
    case "gemini_generate":
      return detectGeminiVision(baseModel);
    case "deepseek":
      return false;
    case "opencode_go":
      return detectOpenCodeGoVision(baseModel);
    case "ollama_pro":
    case "ollama":
    case "ollama_chat":
      return detectOllamaVision(rawLower, baseModel);
    default:
      return false;
  }
}

export function resolveEffectiveVisionStatus(params: {
  mode: VisionOverrideMode;
  providerType: ProviderType | string;
  modelId: string;
  recommendedModels?: ReadonlyArray<RecommendedModelDTO>;
  serverDetected?: boolean;
  matchesSavedModel?: boolean;
}): {
  detected: boolean;
  effective: boolean;
} {
  const detected =
    params.matchesSavedModel && typeof params.serverDetected === "boolean"
      ? params.serverDetected
      : detectModelSupportsVision(
          params.providerType,
          params.modelId,
          params.recommendedModels
        );

  if (params.mode === "force_on") {
    return { detected, effective: true };
  }
  if (params.mode === "force_off") {
    return { detected, effective: false };
  }
  return { detected, effective: detected };
}
