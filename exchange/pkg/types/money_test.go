package types

import (
	"encoding/json"
	"testing"
)

func TestCentsJSONRoundTrip(t *testing.T) {
	var v struct {
		P Cents `json:"p"`
	}
	if err := json.Unmarshal([]byte(`{"p":"102.52"}`), &v); err != nil || v.P != 10252 {
		t.Fatalf("got %v, %v", v.P, err)
	}
	b, _ := json.Marshal(v)
	if string(b) != `{"p":"102.52"}` {
		t.Fatalf("marshal = %s", b)
	}
	if err := json.Unmarshal([]byte(`{"p":102.52}`), &v); err == nil {
		t.Fatal("bare numbers must be rejected")
	}
	if _, err := ParseCents("1.005"); err == nil {
		t.Fatal("three decimals must be rejected")
	}
	if c, _ := ParseCents("-0.5"); c != -50 {
		t.Fatalf("got %d", c)
	}
}

func TestFeeAndBand(t *testing.T) {
	// 0.05% of 100.00 × 3 = 0.15; floor of 0.01 applies to tiny fills.
	if f := Fee(Amount(10000, 3), 500, 1); f != 15 {
		t.Fatalf("fee = %d", f)
	}
	if f := Fee(Amount(100, 1), 500, 1); f != 1 {
		t.Fatalf("min fee = %d", f)
	}
	lo, hi := PriceBand(10252, 20)
	// 102.52 × 0.8 = 82.016 → 82.02 (rounded inward); × 1.2 = 123.024 → 123.02.
	if lo != 8202 || hi != 12302 {
		t.Fatalf("band = %d..%d", lo, hi)
	}
}
