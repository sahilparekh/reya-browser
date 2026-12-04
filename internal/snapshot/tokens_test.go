package snapshot

import "testing"

func TestEstimateTokensWeighsNonASCII(t *testing.T) {
	if got := EstimateTokens("abcdefghijkl"); got != 4 {
		t.Errorf("12 ASCII bytes = %d tokens, want 4", got)
	}
	if got := EstimateTokens("日本語のテキスト"); got < 8 {
		t.Errorf("8 CJK characters = %d tokens, want at least 8", got)
	}
	if got := EstimateTokens("Ünïcödé"); got <= EstimateTokens("Unicode") {
		t.Errorf("accented text (%d) should cost more than plain (%d)", got, EstimateTokens("Unicode"))
	}
}
