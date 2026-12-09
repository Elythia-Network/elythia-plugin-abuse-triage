package abusetriage

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/elythia-network/elythia/plugin"
)

/*
 * ルート。
 *
 * 通報のカードと管理画面はモデレーター以上にしか出ないが、それは UI の都合で
 * しかないので、ここで必ず確かめる。一次整理と設定を読むのはモデレーター以上、
 * 設定を変えるのは管理者だけ (API キーの費用と、通報の内容を外部へ送るかを
 * 決めるため)。
 */

func routes(pctx plugin.Context, r plugin.Router) error {
	rt := &router{pctx: pctx}
	r.POST("/triage", requireModerator(rt.routeTriage))
	r.POST("/admin/state", requireModerator(rt.routeState))
	r.POST("/admin/settings", requireAdmin(rt.routeSaveSettings))
	return nil
}

type router struct{ pctx plugin.Context }

func requireModerator(h plugin.Handler) plugin.Handler {
	return func(req plugin.Request) (any, error) {
		if !req.IsModerator() && !req.IsAdministrator() {
			return nil, plugin.Errorf(http.StatusForbidden, "権限がありません")
		}
		return h(req)
	}
}

func requireAdmin(h plugin.Handler) plugin.Handler {
	return func(req plugin.Request) (any, error) {
		if !req.IsAdministrator() {
			return nil, plugin.Errorf(http.StatusForbidden, "管理者だけが変更できます")
		}
		return h(req)
	}
}

func badRequest(format string, args ...any) error {
	return plugin.Errorf(http.StatusBadRequest, format, args...)
}

// routeTriage returns the triage of one report. 行が無ければ status "none"。
func (rt *router) routeTriage(req plugin.Request) (any, error) {
	var body struct {
		ReportID string `json:"reportId"`
	}
	if err := req.Bind(&body); err != nil || body.ReportID == "" {
		return nil, badRequest("reportId がありません")
	}
	row, err := loadRow(req.Context(), rt.pctx.Storage().DB(), body.ReportID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return &Row{ReportID: body.ReportID, Status: statusNone}, nil
	}
	if row.Status == statusRunning && now().Sub(row.claimedAt) > staleClaim {
		// 取り直す試行が来ないまま残った running。整理中と出し続けない。
		row.Status, row.Reason = statusRetry, reasonInterrupted
	}
	return row, nil
}

// Price is USD per million tokens.
type Price struct {
	Input      float64 `json:"input"`
	CacheWrite float64 `json:"cacheWrite"`
	CacheRead  float64 `json:"cacheRead"`
	Output     float64 `json:"output"`
}

// prices are the list prices (2026-11-03 時点の公式の価格)。Haiku 5.5 は入力が
// 10 万 token を超えると高くなるが、1 件の通報の材料はそこまで届かないので
// 安い方だけを持つ。画面の目安に使うだけで、請求の正しさは保証しない。
var prices = map[string]Price{
	"claude-haiku-5-5":  {0.10, 0.125, 0.01, 0.50},
	"claude-sonnet-5-5": {2, 2.50, 0.10, 10},
	"claude-opus-5-5":   {4, 5, 0.20, 20},
}

// priceOf is the price of the model that answered, or of the requested model
// when the answering one is not in the table (server-side fallback で表に無い
// モデルが応答したとき)。どちらも知らなければ 0 になる。
func priceOf(model, requested string) Price {
	if p, ok := prices[model]; ok {
		return p
	}
	return prices[requested]
}

type modelOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Price Price  `json:"price"`
}

type usageSummary struct {
	// Calls24h is the number of calls in the last 24 hours (the daily limit
	// counts the same window).
	Calls24h int `json:"calls24h"`
	// Calls30d and CostUSD30d cover the last 30 days.
	Calls30d   int     `json:"calls30d"`
	CostUSD30d float64 `json:"costUsd30d"`
	// Outcomes counts the triage rows of the last 30 days by status.
	Outcomes map[string]int `json:"outcomes"`
}

type stateResponse struct {
	Settings  Settings      `json:"settings"`
	Models    []modelOption `json:"models"`
	CanEdit   bool          `json:"canEdit"`
	Moderator *moderator    `json:"moderator"`
	Usage     usageSummary  `json:"usage"`
}

type moderator struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	// Valid is false when the account cannot read reports (権限が外れた・
	// 凍結された・消された)。
	Valid bool `json:"valid"`
}

func (rt *router) routeState(req plugin.Request) (any, error) {
	ctx := req.Context()
	db := rt.pctx.Storage().DB()
	s, err := loadSettings(ctx, db)
	if err != nil {
		return nil, err
	}
	res := &stateResponse{Settings: s, CanEdit: req.IsAdministrator()}
	for _, m := range Models {
		res.Models = append(res.Models, modelOption{ID: m.ID, Label: m.Label, Price: prices[m.ID]})
	}
	if s.ModeratorID != "" {
		res.Moderator = rt.checkModerator(ctx, s.ModeratorID)
	}
	if res.Usage, err = loadUsage(ctx, rt.pctx); err != nil {
		return nil, err
	}
	return res, nil
}

// checkModerator asks the API, as that account, who it is.
func (rt *router) checkModerator(ctx context.Context, id string) *moderator {
	m := &moderator{ID: id}
	raw, err := readOnly{c: rt.pctx.API().AsUser(id)}.Call(ctx, "i", map[string]any{})
	if err != nil {
		return m
	}
	var u apiUser
	if json.Unmarshal(raw, &u) != nil {
		return m
	}
	m.Username = u.Username
	m.Valid = u.IsModerator || u.IsAdmin
	return m
}

func loadUsage(ctx context.Context, pctx plugin.Context) (usageSummary, error) {
	db := pctx.Storage().DB()
	t := now()
	u := usageSummary{Outcomes: map[string]int{}}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM calls WHERE at > $1`, t.Add(-24*time.Hour)).Scan(&u.Calls24h); err != nil {
		return u, fmt.Errorf("count calls: %w", err)
	}
	rows, err := db.QueryContext(ctx, `
SELECT model, requested_model, count(*), sum(input_tokens), sum(output_tokens), sum(cache_creation_tokens), sum(cache_read_tokens)
FROM calls WHERE at > $1 GROUP BY model, requested_model`, t.Add(-30*24*time.Hour))
	if err != nil {
		return u, fmt.Errorf("sum calls: %w", err)
	}
	defer rows.Close() //nolint:errcheck // 読み取りだけ
	for rows.Next() {
		var (
			model, requested string
			n                int
			in, out, w, r    int64
		)
		if err := rows.Scan(&model, &requested, &n, &in, &out, &w, &r); err != nil {
			return u, err
		}
		u.Calls30d += n
		p := priceOf(model, requested)
		u.CostUSD30d += (float64(in)*p.Input + float64(out)*p.Output + float64(w)*p.CacheWrite + float64(r)*p.CacheRead) / 1e6
	}
	if err := rows.Err(); err != nil {
		return u, err
	}
	orows, err := db.QueryContext(ctx, `SELECT status, count(*) FROM triage WHERE created_at > $1 GROUP BY status`, t.Add(-30*24*time.Hour))
	if err != nil {
		return u, fmt.Errorf("count triage: %w", err)
	}
	defer orows.Close() //nolint:errcheck // 読み取りだけ
	for orows.Next() {
		var (
			status string
			n      int
		)
		if err := orows.Scan(&status, &n); err != nil {
			return u, err
		}
		u.Outcomes[status] = n
	}
	return u, orows.Err()
}

func (rt *router) routeSaveSettings(req plugin.Request) (any, error) {
	ctx := req.Context()
	db := rt.pctx.Storage().DB()
	var body struct {
		Settings json.RawMessage `json:"settings"`
	}
	if err := req.Bind(&body); err != nil || len(body.Settings) == 0 || string(body.Settings) == "null" {
		return nil, badRequest("設定を読めません")
	}
	// 今の設定の上に重ねる。後から足した項目を知らない古い画面から保存しても、
	// その項目が黙ってゼロ値に戻らないようにするため。
	s, err := loadSettings(ctx, db)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body.Settings, &s); err != nil {
		return nil, badRequest("設定を読めません")
	}
	if err := s.validate(); err != nil {
		return nil, badRequest("%s", err.Error())
	}
	if s.ModeratorID != "" {
		if m := rt.checkModerator(ctx, s.ModeratorID); !m.Valid {
			return nil, badRequest("通報を読むアカウントは、このサーバーのモデレーターか管理者にしてください")
		}
	}
	if err := saveSettings(ctx, db, s); err != nil {
		return nil, err
	}
	return rt.routeState(req)
}
