package main

import "testing"

// TestSecurityRegression_F02_AgentCLIPlaintextTransportBlocked aggregates the
// cmd/agent CLI portion of Audit 7.2 #2 (F-02): rejecting ws:// and http://
// by default and emitting a SECURITY AUDIT WARN when --allow-insecure-transport is set.
func TestSecurityRegression_F02_AgentCLIPlaintextTransportBlocked(t *testing.T) {
	t.Run("RejectsInsecureTransportByDefault", TestRunWithContext_RejectsInsecureTransportByDefault)
	t.Run("AllowInsecureTransportEmitsAuditWarn", TestRunWithContext_AllowInsecureTransportEmitsAuditWarn)
}

// TestSecurityRegression_F04_PrivateCAIsolationAndSPKIPinning aggregates
// Audit 7.2 #3 (F-04): isolating custom tls.ca_file from OS SystemCertPool
// and enforcing TLS SPKI SHA-256 pinning across certificate chains and client clones.
func TestSecurityRegression_F04_PrivateCAIsolationAndSPKIPinning(t *testing.T) {
	t.Run("PrivateCAIsolation", TestBuildTLSConfig_PrivateCAIsolation)
	t.Run("SPKIPinning", TestBuildTLSConfig_SPKIPinning)
	t.Run("InvalidSPKIPinRejected", TestBuildTLSConfig_InvalidSPKIPinRejected)
	t.Run("SPKIPin_Base64StartingWithSlash", TestParseSPKISHA256Pin_Base64StartingWithSlash)
	t.Run("SPKIPinPreservedAcrossClientClone", TestBuildTLSConfig_SPKIPinPreservedAcrossClientClone)
}

// TestSecurityRegression_F06_EnvOverrideBlockedAndImplicitProxyDisabled aggregates
// Audit 7.2 #5 (F-06): blocking ambient APIS_SERVER_URL / APIS_AGENT_CONFIG overrides
// and implicit HTTPS_PROXY/HTTP_PROXY routing by default.
func TestSecurityRegression_F06_EnvOverrideBlockedAndImplicitProxyDisabled(t *testing.T) {
	t.Run("EnvOverridesDisabledByDefault", TestLoadAgentConfig_EnvOverridesDisabledByDefault)
	t.Run("ConfigPathEnvOverrideGating", TestResolveAgentConfigPath_EnvOverrideGating)
	t.Run("RunWithContext_APISAgentConfigEnvOverrideGating", TestRunWithContext_APISAgentConfigEnvOverrideGating)
	t.Run("RunWithContext_DefaultBlocksEnvOverrideAndImplicitProxy", TestRunWithContext_DefaultBlocksEnvOverrideAndImplicitProxy)
}
