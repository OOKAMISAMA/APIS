/**
 * Pure validation & normalization helpers for the Smart Auto Review settings form.
 *
 * Kept free of Vite `@/` runtime imports so Node's native test runner
 * (`node --test`) can execute unit tests directly.
 */

import type { AutoReviewConfig } from "@/lib/api";

export const AUTO_REVIEW_BOUNDS = {
  timeoutSec: { min: 3, max: 30, default: 10 },
  minConfidence: { min: 0.7, max: 0.99, default: 0.85, step: 0.01 },
  maxConcurrency: { min: 1, max: 5, default: 3 },
} as const;

export const DEFAULT_AUTO_REVIEW_CONFIG: AutoReviewConfig = {
  enabled: true,
  provider_id: "",
  model_id: "",
  timeout_sec: AUTO_REVIEW_BOUNDS.timeoutSec.default,
  min_confidence: AUTO_REVIEW_BOUNDS.minConfidence.default,
  max_concurrency: AUTO_REVIEW_BOUNDS.maxConcurrency.default,
};

export interface AutoReviewFormDraft {
  enabled: boolean;
  /** Empty string "" means "follow current session main model" */
  provider_id: string;
  model_id: string;
  timeout_sec: number | string;
  min_confidence: number | string;
  max_concurrency: number | string;
}

export interface AutoReviewFieldErrors {
  model?: string;
  timeout_sec?: string;
  min_confidence?: string;
  max_concurrency?: string;
}

function roundConfidence(val: number): number {
  return Math.round(val * 100) / 100;
}

export function normalizeAutoReviewConfig(
  raw?: Partial<AutoReviewConfig> | null
): AutoReviewConfig {
  const providerId = (raw?.provider_id ?? "").trim();
  const modelId = (raw?.model_id ?? "").trim();
  const hasIndependentModel = Boolean(providerId && modelId);

  const timeoutSec =
    typeof raw?.timeout_sec === "number" &&
    Number.isFinite(raw.timeout_sec) &&
    raw.timeout_sec >= AUTO_REVIEW_BOUNDS.timeoutSec.min &&
    raw.timeout_sec <= AUTO_REVIEW_BOUNDS.timeoutSec.max
      ? Math.round(raw.timeout_sec)
      : AUTO_REVIEW_BOUNDS.timeoutSec.default;

  const minConfidence =
    typeof raw?.min_confidence === "number" &&
    Number.isFinite(raw.min_confidence) &&
    raw.min_confidence >= AUTO_REVIEW_BOUNDS.minConfidence.min &&
    raw.min_confidence <= AUTO_REVIEW_BOUNDS.minConfidence.max
      ? roundConfidence(raw.min_confidence)
      : AUTO_REVIEW_BOUNDS.minConfidence.default;

  const maxConcurrency =
    typeof raw?.max_concurrency === "number" &&
    Number.isFinite(raw.max_concurrency) &&
    raw.max_concurrency >= AUTO_REVIEW_BOUNDS.maxConcurrency.min &&
    raw.max_concurrency <= AUTO_REVIEW_BOUNDS.maxConcurrency.max
      ? Math.round(raw.max_concurrency)
      : AUTO_REVIEW_BOUNDS.maxConcurrency.default;

  return {
    enabled:
      typeof raw?.enabled === "boolean"
        ? raw.enabled
        : DEFAULT_AUTO_REVIEW_CONFIG.enabled,
    provider_id: hasIndependentModel ? providerId : "",
    model_id: hasIndependentModel ? modelId : "",
    timeout_sec: timeoutSec,
    min_confidence: minConfidence,
    max_concurrency: maxConcurrency,
  };
}

export function isFollowSessionModelDraft(
  draft: Pick<AutoReviewFormDraft, "provider_id">
): boolean {
  return draft.provider_id.trim() === "";
}

/**
 * Validates the Auto Review form draft and returns a clean paired payload:
 * - Selecting "跟随当前会话主模型（默认）" (`provider_id === ""`) always submits
 *   paired empty `provider_id: ""` and `model_id: ""`.
 * - Selecting an independent Provider requires non-empty `model_id`.
 * - Validates `timeout_sec` (3..30), `min_confidence` (0.70..0.99),
 *   and `max_concurrency` (1..5).
 */
export function buildAutoReviewSubmitPayload(
  draft: AutoReviewFormDraft
):
  | { ok: true; payload: AutoReviewConfig }
  | { ok: false; errors: AutoReviewFieldErrors; firstError: string } {
  const errors: AutoReviewFieldErrors = {};

  const providerId = draft.provider_id.trim();
  const modelId = providerId ? draft.model_id.trim() : "";

  if (providerId && !modelId) {
    errors.model = "选择独立审查供应商时，必须填写或选择对应的 Model ID";
  }

  const parsedTimeout = Number(draft.timeout_sec);
  if (
    !Number.isFinite(parsedTimeout) ||
    !Number.isInteger(parsedTimeout) ||
    parsedTimeout < AUTO_REVIEW_BOUNDS.timeoutSec.min ||
    parsedTimeout > AUTO_REVIEW_BOUNDS.timeoutSec.max
  ) {
    errors.timeout_sec = `单次审查超时必须为 ${AUTO_REVIEW_BOUNDS.timeoutSec.min}～${AUTO_REVIEW_BOUNDS.timeoutSec.max} 之间的整数（秒）`;
  }

  const parsedConfidence = Number(draft.min_confidence);
  if (
    !Number.isFinite(parsedConfidence) ||
    parsedConfidence < AUTO_REVIEW_BOUNDS.minConfidence.min ||
    parsedConfidence > AUTO_REVIEW_BOUNDS.minConfidence.max
  ) {
    errors.min_confidence = `放行最低置信度必须在 ${AUTO_REVIEW_BOUNDS.minConfidence.min.toFixed(2)}～${AUTO_REVIEW_BOUNDS.minConfidence.max.toFixed(2)} 之间`;
  }

  const parsedConcurrency = Number(draft.max_concurrency);
  if (
    !Number.isFinite(parsedConcurrency) ||
    !Number.isInteger(parsedConcurrency) ||
    parsedConcurrency < AUTO_REVIEW_BOUNDS.maxConcurrency.min ||
    parsedConcurrency > AUTO_REVIEW_BOUNDS.maxConcurrency.max
  ) {
    errors.max_concurrency = `单会话最大并发审查数必须为 ${AUTO_REVIEW_BOUNDS.maxConcurrency.min}～${AUTO_REVIEW_BOUNDS.maxConcurrency.max} 之间的整数`;
  }

  const firstError =
    errors.model ||
    errors.timeout_sec ||
    errors.min_confidence ||
    errors.max_concurrency;

  if (firstError) {
    return { ok: false, errors, firstError };
  }

  return {
    ok: true,
    payload: {
      enabled: Boolean(draft.enabled),
      provider_id: providerId,
      model_id: modelId,
      timeout_sec: parsedTimeout,
      min_confidence: roundConfidence(parsedConfidence),
      max_concurrency: parsedConcurrency,
    },
  };
}

export function isAutoReviewDraftDirty(
  draft: AutoReviewFormDraft,
  baseline: AutoReviewConfig
): boolean {
  const providerId = draft.provider_id.trim();
  const modelId = providerId ? draft.model_id.trim() : "";
  return (
    Boolean(draft.enabled) !== Boolean(baseline.enabled) ||
    providerId !== baseline.provider_id ||
    modelId !== baseline.model_id ||
    Number(draft.timeout_sec) !== baseline.timeout_sec ||
    Math.abs(Number(draft.min_confidence) - baseline.min_confidence) > 1e-6 ||
    Number(draft.max_concurrency) !== baseline.max_concurrency
  );
}
