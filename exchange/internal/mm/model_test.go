package mm

import (
	"math"
	"testing"

	"esm/exchange/pkg/types"
)

// The worked example in doc 5.3: RP=100, σ=4%, T−t=0.5, γ=0.3, q=+100 gives
// r = 100 − 0.024 = 99.976. The "≈0.3%" half spread is the order-flow term at
// a few trades an hour; κ=3 makes it 0.318, which rounds to the 99.7 / 100.3
// the text describes.
func TestDocExample(t *testing.T) {
	const rp types.Cents = 10000
	out := computeQuote(quoteInput{
		RP: rp, WeightRP: 0.7, WeightLast: 0.3,
		Q: 100, Gamma: 0.3, Sigma: 0.04, Tau: 0.5, Kappa: 3,
		MaxSpreadPct: 3, Tick: 1,
	})
	shift := 100 * 0.3 * 0.0016 * 0.5 // yuan, as written in the doc
	if got := out.Reservation / 100; math.Abs(got-(100-shift)) > 1e-9 {
		t.Fatalf("reservation = %.6f yuan, doc example is %.6f", got, 100-shift)
	}
	risk := 0.3 * 0.0016 * 0.5
	flow := 2 / 0.3 * math.Log(1+0.3/3)
	halfYuan := 0.5 * (risk + flow) // price is 100, so the scale factor is 1
	if math.Abs(out.HalfSpread/100-halfYuan) > 1e-9 {
		t.Fatalf("half spread = %.4f yuan, formula gives %.4f", out.HalfSpread/100, halfYuan)
	}
	if out.Capped {
		t.Fatal("the example spread is inside the 3% cap")
	}
	// 99.976 − 0.318 → 99.65; 99.976 + 0.318 → 100.30, rounded away.
	if out.Bid != 9965 || out.Ask != 10030 {
		t.Fatalf("bid/ask = %s/%s, want 99.65/100.30", out.Bid, out.Ask)
	}
}

func TestNoTradesSpreadsAtTheCap(t *testing.T) {
	out := computeQuote(quoteInput{
		RP: 10000, WeightRP: 0.7, WeightLast: 0.3,
		Gamma: 0.3, Sigma: 0.02, Tau: 1, Kappa: 0,
		MaxSpreadPct: 3, Tick: 1,
	})
	if !out.Capped {
		t.Fatal("with no trades the flow term is unbounded, so the spread cap binds")
	}
	if out.Bid != 9850 || out.Ask != 10150 {
		t.Fatalf("bid/ask = %s/%s, want 98.50/101.50 (±1.5%%)", out.Bid, out.Ask)
	}
	// (ask−bid)/mid = 3% exactly, which is the grade-B maximum.
	spread := float64(out.Ask-out.Bid) / (float64(out.Ask+out.Bid) / 2) * 100
	if math.Abs(spread-3) > 1e-9 {
		t.Fatalf("spread = %.4f%%", spread)
	}
}

func TestInventorySkewLowersTheQuote(t *testing.T) {
	base := quoteInput{
		RP: 10000, WeightRP: 0.7, WeightLast: 0.3,
		Gamma: 0.3, Sigma: 0.04, Tau: 0.5, Kappa: 3,
		MaxSpreadPct: 3, Tick: 1,
	}
	flat := computeQuote(base)
	base.Q = 100
	long := computeQuote(base)
	base.Q = -100
	short := computeQuote(base)
	if !(long.Bid < flat.Bid && long.Ask < flat.Ask) {
		t.Fatalf("extra inventory should lower both sides: flat %s/%s long %s/%s", flat.Bid, flat.Ask, long.Bid, long.Ask)
	}
	if !(short.Bid > flat.Bid && short.Ask > flat.Ask) {
		t.Fatalf("short inventory should raise both sides: flat %s/%s short %s/%s", flat.Bid, flat.Ask, short.Bid, short.Ask)
	}
}

func TestLastTradePullsTheMid(t *testing.T) {
	out := computeQuote(quoteInput{
		RP: 10000, Last: 11000, WeightRP: 0.7, WeightLast: 0.3,
		Gamma: 0.3, Sigma: 0.02, Tau: 0.5, Kappa: 10,
		MaxSpreadPct: 3, Tick: 1,
	})
	// m = 0.7×100 + 0.3×110 = 103.
	if math.Abs(out.Mid-10300) > 1e-9 {
		t.Fatalf("mid = %.2f cents", out.Mid)
	}
}

func TestQuoteTruncatedToTheBand(t *testing.T) {
	out := computeQuote(quoteInput{
		RP: 10000, WeightRP: 1, Gamma: 0.3, Sigma: 0.02, Tau: 1,
		MaxSpreadPct: 3, Tick: 1,
		Lo: 9990, Hi: 10010,
	})
	if out.Bid != 9990 || out.Ask != 10010 {
		t.Fatalf("bid/ask = %s/%s, want the band 99.90/100.10", out.Bid, out.Ask)
	}
}

func TestClosingLean(t *testing.T) {
	in := quoteInput{
		RP: 10000, WeightRP: 1, Q: 480, Limit: 480,
		Gamma: 0.3, Sigma: 0.04, Tau: 0.05, Kappa: 10,
		MaxSpreadPct: 5, Tick: 1,
	}
	open := computeQuote(in)
	in.CloseProgress = 1
	closing := computeQuote(in)
	// A full limit of extra inventory leans the reservation by one σ (4).
	if math.Abs((open.Reservation-closing.Reservation)/100-4) > 1e-9 {
		t.Fatalf("lean = %.4f yuan, want 4", (open.Reservation-closing.Reservation)/100)
	}
	if closing.Bid >= open.Bid {
		t.Fatal("the closing lean should lower the bid")
	}
}

func TestRealizedSigma(t *testing.T) {
	if got := realizedSigma(nil, 20, 0.02, 0.25); got != 0.02 {
		t.Fatalf("no history → floor, got %v", got)
	}
	// A 10% up and a 10% down: rms = 0.10, inside the band.
	closes := []types.Cents{10000, 11000, 10000}
	got := realizedSigma(closes, 20, 0.02, 0.25)
	want := math.Sqrt((math.Log(1.1)*math.Log(1.1) + math.Log(1.1)*math.Log(1.1)) / 2)
	if math.Abs(got-want) > 1e-12 {
		t.Fatalf("sigma = %v, want %v", got, want)
	}
	// A doubled price blows past the cap.
	if got := realizedSigma([]types.Cents{10000, 20000}, 20, 0.02, 0.25); got != 0.25 {
		t.Fatalf("cap: got %v", got)
	}
}
