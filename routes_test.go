package abusetriage

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/elythia-network/elythia/plugin"
	"github.com/elythia-network/elythia/plugin/plugintest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func statusOf(t *testing.T, err error) int {
	t.Helper()
	se, _ := plugin.ExtractStatusError(err)
	if se == nil {
		t.Fatalf("StatusError ではありません: %v", err)
	}
	return se.Status
}

func TestRoutes_Permissions(t *testing.T) {
	e := newEnv(t)
	r := e.h.Routes(Plugin)

	for _, path := range []string{"/triage", "/admin/state"} {
		_, err := r.Call(t, "POST "+path, plugintest.Request{UserID: "u", Body: `{"reportId":"r1"}`})
		assert.Equal(t, http.StatusForbidden, statusOf(t, err), "一般の利用者は読めない: %s", path)
		_, err = r.Call(t, "POST "+path, plugintest.Request{UserID: "m", Moderator: true, Body: `{"reportId":"r1"}`})
		assert.NoError(t, err, "モデレーターは読める: %s", path)
	}
	_, err := r.Call(t, "POST /admin/settings", plugintest.Request{UserID: "m", Moderator: true, Body: `{"settings":{"enabled":false}}`})
	assert.Equal(t, http.StatusForbidden, statusOf(t, err), "モデレーターは変えられない")
}

func TestRoutes_Triage(t *testing.T) {
	e := newEnv(t)
	r := e.h.Routes(Plugin)
	mod := plugintest.Request{UserID: "m", Moderator: true}

	mod.Body = `{"reportId":"r1"}`
	res, err := r.Call(t, "POST /triage", mod)
	require.NoError(t, err)
	assert.Equal(t, statusNone, res.(*Row).Status, "整理していない通報は none")

	e.settings(t, nil)
	e.addReport("r1", "spam1", spamComment)
	e.addNote("note00000001", "spam1", "public", "x")
	e.claude.queue(okReply(goodOutput()))
	require.NoError(t, e.report(t, "r1", "spam1", false))
	res, err = r.Call(t, "POST /triage", mod)
	require.NoError(t, err)
	row := res.(*Row)
	assert.Equal(t, statusDone, row.Status)
	assert.Equal(t, "silence", row.Result.SuggestedAction)
	assert.NotNil(t, row.FinishedAt)

	mod.Body = `{}`
	_, err = r.Call(t, "POST /triage", mod)
	assert.Equal(t, http.StatusBadRequest, statusOf(t, err))
}

func TestRoutes_SaveSettings(t *testing.T) {
	e := newEnv(t)
	r := e.h.Routes(Plugin)
	admin := func(body string) (any, error) {
		return r.Call(t, "POST /admin/settings", plugintest.Request{UserID: "a", Administrator: true, Body: body})
	}

	res, err := admin(`{"settings":{"enabled":true,"model":"claude-sonnet-5-5","moderatorId":"mod1","dailyLimit":20}}`)
	require.NoError(t, err)
	st := res.(*stateResponse)
	assert.Equal(t, "claude-sonnet-5-5", st.Settings.Model)
	assert.Equal(t, 20, st.Settings.DailyLimit)
	require.NotNil(t, st.Moderator)
	assert.True(t, st.Moderator.Valid)
	assert.Equal(t, "mod", st.Moderator.Username)
	assert.True(t, st.CanEdit)
	assert.Len(t, st.Models, 3)

	// 送らなかった項目は今の値のまま残る。
	res, err = admin(`{"settings":{"sendFollowers":true}}`)
	require.NoError(t, err)
	assert.Equal(t, "claude-sonnet-5-5", res.(*stateResponse).Settings.Model)
	assert.True(t, res.(*stateResponse).Settings.SendFollowers)

	bad := []string{
		`{"settings":{"model":"claude-fable-5-2"}}`,
		`{"settings":{"dailyLimit":-1}}`,
		`{"settings":{"dailyLimit":100000}}`,
		`{"settings":{"enabled":true,"moderatorId":""}}`,
		`{"settings":{"moderatorId":"nobody"}}`,
		`{"settings":null}`,
		`not json`,
	}
	for _, body := range bad {
		_, err := admin(body)
		assert.Equal(t, http.StatusBadRequest, statusOf(t, err), body)
	}

	// 一般の利用者はモデレーターにできない。
	e.api.users["plain"] = map[string]any{"id": "plain", "username": "plain"}
	_, err = admin(`{"settings":{"moderatorId":"plain"}}`)
	assert.Equal(t, http.StatusBadRequest, statusOf(t, err))
}

func TestRoutes_StateUsage(t *testing.T) {
	e := newEnv(t)
	e.settings(t, nil)
	e.addReport("r1", "spam1", spamComment)
	e.addNote("note00000001", "spam1", "public", "x")
	e.claude.queue(okReply(goodOutput()))
	require.NoError(t, e.report(t, "r1", "spam1", false))

	r := e.h.Routes(Plugin)
	res, err := r.Call(t, "POST /admin/state", plugintest.Request{UserID: "m", Moderator: true})
	require.NoError(t, err)
	st := res.(*stateResponse)
	assert.False(t, st.CanEdit, "モデレーターは見るだけ")
	assert.Equal(t, 1, st.Usage.Calls24h)
	assert.Equal(t, 1, st.Usage.Calls30d)
	assert.Equal(t, 1, st.Usage.Outcomes[statusDone])
	// 1200 入力 + 800 cache 読み + 300 出力 (Haiku 5.5)。
	want := (1200*0.10 + 800*0.01 + 300*0.50) / 1e6
	assert.InDelta(t, want, st.Usage.CostUSD30d, 1e-12)

	raw, err := json.Marshal(st)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "sk-ant", "API キーを返さない")
}

func TestRoutes_StateInvalidModerator(t *testing.T) {
	e := newEnv(t)
	e.settings(t, func(s *Settings) { s.ModeratorID = "gone" })
	r := e.h.Routes(Plugin)
	res, err := r.Call(t, "POST /admin/state", plugintest.Request{UserID: "m", Moderator: true})
	require.NoError(t, err)
	assert.False(t, res.(*stateResponse).Moderator.Valid, "権限の外れたアカウントは画面で知らせる")
}

func TestRoutes_CostOfUnknownFallbackModel(t *testing.T) {
	e := newEnv(t)
	e.settings(t, func(s *Settings) { s.Model = "claude-sonnet-5-5" })
	e.addReport("r1", "spam1", spamComment)
	e.addNote("note00000001", "spam1", "public", "x")
	out, _ := json.Marshal(goodOutput())
	e.claude.queue(contentReply("claude-unknown-fallback", []map[string]any{
		{"type": "fallback", "from": map[string]any{"model": "claude-sonnet-5-5"}, "to": map[string]any{"model": "claude-unknown-fallback"}, "trigger": map[string]any{"type": "refusal"}},
		{"type": "text", "text": string(out)},
	}))
	require.NoError(t, e.report(t, "r1", "spam1", false))

	r := e.h.Routes(Plugin)
	res, err := r.Call(t, "POST /admin/state", plugintest.Request{UserID: "m", Moderator: true})
	require.NoError(t, err)
	// 1000 入力 + 200 出力を、要求した Sonnet 5.5 の単価で数える。
	want := (1000*2.0 + 200*10.0) / 1e6
	assert.InDelta(t, want, res.(*stateResponse).Usage.CostUSD30d, 1e-12, "表に無いモデルでも費用を 0 にしない")
}

func TestRoutes_InterruptedRunningRow(t *testing.T) {
	e := newEnv(t)
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	setClock(t, base)
	_, ok, err := claim(context.Background(), e.db, "r1", "spam1", false)
	require.NoError(t, err)
	require.True(t, ok)
	r := e.h.Routes(Plugin)
	mod := plugintest.Request{UserID: "m", Moderator: true, Body: `{"reportId":"r1"}`}

	res, err := r.Call(t, "POST /triage", mod)
	require.NoError(t, err)
	assert.Equal(t, statusRunning, res.(*Row).Status, "取ったばかりなら整理中")

	setClock(t, base.Add(staleClaim+time.Second))
	res, err = r.Call(t, "POST /triage", mod)
	require.NoError(t, err)
	assert.Equal(t, reasonInterrupted, res.(*Row).Reason, "取り直されないまま古くなった running は中断と出す")
}

func TestTriage_CollectHasDeadline(t *testing.T) {
	e := newEnv(t)
	e.settings(t, nil)
	e.addReport("r1", "spam1", spamComment)
	var left time.Duration
	e.api.onCall = func(ctx context.Context) {
		if dl, ok := ctx.Deadline(); ok && left == 0 {
			left = time.Until(dl)
		}
	}
	e.claude.queue(okReply(goodOutput()))
	require.NoError(t, e.report(t, "r1", "spam1", false))
	assert.Greater(t, left, time.Duration(0), "材料集めに期限を付ける")
	assert.LessOrEqual(t, left, collectTimeout)
}
