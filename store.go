package abusetriage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Row statuses. 意味は migration のコメントにある。
const (
	statusNone    = "none"
	statusRunning = "running"
	statusRetry   = "retry"
	statusDone    = "done"
	statusFailed  = "failed"
	statusSkipped = "skipped"
)

// Reasons stored with skipped / failed / retry rows. 画面はこの値で文言を選ぶ。
const (
	reasonDisabled      = "disabled"
	reasonNotConfigured = "not_configured"
	reasonNoAPIKey      = "no_api_key"
	reasonLimit         = "limit"
	reasonNotFound      = "report_not_found"
	reasonRefusal       = "refusal"
	reasonTruncated     = "truncated"
	reasonInvalidOutput = "invalid_output"
	reasonAPIError      = "api_error"
	reasonTransient     = "transient"
	// reasonInterrupted is shown (not stored) for a running row older than
	// staleClaim: 整理の途中でプロセスが落ちた。
	reasonInterrupted = "interrupted"
)

// staleClaim is how long a running row is trusted. これより古い running は、
// 途中で落ちた worker の残りとして取り直す。
//
// 1 回の呼び出しの期限 (requestTimeout) と材料集めの期限 (collectTimeout)
// の和より長く、かつキューの再試行の窓より短くする。再試行は初回を含めて
// 5 回・10 秒起点の指数バックオフで、最後の試行は最初の試行から 150 秒以上
// 後に来る。最初の試行で落ちた worker の running は、最後の試行までに取り直せる。
//
// 後の方の試行 (例えば 4 回目) の最中にプロセスが強制終了されると、残りの
// 試行までの間隔がこれより短く、running のまま残ることがある (ctx の取り消し
// なら record が書くので残らない)。そうした行は、カードに「中断」と出す
// (routeTriage)。
//
// 取り直された古い試行は、claim の token が合わないので結果を書けない
// (finish)。期限の見積もりが外れても、新しい結果を上書きしない。
const staleClaim = 120 * time.Second

// errBusy means another worker is triaging the same report right now. 再試行
// させて、相手が終わった後の状態を見る。
var errBusy = errors.New("abuse-triage: report is being triaged by another worker")

// claim takes the report for triage. 取れたら token (取った時刻) を返す。
// 整理が済んでいる (done / failed / skipped) なら ok=false。token は finish に
// 渡し、取り直された後の古い試行が結果を書かないようにする。
func claim(ctx context.Context, db *sql.DB, reportID, targetUserID string, remote bool) (token time.Time, ok bool, err error) {
	// DB の timestamptz はマイクロ秒までなので、token もそこで丸めて比べる。
	t := now().UTC().Truncate(time.Microsecond)
	// 行が無ければ running で作る。あれば、取り直してよい状態のときだけ
	// running に変える。どちらも 1 文で行い、同時に届いた 2 つが両方取ることは無い。
	res, err := db.ExecContext(ctx, `
INSERT INTO triage (report_id, target_user_id, remote, status, claimed_at, created_at)
VALUES ($1, $2, $3, 'running', $4, $4)
ON CONFLICT (report_id) DO UPDATE SET
	status = 'running',
	claimed_at = EXCLUDED.claimed_at,
	target_user_id = EXCLUDED.target_user_id,
	remote = EXCLUDED.remote,
	reason = ''
WHERE triage.status IN ('none', 'retry')
	OR (triage.status = 'running' AND triage.claimed_at < $5)`,
		reportID, targetUserID, remote, t, t.Add(-staleClaim))
	if err != nil {
		return time.Time{}, false, fmt.Errorf("claim report: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return time.Time{}, false, err
	}
	if n == 1 {
		return t, true, nil
	}
	var status string
	if err := db.QueryRowContext(ctx, `SELECT status FROM triage WHERE report_id = $1`, reportID).Scan(&status); err != nil {
		return time.Time{}, false, fmt.Errorf("read claim: %w", err)
	}
	if status == statusRunning {
		return time.Time{}, false, errBusy
	}
	return time.Time{}, false, nil
}

// finish records the outcome of a claimed report. 行がまだ token の試行の
// ものであるときだけ書く。取り直された後の古い試行の結果は捨てる。
func finish(ctx context.Context, db *sql.DB, reportID string, token time.Time, status, reason, model string, result *Result) error {
	var raw []byte
	if result != nil {
		var err error
		if raw, err = json.Marshal(result); err != nil {
			return err
		}
	}
	_, err := db.ExecContext(ctx, `
UPDATE triage SET status = $2, reason = $3, model = $4, result = $5, finished_at = $6
WHERE report_id = $1 AND status = 'running' AND claimed_at = $7`, reportID, status, reason, model, raw, now(), token)
	if err != nil {
		return fmt.Errorf("finish triage: %w", err)
	}
	return nil
}

// markResolved records how a report was resolved. 作成のイベントより先に
// 届いたら、まだ整理していない行 (none) として作る。
func markResolved(ctx context.Context, db *sql.DB, reportID, targetUserID string, remote bool, resolvedAs string) error {
	_, err := db.ExecContext(ctx, `
INSERT INTO triage (report_id, target_user_id, remote, status, resolved, resolved_as, resolved_at, created_at)
VALUES ($1, $2, $3, 'none', true, $4, $5, $5)
ON CONFLICT (report_id) DO UPDATE SET resolved = true, resolved_as = EXCLUDED.resolved_as, resolved_at = EXCLUDED.resolved_at`,
		reportID, targetUserID, remote, resolvedAs, now())
	if err != nil {
		return fmt.Errorf("mark resolved: %w", err)
	}
	return nil
}

// PastReport is an earlier report against the same user that a moderator
// resolved. 本体の API には対象で絞る口が無いので、自分の記録から作る。
//
// 渡すのはモデレーターの判断 (解決の種類と時刻) だけにする。前の整理の出力
// (深刻度など) は、通報の本文で誘導されうるモデルの出力なので、次の整理の
// 材料に戻さない。
type PastReport struct {
	ResolvedAt time.Time `json:"resolvedAt"`
	ResolvedAs string    `json:"resolvedAs"`
}

const maxPastReports = 10

func pastReports(ctx context.Context, db *sql.DB, targetUserID, exceptReportID string) ([]PastReport, error) {
	rows, err := db.QueryContext(ctx, `
SELECT resolved_at, resolved_as
FROM triage
WHERE target_user_id = $1 AND report_id <> $2 AND resolved AND resolved_at IS NOT NULL
ORDER BY resolved_at DESC
LIMIT $3`, targetUserID, exceptReportID, maxPastReports)
	if err != nil {
		return nil, fmt.Errorf("past reports: %w", err)
	}
	defer rows.Close() //nolint:errcheck // 読み取りだけ
	var out []PastReport
	for rows.Next() {
		var p PastReport
		if err := rows.Scan(&p.ResolvedAt, &p.ResolvedAs); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// limitLock is the advisory lock key that serializes reserving a call. 同時に
// 届いた通報が、どれも「まだ残っている」と読んで上限を超えないようにする。
const limitLock = 0x61627573 // "abus"

// reserveCall counts the calls in the last 24 hours and, if below limit,
// records a new one. 取り置けたら行の ID を返す。上限なら 0。
func reserveCall(ctx context.Context, db *sql.DB, reportID, model string, limit int) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck // Commit の後は何もしない
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, limitLock); err != nil {
		return 0, fmt.Errorf("lock calls: %w", err)
	}
	t := now()
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM calls WHERE at > $1`, t.Add(-24*time.Hour)).Scan(&n); err != nil {
		return 0, fmt.Errorf("count calls: %w", err)
	}
	if n >= limit {
		return 0, nil
	}
	var id int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO calls (at, report_id, model, requested_model) VALUES ($1, $2, $3, $3) RETURNING id`, t, reportID, model).Scan(&id); err != nil {
		return 0, fmt.Errorf("reserve call: %w", err)
	}
	return id, tx.Commit()
}

// Usage is the token counts of one call.
type Usage struct {
	Input, Output, CacheCreation, CacheRead int64
	StopReason                              string
	Error                                   string
	// Model is the model that answered. server-side fallback が起きると、
	// 要求したモデルと違う。空なら応答が無かった。
	Model string
}

func (u Usage) modelOr(requested string) string {
	if u.Model != "" {
		return u.Model
	}
	return requested
}

func recordCall(ctx context.Context, db *sql.DB, id int64, u Usage) error {
	_, err := db.ExecContext(ctx, `
UPDATE calls SET input_tokens = $2, output_tokens = $3, cache_creation_tokens = $4,
	cache_read_tokens = $5, stop_reason = $6, error = $7, model = COALESCE(NULLIF($8, ''), model)
WHERE id = $1`, id, u.Input, u.Output, u.CacheCreation, u.CacheRead, u.StopReason, u.Error, u.modelOr(""))
	if err != nil {
		return fmt.Errorf("record call: %w", err)
	}
	return nil
}

// Row is one triage row as the routes return it.
type Row struct {
	ReportID string `json:"reportId"`
	// claimedAt is when the running attempt took the row. 画面には出さない。
	claimedAt  time.Time
	Status     string     `json:"status"`
	Reason     string     `json:"reason"`
	Model      string     `json:"model"`
	Result     *Result    `json:"result"`
	FinishedAt *time.Time `json:"finishedAt"`
}

func loadRow(ctx context.Context, db *sql.DB, reportID string) (*Row, error) {
	var (
		r        Row
		raw      []byte
		finished sql.NullTime
		claimed  sql.NullTime
	)
	err := db.QueryRowContext(ctx, `
SELECT report_id, status, reason, model, result, finished_at, claimed_at FROM triage WHERE report_id = $1`,
		reportID).Scan(&r.ReportID, &r.Status, &r.Reason, &r.Model, &raw, &finished, &claimed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load triage: %w", err)
	}
	if len(raw) > 0 {
		r.Result = &Result{}
		if err := json.Unmarshal(raw, r.Result); err != nil {
			return nil, fmt.Errorf("decode triage: %w", err)
		}
	}
	if finished.Valid {
		r.FinishedAt = &finished.Time
	}
	if claimed.Valid {
		r.claimedAt = claimed.Time
	}
	return &r, nil
}
