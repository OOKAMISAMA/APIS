package executor

import "testing"

// TestSecurityRegression_F03_LocalL3GuardAndEnvInjectionBlocked aggregates
// Audit 7.2 #6 (F-03): local Agent-side AST L3 catastrophic command blocking
// (including syntax errors, obfuscation, and NUL injection) plus blocking
// dangerous req.Env overrides (LD_PRELOAD, PATH, LD_*, BASH_FUNC_*).
func TestSecurityRegression_F03_LocalL3GuardAndEnvInjectionBlocked(t *testing.T) {
	t.Run("BlocksL3RedLineCommandsLocally", TestExecutorBlocksL3RedLineCommandsLocally)
	t.Run("BlocksSyntaxErrorsAndObfuscationLocally", TestExecutorBlocksSyntaxErrorsAndObfuscationLocally)
	t.Run("BuildEnvBlacklistAll15VarsLDPrefixAndNormalization", TestBuildEnvBlacklistAll15VarsLDPrefixAndNormalization)
	t.Run("SubprocessEnvBlacklistEffective", TestExecutorSubprocessEnvBlacklistEffective)
	t.Run("AllowsBenignL1AndL2Commands", TestExecutorAllowsBenignL1AndL2Commands)
}
