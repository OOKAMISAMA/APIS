// Package l3 implements the stateless, deterministic Shell AST L3 catastrophic
// red-line guard backed by mvdan.cc/sh/v3/syntax (pure Go, zero CGO, no regular expressions).
//
// It serves as the Single Source of Truth shared by both the central server's
// full risk engine (internal/server/guard) and the managed node agent's local
// execution guard (internal/agent/executor).
package l3
