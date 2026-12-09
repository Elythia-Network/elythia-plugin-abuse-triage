package abusetriage

import (
	"context"
	"errors"
	"time"

	"github.com/elythia-network/elythia/plugin"
)

/*
 * 通報のイベント (Elythia #3182) の handler。
 *
 * handler は本体の通報の処理から切り離されたキューの worker で呼ばれるので、
 * ここで失敗しても通報の受け付けや解決には影響しない。失敗は自分の行に残し、
 * 一時的なものだけエラーを返して再試行させる。
 */

// finishTimeout bounds writing the outcome after the job's context is gone.
const finishTimeout = 10 * time.Second

// collectTimeout bounds gathering the material and reserving the call.
const collectTimeout = 20 * time.Second

func abuseReports(pctx plugin.Context, a plugin.AbuseReports) error {
	t := &triager{pctx: pctx}
	a.Handle(t.handle)
	return nil
}

type triager struct {
	pctx plugin.Context
}

func (t *triager) handle(ctx context.Context, ev plugin.AbuseReportEvent) error {
	switch ev.Type {
	case plugin.AbuseReportCreated:
		return t.triage(ctx, ev)
	case plugin.AbuseReportResolved:
		return markResolved(ctx, t.pctx.Storage().DB(), ev.ReportID, ev.TargetUserID, ev.Remote, ev.ResolvedAs)
	default:
		// 今後増える種類は無視する。
		return nil
	}
}

func (t *triager) triage(ctx context.Context, ev plugin.AbuseReportEvent) error {
	db := t.pctx.Storage().DB()
	token, ok, err := claim(ctx, db, ev.ReportID, ev.TargetUserID, ev.Remote)
	if err != nil || !ok {
		return err
	}
	// 結果は、ジョブの ctx が取り消された後 (停止や再デプロイ) でも書く。
	// 書けないと行が running のまま残り、API を呼んだ結果も失われるため。
	record := func(status, reason, model string, result *Result) error {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
		defer cancel()
		return finish(c, db, ev.ReportID, token, status, reason, model, result)
	}
	skip := func(reason string) error {
		return record(statusSkipped, reason, "", nil)
	}
	retry := func(reason string, cause error) error {
		if err := record(statusRetry, reason, "", nil); err != nil {
			return errors.Join(cause, err)
		}
		return cause
	}

	s, err := loadSettings(ctx, db)
	if err != nil {
		return retry(reasonTransient, err)
	}
	if !s.Enabled {
		return skip(reasonDisabled)
	}
	if s.ModeratorID == "" {
		return skip(reasonNotConfigured)
	}
	model, ok := findModel(s.Model)
	if !ok {
		model = Models[0]
	}
	client, err := newClient(ctx, t.pctx)
	if err != nil {
		if errors.Is(err, plugin.ErrSecretNotSet) || errors.Is(err, plugin.ErrSecretsUnavailable) {
			return skip(reasonNoAPIKey)
		}
		// 復号できない (鍵が変わった) は、運営者が直せば通るので再試行させる。
		return retry(reasonTransient, err)
	}

	// 材料集めから上限の予約までに期限を付ける。DB や本体が遅いと、呼び出しの
	// 期限と合わせて staleClaim を超え、別の試行に取り直されて二重に課金される。
	cctx, cancelCollect := context.WithTimeout(ctx, collectTimeout)
	defer cancelCollect()
	api := readOnly{c: t.pctx.API().AsUser(s.ModeratorID)}
	report, err := fetchReport(cctx, api, ev.ReportID)
	if errors.Is(err, errReportNotFound) {
		// 読み取り用のレプリカの遅れで、作られた直後はまだ見えないことがある。
		return retry(reasonNotFound, err)
	}
	if err != nil {
		return retry(reasonTransient, err)
	}
	meta, err := fetchMeta(cctx, api)
	if err != nil {
		return retry(reasonTransient, err)
	}
	past, err := pastReports(cctx, db, report.TargetUserID, ev.ReportID)
	if err != nil {
		return retry(reasonTransient, err)
	}
	material, sent, err := collect(cctx, api, s, report, meta, ev.Remote, past)
	if err != nil {
		return retry(reasonTransient, err)
	}

	callID, err := reserveCall(cctx, db, ev.ReportID, model.ID, s.DailyLimit)
	if err != nil {
		return retry(reasonTransient, err)
	}
	if callID == 0 {
		return skip(reasonLimit)
	}
	result, usage, askErr := ask(ctx, client, model, meta.ServerRules, material, sent)
	rc, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancel()
	if err := recordCall(rc, db, callID, usage); err != nil {
		t.pctx.Logger().Warn("abuse-triage: record call", "error", err)
	}
	var f *failure
	switch {
	case askErr == nil:
		return record(statusDone, "", usage.modelOr(model.ID), result)
	case errors.As(askErr, &f):
		t.pctx.Logger().Warn("abuse-triage: triage failed", "report", ev.ReportID, "reason", f.reason, "error", usage.Error)
		return record(statusFailed, f.reason, usage.modelOr(model.ID), nil)
	default:
		return retry(reasonTransient, askErr)
	}
}
