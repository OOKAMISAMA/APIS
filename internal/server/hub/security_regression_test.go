package hub_test

import "testing"

// TestSecurityRegression_F01_HubMutualAuthAndAntiReplay aggregates the Hub-side
// security checks for Audit 7.2 #1 (F-01): rejecting deprecated plaintext WSS/LongPoll
// authentication and enforcing LongPoll HMAC anti-replay, clock-skew, and query checks.
func TestSecurityRegression_F01_HubMutualAuthAndAntiReplay(t *testing.T) {
	t.Run("RejectsLegacyPlaintextAuthOnWSSAndLongPoll", TestHubSecurity_RejectsLegacyPlaintextAuthOnWSSAndLongPoll)
	t.Run("LongPollAntiReplayClockSkewAndQueryRejection", TestHubSecurity_LongPollAntiReplayClockSkewAndQueryRejection)
}
