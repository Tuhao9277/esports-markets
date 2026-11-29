package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"esm/exchange/pkg/ports"
	"esm/exchange/pkg/types"
)

// AuditEntry is one row of audit_log.
type AuditEntry struct {
	ID     int64  `json:"id"`
	Actor  string `json:"actor"`
	Action string `json:"action"`
	Target string `json:"target"`
	Detail string `json:"detail"`
	TS     types.TS `json:"ts"`
}

// RestrictedItem is one conflict-of-interest restriction.
type RestrictedItem struct {
	AccountID string          `json:"account_id"`
	Symbol    types.SymbolCode `json:"symbol"`
	Reason    string          `json:"reason"`
	CreatedAt types.TS        `json:"created_at"`
}

// ParamVersion is a listed algorithm-parameter file.
type ParamVersion struct {
	Version   string   `json:"version"`
	Source    string   `json:"source"` // "config" | "admin"
	Path      string   `json:"path,omitempty"`
	Note      string   `json:"note,omitempty"`
	Actor     string   `json:"actor,omitempty"`
	CreatedAt types.TS `json:"created_at,omitempty"`
	Immutable bool     `json:"immutable"`
}

type persist struct {
	db      *sql.DB
	dataDir string
	cfgDir  string
}

func (s persist) audit(ctx context.Context, actor, action, target, detail string, ts types.TS) error {
	if s.db == nil {
		return nil
	}
	if detail == "" {
		detail = "{}"
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO audit_log(actor, action, target, detail, ts_ms) VALUES(?,?,?,?,?)`,
		actor, action, target, detail, int64(ts))
	return err
}

func (s persist) listAudit(ctx context.Context, limit int) ([]AuditEntry, error) {
	if s.db == nil {
		return nil, nil
	}
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, actor, action, target, detail, ts_ms FROM audit_log ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var ts int64
		if err := rows.Scan(&e.ID, &e.Actor, &e.Action, &e.Target, &e.Detail, &ts); err != nil {
			return nil, err
		}
		e.TS = types.TS(ts)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s persist) listRestricted(ctx context.Context) ([]RestrictedItem, error) {
	if s.db == nil {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT account_id, symbol, reason, created_ms FROM restricted_accounts ORDER BY created_ms DESC, account_id, symbol`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RestrictedItem
	for rows.Next() {
		var it RestrictedItem
		var ms int64
		if err := rows.Scan(&it.AccountID, &it.Symbol, &it.Reason, &ms); err != nil {
			return nil, err
		}
		it.CreatedAt = types.TS(ms)
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s persist) replaceRestricted(ctx context.Context, items []RestrictedItem, now types.TS) error {
	if s.db == nil {
		return fmt.Errorf("no database")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM restricted_accounts`); err != nil {
		return err
	}
	for _, it := range items {
		sym := string(it.Symbol)
		if sym == "" {
			sym = "*"
		}
		created := int64(it.CreatedAt)
		if created == 0 {
			created = int64(now)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO restricted_accounts(account_id, symbol, reason, created_ms) VALUES(?,?,?,?)`,
			it.AccountID, sym, it.Reason, created); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s persist) setAccountStatus(ctx context.Context, id, status string) error {
	if s.db == nil {
		return fmt.Errorf("no database")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE accounts SET status = ? WHERE id = ?`, status, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ports.ErrNotFound
	}
	return nil
}

func (s persist) paramsDir() string {
	return filepath.Join(s.dataDir, "admin", "params")
}

func (s persist) paramsMetaPath() string {
	return filepath.Join(s.dataDir, "admin", "params_meta.json")
}

type paramMeta struct {
	Versions []ParamVersion `json:"versions"`
}

func (s persist) loadParamMeta() (paramMeta, error) {
	var m paramMeta
	b, err := os.ReadFile(s.paramsMetaPath())
	if err != nil {
		if os.IsNotExist(err) {
			return m, nil
		}
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, err
	}
	return m, nil
}

func (s persist) saveParamMeta(m paramMeta) error {
	if err := os.MkdirAll(filepath.Dir(s.paramsMetaPath()), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.paramsMetaPath(), b, 0o644)
}

func (s persist) listParams() ([]ParamVersion, error) {
	seen := map[string]ParamVersion{}
	if s.cfgDir != "" {
		entries, err := os.ReadDir(s.cfgDir)
		if err == nil {
			for _, e := range entries {
				name := e.Name()
				if e.IsDir() || !strings.HasPrefix(name, "params.") || !strings.HasSuffix(name, ".json") {
					continue
				}
				ver := strings.TrimSuffix(strings.TrimPrefix(name, "params."), ".json")
				note := ""
				if b, err := os.ReadFile(filepath.Join(s.cfgDir, name)); err == nil {
					var raw map[string]any
					if json.Unmarshal(b, &raw) == nil {
						if n, ok := raw["note"].(string); ok {
							note = n
						}
						if v, ok := raw["version"].(string); ok && v != "" {
							ver = v
						}
					}
				}
				seen[ver] = ParamVersion{
					Version:   ver,
					Source:    "config",
					Path:      filepath.Join(s.cfgDir, name),
					Note:      note,
					Immutable: true,
				}
			}
		}
	}
	meta, err := s.loadParamMeta()
	if err != nil {
		return nil, err
	}
	for _, v := range meta.Versions {
		v.Source = "admin"
		v.Immutable = true
		v.Path = filepath.Join(s.paramsDir(), "params."+v.Version+".json")
		seen[v.Version] = v
	}
	out := make([]ParamVersion, 0, len(seen))
	for _, v := range seen {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

func (s persist) createParam(version, note, actor string, content json.RawMessage, now types.TS) (ParamVersion, error) {
	version = strings.TrimSpace(version)
	if version == "" {
		return ParamVersion{}, fmt.Errorf("missing version")
	}
	if !strings.HasPrefix(version, "v") {
		version = "v" + version
	}
	existing, err := s.listParams()
	if err != nil {
		return ParamVersion{}, err
	}
	for _, e := range existing {
		if e.Version == version {
			return ParamVersion{}, fmt.Errorf("version exists")
		}
	}
	if len(content) == 0 || string(content) == "null" {
		return ParamVersion{}, fmt.Errorf("missing content")
	}
	var check map[string]any
	if err := json.Unmarshal(content, &check); err != nil {
		return ParamVersion{}, fmt.Errorf("content not json object")
	}
	check["version"] = version
	if note != "" {
		check["note"] = note
	}
	body, err := json.MarshalIndent(check, "", "  ")
	if err != nil {
		return ParamVersion{}, err
	}
	dir := s.paramsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ParamVersion{}, err
	}
	path := filepath.Join(dir, "params."+version+".json")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		return ParamVersion{}, err
	}
	pv := ParamVersion{
		Version:   version,
		Source:    "admin",
		Path:      path,
		Note:      note,
		Actor:     actor,
		CreatedAt: now,
		Immutable: true,
	}
	meta, err := s.loadParamMeta()
	if err != nil {
		return ParamVersion{}, err
	}
	meta.Versions = append(meta.Versions, pv)
	if err := s.saveParamMeta(meta); err != nil {
		return ParamVersion{}, err
	}
	return pv, nil
}
