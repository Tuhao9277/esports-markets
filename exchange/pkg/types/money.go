// Package types holds the domain types shared by every exchange module.
// It is the Go side of the contracts in /contracts; change it only together
// with contracts/openapi.yaml and contracts/ws.md.
package types

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Cents is a price or a money amount in integer cents (1 积分 = 100 cents).
// Matching and ledger code must only use integer arithmetic on Cents.
// JSON form is a decimal string with exactly two decimals, e.g. "102.52".
type Cents int64

// Qty is a number of shares (lot size 1).
type Qty int64

func (c Cents) String() string {
	sign := ""
	v := int64(c)
	if v < 0 {
		sign = "-"
		v = -v
	}
	return fmt.Sprintf("%s%d.%02d", sign, v/100, v%100)
}

func (c Cents) Float() float64 { return float64(c) / 100 }

func (c Cents) MarshalJSON() ([]byte, error) {
	return []byte(`"` + c.String() + `"`), nil
}

func (c *Cents) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return errors.New(`price/amount must be a decimal string like "102.52"`)
	}
	v, err := ParseCents(s[1 : len(s)-1])
	if err != nil {
		return err
	}
	*c = v
	return nil
}

// ParseCents parses "102.52", "102.5" or "102". More than two decimals is an error.
func ParseCents(s string) (Cents, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("empty amount")
	}
	neg := false
	if s[0] == '-' {
		neg = true
		s = s[1:]
	}
	intPart, frac, _ := strings.Cut(s, ".")
	if len(frac) > 2 {
		return 0, fmt.Errorf("amount %q has more than 2 decimals", s)
	}
	for len(frac) < 2 {
		frac += "0"
	}
	if intPart == "" {
		intPart = "0"
	}
	i, err := strconv.ParseInt(intPart, 10, 64)
	if err != nil || i < 0 {
		return 0, fmt.Errorf("invalid amount %q", s)
	}
	f, err := strconv.ParseInt(frac, 10, 64)
	if err != nil || f < 0 {
		return 0, fmt.Errorf("invalid amount %q", s)
	}
	v := i*100 + f
	if neg {
		v = -v
	}
	return Cents(v), nil
}

// CentsFromFloat rounds half away from zero to the tick. Only for values that
// originate outside the matching path (RP from settlement, display).
func CentsFromFloat(f float64) Cents {
	return Cents(math.Round(f * 100))
}

// Amount is price × qty in cents.
func Amount(price Cents, qty Qty) Cents { return Cents(int64(price) * int64(qty)) }

// MulPPM returns amount × ppm / 1e6, rounded half up (integer arithmetic).
func MulPPM(amount Cents, ppm int64) Cents {
	return Cents((int64(amount)*ppm + 500_000) / 1_000_000)
}

// Fee returns the trading fee for one side of a fill:
// amount × ratePPM, with a floor of minFee (doc 4.1: 0.05%, min 0.01).
func Fee(amount Cents, ratePPM int64, minFee Cents) Cents {
	f := MulPPM(amount, ratePPM)
	if f < minFee {
		f = minFee
	}
	return f
}

// PriceBand returns [rp×(1−pct%), rp×(1+pct%)] rounded inward to the tick,
// so both bounds are always inside the allowed band.
func PriceBand(rp Cents, pct int64) (low, high Cents) {
	low = Cents((int64(rp)*(100-pct) + 99) / 100)
	high = Cents(int64(rp) * (100 + pct) / 100)
	return low, high
}
