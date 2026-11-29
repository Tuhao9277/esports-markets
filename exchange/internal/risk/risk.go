// Package risk is the pre-trade gate (doc 8.7 事前). It implements ports.Risk.
//
// Checked here: account status and the restricted list, trading phase, order
// type per phase, quantity, the price band, the single-order cap, the
// position cap and the order rate. System accounts (market maker, issuer,
// reserve) are exempt from the caps and the rate limit.
package risk

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"time"

	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

type Config struct {
	MaxOrderQtyGradeB  types.Qty
	RateLimitPerSecond int
}

type Checker struct {
	cfg   Config
	clock ports.Clock
	db    *sql.DB // optional: restricted_accounts lookup

	mu     sync.Mutex
	recent map[types.AccountID][]time.Time
}

func New(cfg Config, clock ports.Clock, db *sql.DB) *Checker {
	return &Checker{cfg: cfg, clock: clock, db: db, recent: map[types.AccountID][]time.Time{}}
}

func (c *Checker) PreTrade(ctx context.Context, in ports.RiskInput) (types.RejectCode, string) {
	req, stock, state := in.Req, in.Stock, in.State
	system := in.Account.Kind != "user"

	if in.Account.Status != "active" {
		return types.RejectRestricted, "账户已被限制交易"
	}
	if c.restricted(ctx, in.Account.ID, stock.Code) {
		return types.RejectRestricted, "该账户不能交易此标的"
	}
	if !system && !c.allowRate(in.Account.ID) {
		return types.RejectRateLimit, fmt.Sprintf("下单过于频繁，每秒最多 %d 笔", c.cfg.RateLimitPerSecond)
	}

	switch state.Phase {
	case types.PhaseContinuous:
	case types.PhaseAuction:
		if req.Type != types.Limit {
			return types.RejectAuctionLimitOnly, "集合竞价期间只接受限价单"
		}
	case types.PhaseHalted:
		return types.RejectNotTrading, "该标的停牌中，暂不接受委托"
	default:
		return types.RejectNotTrading, "当前不在交易时段"
	}

	if req.Side != types.Buy && req.Side != types.Sell {
		return types.RejectQty, "买卖方向无效"
	}
	if req.Type != types.Limit && req.Type != types.Market {
		return types.RejectQty, "订单类型无效"
	}
	if req.Qty < 1 {
		return types.RejectQty, "数量至少为 1 股"
	}
	if !system {
		maxQty := stock.MaxOrderQty
		if stock.Grade == "B" && c.cfg.MaxOrderQtyGradeB > 0 && c.cfg.MaxOrderQtyGradeB < maxQty {
			maxQty = c.cfg.MaxOrderQtyGradeB
		}
		if req.Qty > maxQty {
			return types.RejectMaxOrderQty, fmt.Sprintf("单笔最多 %d 股", maxQty)
		}
		if req.Side == types.Buy && in.Position.Qty+in.OpenBuyQty+req.Qty > stock.PositionCap {
			return types.RejectPositionCap, fmt.Sprintf("单账户最多持有 %d 股（含未成交买单）", stock.PositionCap)
		}
	}
	if req.Type == types.Limit {
		if req.Price <= 0 {
			return types.RejectTick, "限价单必须填写价格"
		}
		if stock.TickSize > 1 && req.Price%stock.TickSize != 0 {
			return types.RejectTick, fmt.Sprintf("价格必须是 %s 的整数倍", stock.TickSize)
		}
		if req.Price < state.LimitDown || req.Price > state.LimitUp {
			return types.RejectPriceBand, fmt.Sprintf("报价须在 %s – %s 之间（参考价 %s 的 ±%d%%）", state.LimitDown, state.LimitUp, state.RP, stock.LimitPct)
		}
	}
	return types.RejectNone, ""
}

func (c *Checker) allowRate(id types.AccountID) bool {
	if c.cfg.RateLimitPerSecond <= 0 {
		return true
	}
	now := c.clock.Now()
	cutoff := now.Add(-time.Second)
	c.mu.Lock()
	defer c.mu.Unlock()
	kept := c.recent[id][:0]
	for _, t := range c.recent[id] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= c.cfg.RateLimitPerSecond {
		c.recent[id] = kept
		return false
	}
	c.recent[id] = append(kept, now)
	return true
}

func (c *Checker) restricted(ctx context.Context, id types.AccountID, symbol types.SymbolCode) bool {
	if c.db == nil {
		return false
	}
	var n int
	err := c.db.QueryRowContext(ctx, `SELECT count(*) FROM restricted_accounts WHERE account_id = ? AND symbol IN (?, '*')`, string(id), string(symbol)).Scan(&n)
	return err == nil && n > 0
}

var _ ports.Risk = (*Checker)(nil)
