// Package abusetriage is an Elythia server plugin that asks the Claude API to
// do a first pass over each abuse report and shows the result on the report's
// card in the control panel.
//
// 出力は提案として表示するだけで、凍結・削除・解決などの操作は一切しない。
// 設定 (モデル・1 日の上限・材料を読むモデレーター・送る公開範囲) と API キーは、
// 全て管理画面 (`/admin/plugin/abuse-triage/`) から行う。
package abusetriage

import (
	"time"

	"github.com/elythia-network/elythia/plugin"
)

// Name is the plugin name. URL のパス・キュー・schema に使われる。
const Name = "abuse-triage"

// Plugin is the entry point referenced by the generated registration code.
var Plugin = plugin.Definition{
	Name:         Name,
	Version:      "0.1.0",
	APIVersion:   plugin.APIVersion,
	Migrations:   migrations,
	Routes:       routes,
	AbuseReports: abuseReports,
	Secrets: []plugin.SecretSpec{
		{Name: secretAPIKey, Description: "Claude API の API キー (sk-ant-...)"},
	},
}

const secretAPIKey = "apiKey"

// now is the clock. テストで 1 日の上限の窓を決めるために差し替える。
var now = time.Now

var migrations = []plugin.Migration{
	{Version: 1, SQL: `
CREATE TABLE settings (
	id         smallint PRIMARY KEY CHECK (id = 1),
	data       jsonb NOT NULL,
	updated_at timestamptz NOT NULL DEFAULT now()
);

-- 通報ごとの一次整理。通報の ID を主キーにして、at-least-once で同じイベントが
-- もう一度届いても二重に API を呼ばないようにする。
--
-- status:
--   none     まだ整理していない (解決のイベントだけが先に届いた)
--   running  整理している最中 (claimed_at が古ければ、落ちた worker の残りとして取り直す)
--   retry    一時的な失敗。次の再試行で取り直す
--   done     整理できた (result に出力)
--   failed   繰り返しても直らない失敗 (reason に理由)
--   skipped  整理しなかった (無効・未設定・上限。reason に理由)
--
-- resolved / resolved_as / resolved_at は解決のイベントで書く。同じ対象への
-- 過去の通報とその扱い (モデレーターの判断) を、次の整理の材料にするため。
CREATE TABLE triage (
	report_id      text PRIMARY KEY,
	target_user_id text NOT NULL DEFAULT '',
	remote         boolean NOT NULL DEFAULT false,
	status         text NOT NULL,
	reason         text NOT NULL DEFAULT '',
	model          text NOT NULL DEFAULT '',
	result         jsonb,
	claimed_at     timestamptz,
	finished_at    timestamptz,
	resolved       boolean NOT NULL DEFAULT false,
	resolved_as    text NOT NULL DEFAULT '',
	resolved_at    timestamptz,
	created_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX triage_target ON triage (target_user_id, created_at);

-- Claude API を呼んだ記録。呼ぶ前に 1 行を取り置き、1 日の上限を数える。
-- 応答が来たら token の数を書き足す。
CREATE TABLE calls (
	id                    bigserial PRIMARY KEY,
	at                    timestamptz NOT NULL,
	report_id             text NOT NULL,
	model                 text NOT NULL,
	-- model は応答したモデル (server-side fallback で変わる)。requested_model は
	-- 要求したモデルで、model の単価を知らないときの費用の目安に使う。
	requested_model       text NOT NULL,
	input_tokens          bigint NOT NULL DEFAULT 0,
	output_tokens         bigint NOT NULL DEFAULT 0,
	cache_creation_tokens bigint NOT NULL DEFAULT 0,
	cache_read_tokens     bigint NOT NULL DEFAULT 0,
	stop_reason           text NOT NULL DEFAULT '',
	error                 text NOT NULL DEFAULT ''
);
CREATE INDEX calls_at ON calls (at);
`},
}
