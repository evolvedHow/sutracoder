package config

import "testing"

func TestNormalizeProviderAcceptsLegacyMarga(t *testing.T) {
	if got := NormalizeProvider("marga"); got != ProviderMarg {
		t.Fatalf("NormalizeProvider(marga) = %q, want %q", got, ProviderMarg)
	}
	if got := NormalizeProvider("openai"); got != ProviderOpenAI {
		t.Fatalf("NormalizeProvider(openai) = %q, want unchanged", got)
	}
}
