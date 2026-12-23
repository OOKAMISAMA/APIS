// Package mcp implements APIS's pure-Go Streamable HTTP Model Context Protocol
// (MCP) gateway and the shared headless external execution service backing both
// POST /api/v1/mcp and the isomorphic /api/v1/external/* REST endpoints.
//
// Security invariants enforced in this package:
//   - Every call requires an authenticated *store.ServiceToken injected by the
//     External Agent Domain middleware (never human Web JWT/Cookies).
//   - Tool visibility in tools/list is dynamically pruned by token capabilities
//     and max_risk_level and emitted in deterministic ASCII-ascending order.
//   - apis_exec_mutate unconditionally rejects tokens whose max_risk_level != L2
//     with RISK_CEILING_EXCEEDED before entering execbus (0 Hub dispatches).
//   - apis_search_history enforces strict multi-node subset isolation and never
//     exposes raw unfiltered session/hit counts (no existence oracle).
//   - approval_url is constructed exclusively from the trusted server base URL
//     resolver (never from unvalidated Host or X-Forwarded-Host headers).
package mcp
