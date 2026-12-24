// Package triage implements APIS's unified headless L1 read-only autonomous
// troubleshooting kernel (Phase 2B / v1.9.0).
//
// It powers both Workbench parallel subagents (origin: web_subagent) and
// external DSH/agent delegated triage (origins: external_mcp_triage,
// external_rest_triage) while strictly enforcing hard security invariants:
//
//   - L1-only read-only lock: every command is evaluated via guard.Evaluator
//     and any non-L1 verdict (L2, L3, AST parse error, empty/invalid input) is
//     hard-blocked and persisted to triage_executions without ever touching Hub.
//   - Hot scope re-check: every command dispatch re-validates node membership
//     and token liveness via ScopeChecker immediately prior to execution.
//   - Anti-recursion: the internal tool set only exposes execute_command and
//     (when enabled Ops Skills exist) load_skill; spawn_readonly_subagent is
//     never registered.
//   - Hard resource budgets: non-blocking atomic concurrency caps (3 per parent
//     session, 2 per service token, 4 global), bounded step/time budgets with
//     graceful wrap-up (partial status), 64 KiB persisted output cap, and 8 KiB
//     UTF-8 summary cap.
//   - Cancel cascade & panic recovery: cancellation propagates immediately to
//     remote PGIDs via Hub CancelCommand, terminal persistence uses a detached
//     short-timeout context, and all execution goroutines recover panics safely.
//
// Dependency boundary: package triage may import internal/protocol,
// internal/server/ai (and ai/wire), internal/server/guard, internal/server/hub,
// internal/server/skills, and internal/server/store, but is never imported by
// store, skills, guard, or hub.
package triage
