// Package cron implements APIS's zero-dependency 5-field Cron parser (with
// embedded stdlib time/tzdata) and scheduled L1 read-only triage scheduler
// (Phase 3A / v1.10.0).
//
// Core security and operational invariants:
//   - Zero third-party dependencies: standard 5-field Cron parsing and IANA
//     timezone resolution rely strictly on the Go standard library (`time/tzdata`).
//   - Hard 15-minute minimum cadence: any expression whose next 10 consecutive
//     triggers include an adjacent gap < 15 minutes is deterministically rejected.
//   - L1-only read-only execution: scheduled runs always execute through
//     triage.Engine with OriginCronTriage (never L2/L3, never auto-remediation).
//   - Single source of truth for low-priority slots: triage.Engine.prepareRun
//     calls Limiter.TryAcquireCron (globalUsed < 3 && cronUsed < 1); Scheduler
//     never double-acquires slots and maps ErrCronConcurrencyDeferred to
//     last_run_status="skipped_busy" without tripping the failure circuit breaker.
//   - Single-flight anti-reentrancy, all-offline 0-LLM short-circuit, consecutive
//     5-failure auto-pause circuit breaker, optional Critical-only read-only
//     auto-handoff (0 AI inference), hourly healthy-run GC, panic recovery, and
//     lock-free I/O with leak-free graceful shutdown.
package cron
