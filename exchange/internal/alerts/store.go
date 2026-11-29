package alerts

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"esm/exchange/pkg/types"
)

const disclaimer = "异动解读基于公开赛事数据与盘口统计，仅为可能原因，不构成交易建议。"

// persist persists alerts and the volume baseline. The baseline lives in a
// module-owned file under DataDir/alerts/ because contracts/db has no table
// for it yet.
type persist struct {
	db      *sql.DB
	dataDir string
}

func (s *persist) insert(a types.Alert) (types.Alert, error) {
	if s.db == nil {
		return a, fmt.Errorf("alerts: no database")
	}
	facts, err := json.Marshal(a.Facts)
	if err != nil {
		return a, err
	}
	causes, err := json.Marshal(a.Causes)
	if err != nil {
		return a, err
	}
	res, err := s.db.Exec(
		`INSERT INTO alerts(symbol, kind, trigger_ms, facts_json, causes_json, narrative, narrative_source, confidence, reported)
		 VALUES(?,?,?,?,?,?,?,?,0)`,
		string(a.Symbol), a.Kind, int64(a.TriggerAt), string(facts), string(causes),
		a.Narrative, a.NarrativeSource, a.Confidence,
	)
	if err != nil {
		return a, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return a, err
	}
	a.ID = uint64(id)
	return a, nil
}

func (s *persist) list(symbol types.SymbolCode, limit int, since types.TS) ([]types.Alert, error) {
	if s.db == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := s.db.Query(
		`SELECT id, symbol, kind, trigger_ms, facts_json, causes_json, narrative, narrative_source, confidence
		 FROM alerts WHERE symbol=? AND trigger_ms>=? ORDER BY trigger_ms DESC, id DESC LIMIT ?`,
		string(symbol), int64(since), limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []types.Alert
	for rows.Next() {
		var a types.Alert
		var facts, causes string
		var trigger int64
		var sym string
		if err := rows.Scan(&a.ID, &sym, &a.Kind, &trigger, &facts, &causes,
			&a.Narrative, &a.NarrativeSource, &a.Confidence); err != nil {
			return nil, err
		}
		a.Symbol = types.SymbolCode(sym)
		a.TriggerAt = types.TS(trigger)
		_ = json.Unmarshal([]byte(facts), &a.Facts)
		_ = json.Unmarshal([]byte(causes), &a.Causes)
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *persist) report(id uint64, reason string) error {
	if s.db == nil {
		return fmt.Errorf("alerts: no database")
	}
	res, err := s.db.Exec(`UPDATE alerts SET reported=1 WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	_ = reason // kept for the audit trail once admin owns a reports table
	return nil
}

func (s *persist) lastAlertAt(sym types.SymbolCode) types.TS {
	if s.db == nil {
		return 0
	}
	var ts sql.NullInt64
	_ = s.db.QueryRow(`SELECT MAX(trigger_ms) FROM alerts WHERE symbol=?`, string(sym)).Scan(&ts)
	if !ts.Valid {
		return 0
	}
	return types.TS(ts.Int64)
}

func (s *persist) resumeExists(sym types.SymbolCode, since types.TS) bool {
	if s.db == nil {
		return false
	}
	var n int
	_ = s.db.QueryRow(
		`SELECT COUNT(1) FROM alerts WHERE symbol=? AND kind=? AND trigger_ms>=?`,
		string(sym), kindResume, int64(since),
	).Scan(&n)
	return n > 0
}

func (s *persist) purge(before types.TS) (int64, error) {
	if s.db == nil {
		return 0, nil
	}
	res, err := s.db.Exec(`DELETE FROM alerts WHERE trigger_ms<?`, int64(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *persist) volumePath() string {
	return filepath.Join(s.dataDir, "alerts", "volume_baseline.json")
}

func (s *persist) loadVolume() (map[string][]dayVol, error) {
	b, err := os.ReadFile(s.volumePath())
	if err != nil {
		if os.IsNotExist(err) {
			return map[string][]dayVol{}, nil
		}
		return nil, err
	}
	var out map[string][]dayVol
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string][]dayVol{}
	}
	return out, nil
}

func (s *persist) saveVolume(h map[string][]dayVol) error {
	if s.dataDir == "" {
		return nil
	}
	dir := filepath.Join(s.dataDir, "alerts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(h)
	if err != nil {
		return err
	}
	tmp := s.volumePath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.volumePath())
}

func retentionCutoff(now time.Time, days int) types.TS {
	if days <= 0 {
		days = 7
	}
	return types.TS(now.AddDate(0, 0, -days).UnixMilli())
}
