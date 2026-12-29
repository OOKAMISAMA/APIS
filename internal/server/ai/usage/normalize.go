package usage

import (
	"math"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
)

// NormalizedUsage holds orthogonally normalized, non-negative token counts that
// strictly satisfy:
//
//	TotalInput  = UncachedInput + CacheRead + CacheWrite
//	0 <= Reasoning <= Output
//	TotalTokens = TotalInput + Output
//	AffinityHit = CacheRead > 0
type NormalizedUsage struct {
	UncachedInput int
	CacheRead     int
	CacheWrite    int
	Output        int
	Reasoning     int
	TotalInput    int
	TotalTokens   int
	AffinityHit   bool
}

func saturatingAddInt(a, b int) int {
	if a <= 0 {
		return b
	}
	if b <= 0 {
		return a
	}
	if a > math.MaxInt-b {
		return math.MaxInt
	}
	return a + b
}

// NormalizeUsage enforces orthogonal non-negative token accounting across all
// 5 Wire protocols, clamping negative inputs to zero, clamping reasoning to
// output, and recomputing TotalInput and TotalTokens with overflow-safe
// saturating arithmetic without trusting raw.TotalTokens.
func NormalizeUsage(raw *wire.TokenUsage) NormalizedUsage {
	if raw == nil {
		return NormalizedUsage{}
	}
	clamp0 := func(v int) int {
		if v < 0 {
			return 0
		}
		return v
	}

	uncached := clamp0(raw.InputTokens)
	cacheRead := clamp0(raw.CacheReadTokens)
	cacheWrite := clamp0(raw.CacheWriteTokens)
	output := clamp0(raw.OutputTokens)
	reasoning := clamp0(raw.ReasoningTokens)
	if reasoning > output {
		reasoning = output
	}

	totalInput := saturatingAddInt(saturatingAddInt(uncached, cacheRead), cacheWrite)
	return NormalizedUsage{
		UncachedInput: uncached,
		CacheRead:     cacheRead,
		CacheWrite:    cacheWrite,
		Output:        output,
		Reasoning:     reasoning,
		TotalInput:    totalInput,
		TotalTokens:   saturatingAddInt(totalInput, output),
		AffinityHit:   cacheRead > 0,
	}
}
