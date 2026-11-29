package alerts

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"esm/exchange/internal/clock"
	"esm/exchange/pkg/types"
)

// causeKindOrder is the recall priority of doc 4.5. Higher first.
var causeKindOrder = map[string]int{
	"settlement":   70,
	"announcement": 60,
	"schedule":     50,
	"result":       45,
	"sector":       40,
	"community":    30,
	"mm_inventory": 20,
	"book":         10,
}

// recallCauses picks at most three candidates from the FactCard. The model is
// not involved; only these causes may appear in the narrative.
func recallCauses(fc FactCard, cfg Config) []types.AlertCause {
	var out []types.AlertCause

	if s := fc.Settlement; s != nil && s.MatchID != "" {
		dir := "下调"
		if s.BAfter >= s.BBefore {
			dir = "上调"
		}
		phrase := fmt.Sprintf("赛后结算 DPS=%s，B %s至 %s",
			trimFloat(s.DPS, 3), dir, trimFloat(s.BAfter, 2))
		if s.RPBefore != "" && s.RPAfter != "" && s.RPBefore != s.RPAfter {
			phrase += fmt.Sprintf("，参考价由 %s 调整至 %s", s.RPBefore, s.RPAfter)
		}
		ref := "settlement:" + s.MatchID
		if s.Version > 0 {
			ref += ":" + strconv.Itoa(s.Version)
		}
		out = append(out, types.AlertCause{
			ID: "settlement", Kind: "settlement", Phrase: phrase,
			Confidence: 0.9, SourceRef: ref,
		})
	}

	if h := fc.Schedule; h != nil && h.Halted && h.HaltReason == string(types.HaltPlayerEvent) {
		out = append(out, types.AlertCause{
			ID: "announcement_player", Kind: "announcement",
			Phrase: "选手突发事件触发停牌", Confidence: 0.85,
			SourceRef: "halt:player_event",
		})
	}

	if h := fc.Schedule; h != nil {
		switch {
		case h.Halted && h.NextMatchID != "":
			out = append(out, types.AlertCause{
				ID: "schedule_halt", Kind: "schedule",
				Phrase: "该标的处于赛前/赛中停牌", Confidence: 0.7,
				SourceRef: "match:" + h.NextMatchID,
			})
		case h.NextMatchID != "" && h.NextMatchStart > 0:
			mins := int((h.NextMatchStart - fc.TriggerAt) / 60000)
			phrase := "距下一场比赛约 " + strconv.Itoa(mins) + " 分钟"
			if mins < 0 {
				phrase = "下一场比赛已开赛"
			} else if mins >= 60 {
				phrase = fmt.Sprintf("距下一场官方赛事还有 %d 小时", (mins+30)/60)
			}
			if h.PSeries != nil {
				phrase += fmt.Sprintf("，本队预期胜率 %.0f%%", *h.PSeries*100)
			}
			out = append(out, types.AlertCause{
				ID: "schedule_next", Kind: "schedule", Phrase: phrase,
				Confidence: 0.55, SourceRef: "match:" + h.NextMatchID,
			})
		}
	}

	for _, sec := range fc.Sector {
		if math.Abs(sec.ChangePct) < 1 {
			continue
		}
		rel := "同位置"
		if sec.Relation == "team" {
			rel = "同队"
		}
		dir := "同向"
		if (fc.Kind == kindPlunge || fc.Kind == kindLimitBreak) && sec.ChangePct > 0 {
			dir = "反向"
		}
		if (fc.Kind == kindSurge || fc.Kind == kindResume) && sec.ChangePct < 0 {
			dir = "反向"
		}
		out = append(out, types.AlertCause{
			ID: "sector_" + sec.Symbol, Kind: "sector",
			Phrase: fmt.Sprintf("%s %s %s %+.1f%%，板块联动", rel, sec.Name, dir, sec.ChangePct),
			Confidence: 0.5, SourceRef: "sector:" + sec.Symbol,
		})
		break
	}

	if c := fc.Community; c != nil && c.Heat1h >= 20 {
		out = append(out, types.AlertCause{
			ID: "community_heat", Kind: "community",
			Phrase: fmt.Sprintf("近 1 小时讨论热度 %d", c.Heat1h),
			Confidence: 0.4, SourceRef: "community:heat",
		})
	}

	if m := fc.MM; m != nil && (m.Mode == "protect" || m.Mode == "reduce_only") {
		modeCN := m.Mode
		if m.Mode == "protect" {
			modeCN = "保护"
		} else if m.Mode == "reduce_only" {
			modeCN = "减仓"
		}
		out = append(out, types.AlertCause{
			ID: "mm_inventory", Kind: "mm_inventory",
			Phrase: "做市库存触及上限，报价进入" + modeCN + "模式",
			Confidence: 0.45, SourceRef: "mm:" + m.Mode,
		})
	}

	if b := fc.Book; b != nil {
		var parts []string
		if b.BidQtyChangePct != nil && math.Abs(*b.BidQtyChangePct) >= cfg.BookShiftPct*0.6 {
			parts = append(parts, fmt.Sprintf("买盘五档变化 %.0f%%", *b.BidQtyChangePct))
		}
		if b.AskQtyChangePct != nil && math.Abs(*b.AskQtyChangePct) >= cfg.BookShiftPct*0.6 {
			parts = append(parts, fmt.Sprintf("卖盘五档变化 %.0f%%", *b.AskQtyChangePct))
		}
		if len(parts) > 0 {
			out = append(out, types.AlertCause{
				ID: "book_shift", Kind: "book",
				Phrase: strings.Join(parts, "，"), Confidence: 0.55, SourceRef: "engine:depth",
			})
		}
	}

	if bt := fc.BlockTrade; bt != nil {
		out = append(out, types.AlertCause{
			ID: "block_trade", Kind: "book",
			Phrase: fmt.Sprintf("单笔成交 %d 股（流通盘 %.1f%%）", bt.Qty, bt.PctOfFloat),
			Confidence: 0.65, SourceRef: "trade:block",
		})
	}

	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			oi, oj := causeKindOrder[out[i].Kind], causeKindOrder[out[j].Kind]
			if oj > oi || (oj == oi && out[j].Confidence > out[i].Confidence) {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	if len(out) > 3 {
		out = out[:3]
	}
	return out
}

type narrative struct {
	text       string
	source     string
	confidence string
	causes     []types.AlertCause
}

// composeNarrative fills the slot template of doc 4.5. Numbers that are not
// already in the FactCard are never invented; banned words abort to the
// fallback sentence.
func composeNarrative(fc FactCard, facts map[string]any, causes []types.AlertCause, cfg Config) narrative {
	fallback := narrative{
		text: "暂无明显消息面原因，可能为资金面波动。",
		source: "fallback", confidence: "low", causes: causes,
	}
	if len(causes) == 0 {
		return fallback
	}

	t := time.UnixMilli(int64(fc.TriggerAt)).In(clock.Shanghai)
	head := t.Format("15:04") + " " + fc.Symbol + " " + fc.Name

	dir, pct := directionPhrase(fc)
	vol := ""
	if fc.Quote.VolumeWindow != nil && *fc.Quote.VolumeWindow > 0 {
		vol = fmt.Sprintf("，窗口成交量 %d 股", *fc.Quote.VolumeWindow)
	}

	cause1 := causes[0].Phrase
	cause2 := "暂无"
	if len(causes) > 1 {
		cause2 = causes[1].Phrase
	}
	outlook := outlookPhrase(fc)

	body := head
	if dir != "" {
		body += " " + dir
		if pct != "" {
			body += pct
		}
	}
	body += vol + "。[主因]" + cause1 + "；[辅因]" + cause2 + "。[展望]" + outlook

	if containsBanned(body, cfg.BannedWords) || !numbersInFacts(body, facts) {
		return fallback
	}
	conf := "medium"
	if causes[0].Confidence >= 0.8 {
		conf = "high"
	} else if causes[0].Confidence < 0.5 {
		conf = "low"
	}
	return narrative{text: body, source: "template", confidence: conf, causes: causes}
}

func directionPhrase(fc FactCard) (dir, pct string) {
	switch fc.Kind {
	case kindSurge:
		dir = "急涨"
	case kindPlunge:
		dir = "急跌"
	case kindVolume:
		dir = "放量"
	case kindLimitLock:
		if fc.Limit != nil && fc.Limit.Side == "down" {
			dir = "触及跌停"
		} else {
			dir = "触及涨停"
		}
	case kindLimitBreak:
		dir = "炸板"
	case kindBookShift:
		dir = "盘口突变"
	case kindResume:
		dir = "赛果盘开盘"
	case kindBlockTrade:
		dir = "大单成交"
	}
	if fc.Quote.ChangePctWindow != nil {
		pct = fmt.Sprintf("%+.1f%%", *fc.Quote.ChangePctWindow)
	} else if fc.Quote.ChangePctVsRP != nil && fc.Kind == kindResume {
		pct = fmt.Sprintf("%+.1f%%", *fc.Quote.ChangePctVsRP)
	}
	return dir, pct
}

func outlookPhrase(fc FactCard) string {
	if h := fc.Schedule; h != nil {
		if h.Halted {
			return "该标的已进入停牌，复牌时间待公布"
		}
		if h.NextMatchID != "" && h.NextMatchStart > fc.TriggerAt {
			days := int(float64(h.NextMatchStart-fc.TriggerAt)/86400000 + 0.5)
			if days >= 1 {
				return fmt.Sprintf("距下一场官方赛事还有 %d 天", days)
			}
		}
	}
	switch fc.Kind {
	case kindResume:
		return "可能为赛果兑现主导"
	case kindSurge, kindPlunge, kindVolume, kindBookShift, kindBlockTrade:
		return "可能为短线资金波动，暂无方向判断"
	default:
		return "请结合盘口与结算披露自行判断"
	}
}

func containsBanned(s string, banned []string) bool {
	for _, w := range banned {
		if w != "" && strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// numbersInFacts requires every number that appears in the narrative to also
// appear somewhere in the FactCard JSON (doc 4.5 constraint 4). Clock times
// in the header are exempt.
func numbersInFacts(narrative string, facts map[string]any) bool {
	b, err := json.Marshal(facts)
	if err != nil {
		return false
	}
	blob := strings.ToLower(string(b))
	for _, tok := range extractNumbers(narrative) {
		if !strings.Contains(blob, strings.ToLower(tok)) {
			return false
		}
	}
	return true
}

// extractNumbers pulls decimal tokens. HH:MM clock prefixes are skipped so
// the "15:04" header does not need to live in the FactCard.
func extractNumbers(s string) []string {
	var out []string
	i := 0
	for i < len(s) {
		if isDigit(s[i]) || ((s[i] == '-' || s[i] == '+') && i+1 < len(s) && isDigit(s[i+1])) {
			j := i
			if s[j] == '-' || s[j] == '+' {
				j++
			}
			for j < len(s) && (isDigit(s[j]) || s[j] == '.') {
				j++
			}
			tok := s[i:j]
			if j < len(s) && s[j] == ':' {
				i = j + 1
				for i < len(s) && isDigit(s[i]) {
					i++
				}
				continue
			}
			tok = strings.TrimPrefix(strings.TrimPrefix(tok, "+"), "-")
			if tok != "" && tok != "." {
				out = append(out, tok)
			}
			i = j
			continue
		}
		i++
	}
	return out
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

func trimFloat(v float64, prec int) string {
	s := strconv.FormatFloat(v, 'f', prec, 64)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	if s == "" || s == "-" {
		return "0"
	}
	return s
}
