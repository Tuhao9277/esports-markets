package mm

import (
	"math"

	"esm/exchange/pkg/types"
)

// quoteInput is everything the Avellaneda-Stoikov model needs (doc 5.3).
type quoteInput struct {
	RP   types.Cents
	Last types.Cents // last trade price of the current session; 0 if none
	// Q is inventory − target, in shares.
	Q float64
	// Limit is the inventory deviation limit in shares; scales the closing skew.
	Limit float64

	WeightRP, WeightLast float64
	Gamma                float64
	Sigma                float64 // daily volatility as a fraction, already floored/capped
	Tau                  float64 // T−t: share of the session's trading time left, 0..1
	Kappa                float64 // trades in the kappa window
	MaxSpreadPct         float64 // cap on (ask−bid)/mid, in percent

	// CloseProgress is 0 outside the neutralization window and rises to 1 at
	// the close (doc 5.4 日内目标).
	CloseProgress float64

	Tick   types.Cents
	Lo, Hi types.Cents // price band; 0 = unbounded on that side
}

type quoteOutput struct {
	Mid         float64 // m_t, cents
	Reservation float64 // r_t, cents
	HalfSpread  float64 // δ_t/2 after the cap, cents
	Capped      bool    // the spread cap was binding
	Bid, Ask    types.Cents
}

// computeQuote evaluates
//
//	m = wRP·RP + wLast·P_last
//	r = m − q·γ·σ²·(T−t)
//	δ/2 = ½[γσ²(T−t) + (2/γ)·ln(1+γ/κ)]
//
// The doc's worked example (RP=100, q=+100, γ=0.3, σ=4%, T−t=0.5 → r=99.98,
// half spread ≈ 0.3%) gives the offsets in points at a price of 100, i.e. in
// percent of the price. They are therefore scaled by m/100 so the spread stays
// the same percentage at any price level.
func computeQuote(in quoteInput) quoteOutput {
	tick := float64(in.Tick)
	if tick <= 0 {
		tick = 1
	}
	rp := float64(in.RP)
	m := rp
	if in.Last > 0 && in.WeightLast > 0 {
		m = (in.WeightRP*rp + in.WeightLast*float64(in.Last)) / (in.WeightRP + in.WeightLast)
	}
	scale := m / 100

	risk := in.Gamma * in.Sigma * in.Sigma * in.Tau
	r := m - in.Q*risk*scale

	// Closing neutralization: lean the reservation price against the
	// inventory by up to one daily σ at the limit, growing through the window.
	if in.CloseProgress > 0 && in.Limit > 0 {
		lean := math.Max(-1, math.Min(1, in.Q/in.Limit))
		r -= lean * in.Sigma * math.Min(1, in.CloseProgress) * m
	}

	flow := math.Inf(1)
	if in.Kappa > 0 {
		flow = 2 / in.Gamma * math.Log(1+in.Gamma/in.Kappa)
	}
	half := 0.5 * (risk + flow) * scale

	out := quoteOutput{Mid: m, Reservation: r}
	halfCap := in.MaxSpreadPct / 100 * r / 2
	if half > halfCap {
		half, out.Capped = halfCap, true
	}
	out.HalfSpread = half

	// Round away from the reservation price, unless that would breach the
	// spread cap, in which case round toward it.
	bid := math.Floor((r-half)/tick+1e-9) * tick
	ask := math.Ceil((r+half)/tick-1e-9) * tick
	if ask-bid > 2*halfCap+1e-9 {
		bid = math.Ceil((r-half)/tick-1e-9) * tick
		ask = math.Floor((r+half)/tick+1e-9) * tick
	}
	// The cap is on (ask−bid)/mid of the rounded quote, whose mid can sit
	// half a tick off r.
	for ask-bid > tick && (ask-bid)*100 > in.MaxSpreadPct*(ask+bid)/2+1e-9 {
		if r-bid >= ask-r {
			bid += tick
		} else {
			ask -= tick
		}
	}
	if ask-bid < tick {
		bid = math.Floor(r/tick+1e-9) * tick
		ask = bid + tick
	}

	lo, hi := float64(in.Lo), float64(in.Hi)
	if lo > 0 {
		lo = math.Ceil(lo/tick-1e-9) * tick
		bid, ask = math.Max(bid, lo), math.Max(ask, lo)
	}
	if hi > 0 {
		hi = math.Floor(hi/tick+1e-9) * tick
		bid, ask = math.Min(bid, hi), math.Min(ask, hi)
	}
	if ask-bid < tick {
		if hi > 0 && ask >= hi {
			bid = ask - tick
		} else {
			ask = bid + tick
		}
	}
	out.Bid, out.Ask = types.Cents(math.Round(bid)), types.Cents(math.Round(ask))
	return out
}

// realizedSigma is the root mean square of daily log returns over the last
// `window` returns of closes (oldest first), clamped to [floor, cap]. With no
// return to measure it is the floor.
func realizedSigma(closes []types.Cents, window int, floor, cap float64) float64 {
	var sum float64
	n := 0
	for i := len(closes) - 1; i >= 1 && (window <= 0 || n < window); i-- {
		if closes[i] <= 0 || closes[i-1] <= 0 {
			continue
		}
		r := math.Log(float64(closes[i]) / float64(closes[i-1]))
		sum += r * r
		n++
	}
	sigma := floor
	if n > 0 {
		sigma = math.Sqrt(sum / float64(n))
	}
	return math.Max(floor, math.Min(cap, sigma))
}
