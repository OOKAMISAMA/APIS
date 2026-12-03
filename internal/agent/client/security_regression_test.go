package client

import "testing"

// TestSecurityRegression_F01_RogueServerMutualAuthAndExecSigning aggregates
// Audit 7.2 #1 (F-01): rogue WSS/LongPoll server impersonation rejection,
// zero plaintext node_secret/secret_hash leakage, and Ed25519 EXEC_REQ/EXEC_CANCEL/
// revocation verification & replay protection.
func TestSecurityRegression_F01_RogueServerMutualAuthAndExecSigning(t *testing.T) {
	t.Run("RogueWSSServer_RejectsHandshakeAndZeroPlaintextLeak", TestSecurity_RogueMockWSSServer_RejectsHandshakeAndZeroPlaintextLeak)
	t.Run("WSSServerAuthFailed_NeverFallsBackToLongPoll", TestSecurity_WSSServerAuthFailed_NeverFallsBackToLongPoll)
	t.Run("RogueLongPollServer_RejectsUnverifiedResponsesAndZeroPlaintextLeak", TestSecurity_RogueMockLongPollServer_RejectsUnverifiedResponsesAndZeroPlaintextLeak)
	t.Run("ExecSigning_ConfigValidation", TestSecurity_ExecSigning_ConfigValidation)
	t.Run("ExecSigning_NormalAndDualKeyRotation", TestSecurity_ExecSigning_NormalAndDualKeyRotation_WSSAndLongPoll)
	t.Run("ExecSigning_TamperCommandAndEnvRejected", TestSecurity_ExecSigning_TamperCommandAndEnvRejected_WSSAndLongPoll)
	t.Run("ExecSigning_ExpiredAndFutureTimestampRejected", TestSecurity_ExecSigning_ExpiredAndFutureTimestampRejected_WSSAndLongPoll)
	t.Run("ExecSigning_ReplayRejectedAndCacheBounded", TestSecurity_ExecSigning_ReplayRejectedAndCacheBounded_WSSAndLongPoll)
	t.Run("SignedRevocation_ValidExitsAndForgedRejected", TestSecurity_SignedRevocation_ValidExitsAndForgedRejected_WSSAndLongPoll)
}

// TestSecurityRegression_F02_PlaintextTransportBlocked aggregates
// Audit 7.2 #2 (F-02): default rejection of ws:// and http:// schemes in client.New,
// with explicit opt-in via AllowInsecureTransport.
func TestSecurityRegression_F02_PlaintextTransportBlocked(t *testing.T) {
	t.Run("InsecureTransportPolicy", TestInsecureTransportPolicy)
}

// TestSecurityRegression_F05_RedirectBlockedZeroSecretLeak aggregates
// Audit 7.2 #4 (F-05): blocking HTTP 302/307 redirects on GET /poll, POST /report,
// and WSS handshake with zero requests to redirect targets and zero credential leakage.
func TestSecurityRegression_F05_RedirectBlockedZeroSecretLeak(t *testing.T) {
	t.Run("CheckRedirectConfiguredForCustomRoundTripper", TestCheckRedirectConfiguredForCustomRoundTripper)
	t.Run("RedirectBlocked_NoFollowAndZeroSecretLeak", TestRedirectBlocked_NoFollowAndZeroSecretLeak)
}

// TestSecurityRegression_F06_ImplicitEnvProxyDisabled aggregates the transport
// portion of Audit 7.2 #5 (F-06): ignoring ambient HTTP_PROXY/HTTPS_PROXY/ALL_PROXY
// unless proxy_url is explicitly configured.
func TestSecurityRegression_F06_ImplicitEnvProxyDisabled(t *testing.T) {
	t.Run("DefaultTransport_DisablesImplicitEnvProxy", TestDefaultTransport_DisablesImplicitEnvProxy)
}
