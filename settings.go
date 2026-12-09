package abusetriage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// Settings is everything the operator configures from the admin page.
//
// 1 行の jsonb に置く。読むときは既定値の上に重ねるので、後から足した項目は
// 保存し直さなくても既定値で動く。
type Settings struct {
	// Enabled turns triage on. 既定は OFF。通報の内容を外部 (Anthropic) へ
	// 送るので、運営者が選んで ON にする。
	Enabled bool `json:"enabled"`
	// Model is one of [Models].
	Model string `json:"model"`
	// ModeratorID is the local moderator (or administrator) the plugin acts as
	// to read reports and notes. プラグインが管理するアカウントはモデレーター
	// ではないので、運営者に選んでもらう。
	ModeratorID string `json:"moderatorId"`
	// DailyLimit caps the Claude API calls in any 24 hours. 0 stops calling.
	DailyLimit int `json:"dailyLimit"`
	// SendFollowers also sends followers-only notes. 既定は OFF。
	SendFollowers bool `json:"sendFollowers"`
	// SendSpecified also sends direct (specified) notes. 既定は OFF。
	SendSpecified bool `json:"sendSpecified"`
}

// Model describes one selectable model.
type Model struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// Fallback means the server-side refusal fallback is available for this
	// model. Haiku には無い。
	Fallback bool `json:"-"`
}

// Models are the models the admin page offers. 既定は先頭 (Haiku)。
//
// 自由入力にしないのは、構造化出力に対応したモデルだけを選ばせるためと、
// 費用の目安を画面に出すため。
var Models = []Model{
	{ID: "claude-haiku-5-5", Label: "Claude Haiku 5.5"},
	{ID: "claude-sonnet-5-5", Label: "Claude Sonnet 5.5", Fallback: true},
	{ID: "claude-opus-5-5", Label: "Claude Opus 5.5", Fallback: true},
}

func findModel(id string) (Model, bool) {
	i := slices.IndexFunc(Models, func(m Model) bool { return m.ID == id })
	if i < 0 {
		return Model{}, false
	}
	return Models[i], true
}

// maxDailyLimit bounds DailyLimit. 打ち間違いで桁が増えても、1 日の費用が
// 青天井にならないようにする。
const maxDailyLimit = 10000

func defaultSettings() Settings {
	return Settings{
		Model:      Models[0].ID,
		DailyLimit: 50,
	}
}

func (s Settings) validate() error {
	if _, ok := findModel(s.Model); !ok {
		return fmt.Errorf("モデルが選べるものではありません")
	}
	if s.DailyLimit < 0 || s.DailyLimit > maxDailyLimit {
		return fmt.Errorf("1日の上限は0から%dの間にしてください", maxDailyLimit)
	}
	if s.Enabled && s.ModeratorID == "" {
		return fmt.Errorf("有効にするには、通報を読むモデレーターを選んでください")
	}
	return nil
}

func loadSettings(ctx context.Context, db *sql.DB) (Settings, error) {
	s := defaultSettings()
	var raw []byte
	err := db.QueryRowContext(ctx, `SELECT data FROM settings WHERE id = 1`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil
	}
	if err != nil {
		return s, fmt.Errorf("load settings: %w", err)
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return defaultSettings(), fmt.Errorf("decode settings: %w", err)
	}
	return s, nil
}

func saveSettings(ctx context.Context, db *sql.DB, s Settings) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `
INSERT INTO settings (id, data, updated_at) VALUES (1, $1, now())
ON CONFLICT (id) DO UPDATE SET data = EXCLUDED.data, updated_at = now()`, raw)
	if err != nil {
		return fmt.Errorf("save settings: %w", err)
	}
	return nil
}
