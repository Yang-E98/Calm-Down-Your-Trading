package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

// MarketRehabRow 是缓存日线对应的 3105 前复权参数快照行（回应 F7：供只读缓存建单精确逆推拆股/除息前的原始不复权收盘价）。
type MarketRehabRow struct {
	Date           string  `json:"date"`
	CompanyActFlag int64   `json:"company_act_flag"`
	FwdFactorA     float64 `json:"fwd_factor_a"`
	FwdFactorB     float64 `json:"fwd_factor_b"`
}

// MarketRehabState 记录某只证券当前已缓存的 260 根前复权日线窗口及其复权表摘要（D1）。
type MarketRehabState struct {
	Market      string
	Code        string
	RehabDigest string
	BarCount    int
	FirstDate   string
	LastDate    string
	UpdatedAt   time.Time
}

// MarketDailyBar 是 SQLite market_daily_bars 中的单根前复权日 K 线缓存。
type MarketDailyBar struct {
	BarDate string
	Open    float64
	High    float64
	Low     float64
	Close   float64
	Volume  int64
}

// SECXBRLSyncState 记录单个 CIK 的 SEC companyfacts 与 submissions 最新周期/修订报同步状态（D2）。
type SECXBRLSyncState struct {
	CIK          string
	SyncedAccn   string
	PendingAccn  string
	PendingForm  string
	PendingFiled string
	SyncState    string // never / synced / pending_xbrl_lag / xbrl_tags_absent
	FirstSeenAt  *time.Time
	NextRetryAt  *time.Time
	UpdatedAt    time.Time
}

// SECXBRLFactRow 是按 accn 多版本保留的 SEC XBRL 财务事实行（D2：永不覆盖删除被 /A 修订前的历史申报）。
type SECXBRLFactRow struct {
	CIK        string
	Taxonomy   string
	Concept    string
	Unit       string
	StartDate  string
	EndDate    string
	Form       string
	Accn       string
	FiledDate  string
	AcceptedAt string // RFC3339 UTC；旧申报缺失时为空串
	ValText    string
}

// LoadMarketDailyBars 在单只读事务内同时读取某证券的复权摘要状态与全部缓存日线，确保两者代数一致。
func (s *Store) LoadMarketDailyBars(ctx context.Context, market, code string) (MarketRehabState, bool, []MarketDailyBar, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return MarketRehabState{}, false, nil, fmt.Errorf("store: begin load market bars: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var st MarketRehabState
	var updatedStr string
	err = tx.QueryRowContext(ctx, `SELECT market, code, rehab_digest, bar_count, first_date, last_date, updated_at
		FROM market_rehab_state WHERE market=? AND code=?`, market, code).
		Scan(&st.Market, &st.Code, &st.RehabDigest, &st.BarCount, &st.FirstDate, &st.LastDate, &updatedStr)
	if errors.Is(err, sql.ErrNoRows) {
		return MarketRehabState{}, false, nil, nil
	}
	if err != nil {
		return MarketRehabState{}, false, nil, fmt.Errorf("store: scan market_rehab_state: %w", err)
	}
	if st.UpdatedAt, err = parseTime(updatedStr); err != nil {
		return MarketRehabState{}, false, nil, fmt.Errorf("store: market_rehab_state updated_at: %w", err)
	}

	rows, err := tx.QueryContext(ctx, `SELECT bar_date, open, high, low, close, volume
		FROM market_daily_bars WHERE market=? AND code=? ORDER BY bar_date ASC`, market, code)
	if err != nil {
		return MarketRehabState{}, false, nil, fmt.Errorf("store: query market_daily_bars: %w", err)
	}
	defer rows.Close()

	bars := make([]MarketDailyBar, 0, st.BarCount)
	for rows.Next() {
		var b MarketDailyBar
		if err := rows.Scan(&b.BarDate, &b.Open, &b.High, &b.Low, &b.Close, &b.Volume); err != nil {
			return MarketRehabState{}, false, nil, fmt.Errorf("store: scan market_daily_bar: %w", err)
		}
		bars = append(bars, b)
	}
	if err := rows.Err(); err != nil {
		return MarketRehabState{}, false, nil, err
	}
	return st, true, bars, nil
}

// ReplaceMarketDailyBars 在单事务内整窗原子替换 (market, code) 的活跃日线缓存与 rehab_digest（D1）。
// 任何一步失败即整窗回滚，绝不留下新旧复权混合的部分窗口。
func (s *Store) ReplaceMarketDailyBars(ctx context.Context, market, code, rehabDigest string, bars []MarketDailyBar) error {
	if market == "" || code == "" || rehabDigest == "" {
		return errors.New("store: market, code and rehabDigest are required")
	}
	sorted := append([]MarketDailyBar(nil), bars...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].BarDate < sorted[j].BarDate })

	firstDate, lastDate := "", ""
	if len(sorted) > 0 {
		firstDate = sorted[0].BarDate
		lastDate = sorted[len(sorted)-1].BarDate
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin replace market bars: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM market_daily_bars WHERE market=? AND code=?`, market, code); err != nil {
		return fmt.Errorf("store: clear market_daily_bars: %w", err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO market_daily_bars
		(market, code, bar_date, open, high, low, close, volume) VALUES (?,?,?,?,?,?,?,?)`)
	if err != nil {
		return fmt.Errorf("store: prepare market_daily_bars insert: %w", err)
	}
	defer stmt.Close()

	for _, b := range sorted {
		if _, err := stmt.ExecContext(ctx, market, code, b.BarDate, b.Open, b.High, b.Low, b.Close, b.Volume); err != nil {
			return fmt.Errorf("store: insert market_daily_bar %s %s: %w", code, b.BarDate, err)
		}
	}

	ts := s.clock().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `INSERT INTO market_rehab_state
		(market, code, rehab_digest, bar_count, first_date, last_date, updated_at)
		VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(market, code) DO UPDATE SET
			rehab_digest=excluded.rehab_digest,
			bar_count=excluded.bar_count,
			first_date=excluded.first_date,
			last_date=excluded.last_date,
			updated_at=excluded.updated_at`,
		market, code, rehabDigest, len(sorted), firstDate, lastDate, ts); err != nil {
		return fmt.Errorf("store: upsert market_rehab_state: %w", err)
	}
	return tx.Commit()
}

// SaveMarketRehabRows 持久化与 rehabDigest 严格绑定的 3105 前复权参数列表（回应 F7）。
func (s *Store) SaveMarketRehabRows(ctx context.Context, market, code, rehabDigest string, rows []MarketRehabRow) error {
	if market == "" || code == "" || rehabDigest == "" {
		return errors.New("store: market, code and rehabDigest are required")
	}
	if rows == nil {
		rows = []MarketRehabRow{}
	}
	rawJSON, err := json.Marshal(rows)
	if err != nil {
		return fmt.Errorf("store: marshal market_rehab_rows_cache: %w", err)
	}
	ts := s.clock().UTC().Format(time.RFC3339Nano)
	_, err = s.db.ExecContext(ctx, `INSERT INTO market_rehab_rows_cache
		(market, code, rehab_digest, rows_json, updated_at) VALUES (?,?,?,?,?)
		ON CONFLICT(market, code) DO UPDATE SET
			rehab_digest=excluded.rehab_digest,
			rows_json=excluded.rows_json,
			updated_at=excluded.updated_at`,
		market, code, rehabDigest, string(rawJSON), ts)
	if err != nil {
		return fmt.Errorf("store: upsert market_rehab_rows_cache: %w", err)
	}
	return nil
}

// LoadMarketRehabRows 读取已缓存的 3105 前复权参数列表及其关联 rehab_digest（回应 F7）。
func (s *Store) LoadMarketRehabRows(ctx context.Context, market, code string) (string, bool, []MarketRehabRow, error) {
	var digest, rawJSON string
	err := s.db.QueryRowContext(ctx, `SELECT rehab_digest, rows_json
		FROM market_rehab_rows_cache WHERE market=? AND code=?`, market, code).
		Scan(&digest, &rawJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil, nil
	}
	if err != nil {
		return "", false, nil, fmt.Errorf("store: scan market_rehab_rows_cache: %w", err)
	}
	var rows []MarketRehabRow
	if err := json.Unmarshal([]byte(rawJSON), &rows); err != nil {
		return "", false, nil, fmt.Errorf("store: unmarshal market_rehab_rows_cache: %w", err)
	}
	return digest, true, rows, nil
}

// GetSECXBRLSyncState 查询某 CIK 的 XBRL 同步状态。
func (s *Store) GetSECXBRLSyncState(ctx context.Context, cik string) (SECXBRLSyncState, bool, error) {
	var st SECXBRLSyncState
	var firstSeen, nextRetry sql.NullString
	var updatedStr string
	err := s.db.QueryRowContext(ctx, `SELECT cik, synced_accn, pending_accn, pending_form, pending_filed,
		sync_state, first_seen_at, next_retry_at, updated_at
		FROM sec_xbrl_sync_state WHERE cik=?`, cik).
		Scan(&st.CIK, &st.SyncedAccn, &st.PendingAccn, &st.PendingForm, &st.PendingFiled,
			&st.SyncState, &firstSeen, &nextRetry, &updatedStr)
	if errors.Is(err, sql.ErrNoRows) {
		return SECXBRLSyncState{}, false, nil
	}
	if err != nil {
		return SECXBRLSyncState{}, false, fmt.Errorf("store: scan sec_xbrl_sync_state: %w", err)
	}
	if firstSeen.Valid && firstSeen.String != "" {
		t, err := parseTime(firstSeen.String)
		if err != nil {
			return SECXBRLSyncState{}, false, err
		}
		st.FirstSeenAt = &t
	}
	if nextRetry.Valid && nextRetry.String != "" {
		t, err := parseTime(nextRetry.String)
		if err != nil {
			return SECXBRLSyncState{}, false, err
		}
		st.NextRetryAt = &t
	}
	if st.UpdatedAt, err = parseTime(updatedStr); err != nil {
		return SECXBRLSyncState{}, false, err
	}
	return st, true, nil
}

// SaveSECXBRLFactsAndSyncState 在单事务内按版本追加/补齐 XBRL 事实行并更新同步状态（D2）：
//   - 按 (cik, taxonomy, concept, unit, start_date, end_date, accn) 主键存储，绝不删除修订前的旧 accn 行；
//   - 若同一 accn 后来从 submissions 拿到了精确 accepted_at，仅补齐空的 accepted_at，绝不篡改 val_text。
func (s *Store) SaveSECXBRLFactsAndSyncState(ctx context.Context, st SECXBRLSyncState, facts []SECXBRLFactRow) error {
	if st.CIK == "" || st.SyncState == "" {
		return errors.New("store: cik and sync_state are required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin save xbrl facts: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if len(facts) > 0 {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO sec_xbrl_facts
			(cik, taxonomy, concept, unit, start_date, end_date, form, accn, filed_date, accepted_at, val_text)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(cik, taxonomy, concept, unit, start_date, end_date, accn) DO UPDATE SET
				accepted_at = CASE
					WHEN sec_xbrl_facts.accepted_at = '' AND excluded.accepted_at != '' THEN excluded.accepted_at
					ELSE sec_xbrl_facts.accepted_at
				END`)
		if err != nil {
			return fmt.Errorf("store: prepare sec_xbrl_facts upsert: %w", err)
		}
		defer stmt.Close()

		for _, f := range facts {
			if _, err := stmt.ExecContext(ctx,
				f.CIK, f.Taxonomy, f.Concept, f.Unit, f.StartDate, f.EndDate,
				f.Form, f.Accn, f.FiledDate, f.AcceptedAt, f.ValText); err != nil {
				return fmt.Errorf("store: upsert sec_xbrl_fact %s %s: %w", f.CIK, f.Concept, err)
			}
		}
	}

	var firstSeen, nextRetry any
	if st.FirstSeenAt != nil {
		firstSeen = st.FirstSeenAt.UTC().Format(time.RFC3339Nano)
	}
	if st.NextRetryAt != nil {
		nextRetry = st.NextRetryAt.UTC().Format(time.RFC3339Nano)
	}
	ts := s.clock().UTC().Format(time.RFC3339Nano)
	if !st.UpdatedAt.IsZero() {
		ts = st.UpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sec_xbrl_sync_state
		(cik, synced_accn, pending_accn, pending_form, pending_filed, sync_state, first_seen_at, next_retry_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT(cik) DO UPDATE SET
			synced_accn=excluded.synced_accn,
			pending_accn=excluded.pending_accn,
			pending_form=excluded.pending_form,
			pending_filed=excluded.pending_filed,
			sync_state=excluded.sync_state,
			first_seen_at=excluded.first_seen_at,
			next_retry_at=excluded.next_retry_at,
			updated_at=excluded.updated_at`,
		st.CIK, st.SyncedAccn, st.PendingAccn, st.PendingForm, st.PendingFiled,
		st.SyncState, firstSeen, nextRetry, ts); err != nil {
		return fmt.Errorf("store: upsert sec_xbrl_sync_state: %w", err)
	}
	return tx.Commit()
}

// ListSECXBRLFacts 返回某 CIK 已缓存的全部多版本财务事实行，供上层按 accepted_at <= as_of 时点选值。
func (s *Store) ListSECXBRLFacts(ctx context.Context, cik string) ([]SECXBRLFactRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT cik, taxonomy, concept, unit, start_date, end_date,
		form, accn, filed_date, accepted_at, val_text
		FROM sec_xbrl_facts WHERE cik=?
		ORDER BY concept ASC, end_date ASC, accn ASC`, cik)
	if err != nil {
		return nil, fmt.Errorf("store: list sec_xbrl_facts: %w", err)
	}
	defer rows.Close()

	var out []SECXBRLFactRow
	for rows.Next() {
		var f SECXBRLFactRow
		if err := rows.Scan(&f.CIK, &f.Taxonomy, &f.Concept, &f.Unit, &f.StartDate, &f.EndDate,
			&f.Form, &f.Accn, &f.FiledDate, &f.AcceptedAt, &f.ValText); err != nil {
			return nil, fmt.Errorf("store: scan sec_xbrl_fact: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
