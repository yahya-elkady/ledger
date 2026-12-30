package handlers

import "testing"

func TestProcessorChargeKey(t *testing.T) {
	base := processorChargeKey("m1", "test", "k")
	if base != processorChargeKey("m1", "test", "k") {
		t.Error("the same request must always give the same key")
	}
	if n := len(base); n == 0 || n > 50 {
		t.Errorf("key length = %d, want 1-50 (Plaid's limit)", n)
	}
	for name, other := range map[string]string{
		"merchant": processorChargeKey("m2", "test", "k"),
		"mode":     processorChargeKey("m1", "live", "k"),
		"key":      processorChargeKey("m1", "test", "k2"),
	} {
		if other == base {
			t.Errorf("a different %s must give a different key", name)
		}
	}
}
