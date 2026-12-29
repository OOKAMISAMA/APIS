/**
 * Typed client for all 10 read-only Usage Analytics endpoints under /api/v1/usage/*.
 *
 * Every function accepts an optional AbortSignal so callers can deterministically
 * cancel in-flight requests when filters, origin, or tabs change.
 */

import {
  api,
  type TokenUsageBreakdownItemDTO,
  type TokenUsageBreakdownQuery,
  type TokenUsageBreakdownResponse,
  type TokenUsageDailyPointDTO,
  type TokenUsageDailyQuery,
  type TokenUsageDailyResponse,
  type TokenUsageSummaryQuery,
  type TokenUsageSummaryResponse,
  type TokenUsageTopSessionAnalyticsDTO,
  type TokenUsageTopSessionsQuery,
  type TokenUsageTopSessionsResponse,
  type ToolGuardFunnelResponse,
  type ToolTopCommandDTO,
  type ToolTopCommandsResponse,
  type ToolTopErrorDTO,
  type ToolTopErrorsResponse,
  type ToolTopNodeDTO,
  type ToolTopNodesResponse,
  type ToolUsageCategory,
  type ToolUsageDailyPointDTO,
  type ToolUsageDailyResponse,
  type ToolUsageQuery,
  type ToolUsageSummaryResponse,
  type ToolUsageTopQuery,
  type UsageBreakdownGroupBy,
  type UsageOrigin,
  type UsageWindowPreset,
} from "@/lib/api";

export type {
  TokenUsageBreakdownItemDTO,
  TokenUsageBreakdownQuery,
  TokenUsageBreakdownResponse,
  TokenUsageDailyPointDTO,
  TokenUsageDailyQuery,
  TokenUsageDailyResponse,
  TokenUsageSummaryQuery,
  TokenUsageSummaryResponse,
  TokenUsageTopSessionAnalyticsDTO,
  TokenUsageTopSessionsQuery,
  TokenUsageTopSessionsResponse,
  ToolGuardFunnelResponse,
  ToolTopCommandDTO,
  ToolTopCommandsResponse,
  ToolTopErrorDTO,
  ToolTopErrorsResponse,
  ToolTopNodeDTO,
  ToolTopNodesResponse,
  ToolUsageCategory,
  ToolUsageDailyPointDTO,
  ToolUsageDailyResponse,
  ToolUsageQuery,
  ToolUsageSummaryResponse,
  ToolUsageTopQuery,
  UsageBreakdownGroupBy,
  UsageOrigin,
  UsageWindowPreset,
};

export function fetchUsageSummary(
  query?: TokenUsageSummaryQuery,
  signal?: AbortSignal
): Promise<TokenUsageSummaryResponse> {
  return api.usage.getSummary(query, signal);
}

export function fetchUsageDaily(
  query?: TokenUsageDailyQuery,
  signal?: AbortSignal
): Promise<TokenUsageDailyResponse> {
  return api.usage.getDaily(query, signal);
}

export function fetchUsageBreakdown(
  query?: TokenUsageBreakdownQuery,
  signal?: AbortSignal
): Promise<TokenUsageBreakdownResponse> {
  return api.usage.getBreakdown(query, signal);
}

export function fetchUsageTopSessions(
  query?: TokenUsageTopSessionsQuery,
  signal?: AbortSignal
): Promise<TokenUsageTopSessionsResponse> {
  return api.usage.getTopSessions(query, signal);
}

export function fetchToolUsageSummary(
  query?: ToolUsageQuery,
  signal?: AbortSignal
): Promise<ToolUsageSummaryResponse> {
  return api.usage.getToolsSummary(query, signal);
}

export function fetchToolUsageDaily(
  query?: ToolUsageQuery,
  signal?: AbortSignal
): Promise<ToolUsageDailyResponse> {
  return api.usage.getToolsDaily(query, signal);
}

export function fetchToolGuardFunnel(
  query?: ToolUsageQuery,
  signal?: AbortSignal
): Promise<ToolGuardFunnelResponse> {
  return api.usage.getToolsGuardFunnel(query, signal);
}

export function fetchToolTopCommands(
  query?: ToolUsageTopQuery,
  signal?: AbortSignal
): Promise<ToolTopCommandsResponse> {
  return api.usage.getToolsTopCommands(query, signal);
}

export function fetchToolTopErrors(
  query?: ToolUsageTopQuery,
  signal?: AbortSignal
): Promise<ToolTopErrorsResponse> {
  return api.usage.getToolsTopErrors(query, signal);
}

export function fetchToolTopNodes(
  query?: ToolUsageTopQuery,
  signal?: AbortSignal
): Promise<ToolTopNodesResponse> {
  return api.usage.getToolsTopNodes(query, signal);
}

export const usageApi = {
  getSummary: fetchUsageSummary,
  getDaily: fetchUsageDaily,
  getBreakdown: fetchUsageBreakdown,
  getTopSessions: fetchUsageTopSessions,
  getToolsSummary: fetchToolUsageSummary,
  getToolsDaily: fetchToolUsageDaily,
  getToolsGuardFunnel: fetchToolGuardFunnel,
  getToolsTopCommands: fetchToolTopCommands,
  getToolsTopErrors: fetchToolTopErrors,
  getToolsTopNodes: fetchToolTopNodes,
} as const;
