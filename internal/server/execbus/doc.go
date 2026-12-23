// Package execbus implements APIS's headless zero-trust external execution and
// out-of-band approval bus (Phase 1 / v1.8.0).
//
// Security and concurrency invariants enforced by this package:
//  1. Every external command is classified via guard.Evaluator (mvdan.cc/sh/v3/syntax AST);
//     L3 red-line commands are unconditionally blocked with zero exemptions.
//  2. apis_exec_readonly hard-locks execution to L1 regardless of token risk ceiling
//     or client_delegated policy.
//  3. External executions never read or inherit Web session auto_mode_until windows.
//  4. Out-of-band approval performs pure-CPU TOCTOU verification inside SQLite WithTx
//     (SHA-256 integrity, guard AST re-evaluation, policy checks alongside store token
//     revocation/expiry/scope checks) and dispatches to hub.Hub strictly after all
//     database transactions and in-memory mutexes are released.
//  5. All background goroutines (result collectors and TTL reaper) register on bgWG
//     inside b.mu while !b.closed to prevent Close/WaitGroup races.
package execbus
