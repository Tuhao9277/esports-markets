package mm

import (
	"testing"
	"time"

	"esm/exchange/internal/config"
	"esm/exchange/pkg/types"
)

func TestMarketMakerConfig(t *testing.T) {
	p, cal, maxOrder, err := loadSettings(testConfigDir(t))
	if err != nil {
		t.Fatal(err)
	}
	if p.MidWeightRP != 0.7 || p.MidWeightLast != 0.3 {
		t.Fatalf("mid weights %v/%v", p.MidWeightRP, p.MidWeightLast)
	}
	if p.gamma("A") != 0.2 || p.gamma("B") != 0.3 || p.gamma("C") != 0.5 || p.gamma("") != 0.3 {
		t.Fatalf("gamma A/B/C/default = %v/%v/%v/%v", p.gamma("A"), p.gamma("B"), p.gamma("C"), p.gamma(""))
	}
	if p.maxSpreadPct("A") != 1.5 || p.maxSpreadPct("B") != 3 || p.maxSpreadPct("C") != 5 || p.maxSpreadPct("") != 3 {
		t.Fatalf("spreads = %v/%v/%v", p.maxSpreadPct("A"), p.maxSpreadPct("B"), p.maxSpreadPct("C"))
	}
	if p.SigmaFloor != 0.02 || p.SigmaCap != 0.25 || p.SigmaResumeMultiplier != 1.5 || p.SigmaWindowDays != 20 {
		t.Fatalf("sigma params = %+v", p)
	}
	if p.quoteQty(types.StockNormal) != 20 || p.quoteQty(types.StockNew) != 50 {
		t.Fatalf("min qty normal/new = %d/%d", p.quoteQty(types.StockNormal), p.quoteQty(types.StockNew))
	}
	if p.InventoryLimitPctOfFloat != 8 || p.WarnRatio != 0.8 {
		t.Fatalf("inventory limit %v warn %v", p.InventoryLimitPctOfFloat, p.WarnRatio)
	}
	if p.ReserveTopUp.QtyPerTransfer != 300 || p.ReserveTopUp.TriggerMinutes != 10 || p.ReserveTopUp.TriggerNetSoldPctOfFloat != 5 {
		t.Fatalf("top-up %+v", p.ReserveTopUp)
	}
	if maxOrder != 500 {
		t.Fatalf("max order = %d", maxOrder)
	}
	if cal.amStart != 9*time.Hour+30*time.Minute || cal.pmEnd != 14*time.Hour+57*time.Minute || cal.resultClose != 23*time.Hour {
		t.Fatalf("session bounds am %s pm end %s result %s", cal.amStart, cal.pmEnd, cal.resultClose)
	}
	if cal.limitPct(types.Stock{Status: types.StockST}) != 10 || cal.limitPct(types.Stock{LimitPct: 35}) != 35 {
		t.Fatal("limit percents")
	}
	// 10:00 is 90 min before the lunch break; 117 min of the afternoon remain.
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, cal.loc)
	remain, total := cal.remaining(now, types.SessionMain, time.Time{})
	if remain != 207*time.Minute || total != 237*time.Minute {
		t.Fatalf("remaining %s of %s", remain, total)
	}
}

func TestBadConfig(t *testing.T) {
	if _, _, _, err := loadSettings(t.TempDir()); err == nil {
		t.Fatal("missing market.json must fail")
	}
	m := &config.Market{MarketMaker: []byte(`{"mid_weight_rp":0}`)}
	if _, _, _, err := settingsFrom(m); err == nil {
		t.Fatal("mid_weight_rp of 0 must fail")
	}
}
