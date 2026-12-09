package abusetriage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elythia-network/elythia/plugin"
	"github.com/elythia-network/elythia/plugin/plugintest"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
)

/*
 * テストの道具。
 *
 * DB は本物の PostgreSQL を使う。本体の API と Claude API はフェイクにする。
 * Claude API は HTTP の層で差し替えるので、公式 SDK が組み立てるリクエストと
 * 応答の読み取りまで本物が通る。
 */

const testSchema = "plugin_abuse_triage_test"

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	base := fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=disable",
		envOr("TEST_DB_HOST", "localhost"), envOr("TEST_DB_PORT", "5432"),
		envOr("TEST_DB_USER", "mk"), envOr("TEST_DB_PASS", "mk"),
		envOr("TEST_DB_NAME", "misskey_test"))
	admin, err := sql.Open("pgx", base)
	require.NoError(t, err)
	defer admin.Close() //nolint:errcheck // 使い捨て
	if err := admin.Ping(); err != nil {
		if os.Getenv("MK_PLUGIN_TESTS_REQUIRE_DB") != "" {
			t.Fatalf("PostgreSQL に接続できません (MK_PLUGIN_TESTS_REQUIRE_DB が設定されているので skip しません): %v", err)
		}
		t.Skipf("PostgreSQL に接続できません: %v", err)
	}
	for _, q := range []string{`DROP SCHEMA IF EXISTS ` + testSchema + ` CASCADE`, `CREATE SCHEMA ` + testSchema} {
		_, err := admin.Exec(q)
		require.NoError(t, err)
	}
	db, err := sql.Open("pgx", base+" search_path="+testSchema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = db.Close()
		if a, err := sql.Open("pgx", base); err == nil {
			_, _ = a.Exec(`DROP SCHEMA IF EXISTS ` + testSchema + ` CASCADE`)
			_ = a.Close()
		}
	})
	return db
}

func setClock(t *testing.T, at time.Time) {
	t.Helper()
	prev := now
	now = func() time.Time { return at }
	t.Cleanup(func() { now = prev })
}

// ---- Claude API のフェイク ----

type claudeReply struct {
	status int
	body   string
	netErr error
}

type fakeClaude struct {
	mu       sync.Mutex
	replies  []claudeReply
	requests []map[string]any
	headers  []http.Header
	// deadlines records how long each request had left.
	deadlines []time.Duration
	// onRequest runs before each reply (e.g. to cancel the job's context).
	onRequest func()
}

func (f *fakeClaude) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "api.anthropic.com" {
		return nil, fmt.Errorf("unexpected host %s", req.URL.Host)
	}
	raw, _ := io.ReadAll(req.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	f.mu.Lock()
	f.requests = append(f.requests, body)
	f.headers = append(f.headers, req.Header.Clone())
	if dl, ok := req.Context().Deadline(); ok {
		f.deadlines = append(f.deadlines, time.Until(dl))
	} else {
		f.deadlines = append(f.deadlines, 0)
	}
	var r claudeReply
	if len(f.replies) == 0 {
		r = claudeReply{status: 500, body: `{"type":"error","error":{"type":"api_error","message":"no reply queued in test"}}`}
	} else {
		r = f.replies[0]
		f.replies = f.replies[1:]
	}
	hook := f.onRequest
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if r.netErr != nil {
		return nil, r.netErr
	}
	// 応答のモデルは、指定が無ければ要求したモデルにする (本物と同じ)。
	model, _ := body["model"].(string)
	respBody := strings.ReplaceAll(r.body, echoModel, model)
	return &http.Response{
		StatusCode: r.status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewBufferString(respBody)),
		Request:    req,
	}, nil
}

func (f *fakeClaude) queue(r ...claudeReply) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies = append(f.replies, r...)
}

func (f *fakeClaude) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *fakeClaude) last(t *testing.T) map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	require.NotEmpty(t, f.requests)
	return f.requests[len(f.requests)-1]
}

// echoModel in a reply body is replaced with the requested model.
const echoModel = "test-echo-model"

// messageReply builds a Messages API response whose text is out.
func messageReply(stopReason, out string) claudeReply {
	b, _ := json.Marshal(map[string]any{
		"id": "msg_test", "type": "message", "role": "assistant", "model": echoModel,
		"content":     []map[string]any{{"type": "text", "text": out}},
		"stop_reason": stopReason,
		"usage":       map[string]any{"input_tokens": 1200, "output_tokens": 300, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 800},
	})
	return claudeReply{status: 200, body: string(b)}
}

// contentReply builds a response with the given content blocks and model.
func contentReply(model string, content []map[string]any) claudeReply {
	b, _ := json.Marshal(map[string]any{
		"id": "msg_test", "type": "message", "role": "assistant", "model": model,
		"content": content, "stop_reason": "end_turn",
		"usage": map[string]any{"input_tokens": 1000, "output_tokens": 200, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0},
	})
	return claudeReply{status: 200, body: string(b)}
}

func okReply(out map[string]any) claudeReply {
	b, _ := json.Marshal(out)
	return messageReply("end_turn", string(b))
}

func goodOutput() map[string]any {
	return map[string]any{
		"summary":         "スパムの宣伝を繰り返している。",
		"severity":        "high",
		"suggestedAction": "silence",
		"matchedRules":    []map[string]any{{"rule": 2, "reason": "宣伝の連投"}},
		"evidence":        []map[string]any{{"noteId": "note00000001", "reason": "宣伝のURL"}},
		"rationale":       "同じ文面が続いている。",
	}
}

// ---- 本体の API のフェイク ----

type apiCall struct {
	As       string
	Endpoint string
	Params   map[string]any
}

type fakeAPI struct {
	mu       sync.Mutex
	calls    []apiCall
	reports  map[string]map[string]any
	notes    map[string]map[string]any
	users    map[string]map[string]any
	rules    []string
	fail     map[string]error
	localURI string
	// onCall sees each call's context (before the lock).
	onCall func(ctx context.Context)
}

func newFakeAPI() *fakeAPI {
	return &fakeAPI{
		reports:  map[string]map[string]any{},
		notes:    map[string]map[string]any{},
		users:    map[string]map[string]any{"mod1": {"id": "mod1", "username": "mod", "isModerator": true}},
		rules:    []string{"差別的な発言をしない", "宣伝を連投しない"},
		fail:     map[string]error{},
		localURI: "https://local.example",
	}
}

func (a *fakeAPI) Anonymous() plugin.Caller       { return &fakeCaller{api: a} }
func (a *fakeAPI) AsUser(id string) plugin.Caller { return &fakeCaller{api: a, as: id} }

func (a *fakeAPI) endpoints() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, c := range a.calls {
		out = append(out, c.Endpoint)
	}
	return out
}

type fakeCaller struct {
	api *fakeAPI
	as  string
}

func apiErr(endpoint string, status int) error {
	return &plugin.APIError{Endpoint: endpoint, Status: status, Body: json.RawMessage(`{"error":{"code":"X","message":"test"}}`)}
}

func (c *fakeCaller) Call(ctx context.Context, endpoint string, params any) (json.RawMessage, error) {
	a := c.api
	if a.onCall != nil {
		a.onCall(ctx)
	}
	raw, _ := json.Marshal(params)
	var p map[string]any
	_ = json.Unmarshal(raw, &p)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, apiCall{As: c.as, Endpoint: endpoint, Params: p})
	if err, ok := a.fail[endpoint]; ok {
		return nil, err
	}
	reply := func(v any) (json.RawMessage, error) { return json.Marshal(v) }
	switch endpoint {
	case "admin/abuse-user-reports":
		id, _ := p["reportId"].(string)
		if r, ok := a.reports[id]; ok {
			return reply([]any{r})
		}
		return reply([]any{})
	case "notes/show":
		id, _ := p["noteId"].(string)
		if n, ok := a.notes[id]; ok {
			return reply(n)
		}
		return nil, apiErr(endpoint, 400)
	case "meta":
		return reply(map[string]any{"uri": a.localURI, "serverRules": a.rules})
	case "i":
		if u, ok := a.users[c.as]; ok {
			return reply(u)
		}
		return nil, apiErr(endpoint, 401)
	}
	return nil, errors.New("fake api: unexpected endpoint " + endpoint)
}

// ---- 組み立て ----

type env struct {
	h      *plugintest.Harness
	api    *fakeAPI
	claude *fakeClaude
	db     *sql.DB
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{api: newFakeAPI(), claude: &fakeClaude{}, db: testDB(t)}
	e.h = plugintest.New(t).WithName(Name).WithDB(e.db).WithAPI(e.api).
		// 本体の ctx.HTTP() と同じく 30 秒で切る client を渡す。
		WithHTTPClient(&http.Client{Transport: e.claude, Timeout: 30 * time.Second}).
		WithSecrets(map[string]string{secretAPIKey: "sk-ant-test"})
	e.h.AbuseReports(Plugin)
	return e
}

func (e *env) settings(t *testing.T, mut func(*Settings)) {
	t.Helper()
	s := defaultSettings()
	s.Enabled = true
	s.ModeratorID = "mod1"
	if mut != nil {
		mut(&s)
	}
	require.NoError(t, saveSettings(context.Background(), e.db, s))
}

// addReport registers a report whose comment links the given notes.
func (e *env) addReport(id, target, comment string) {
	e.api.mu.Lock()
	defer e.api.mu.Unlock()
	e.api.reports[id] = map[string]any{
		"id": id, "createdAt": "2026-12-09T00:00:00.000Z", "comment": comment,
		"targetUserId": target, "reporterId": "rep1",
		"targetUser": map[string]any{"id": target, "username": "spammer", "host": nil, "createdAt": "2026-12-01T00:00:00.000Z", "notesCount": 120},
	}
}

func (e *env) addNote(id, user, visibility, text string) {
	e.api.mu.Lock()
	defer e.api.mu.Unlock()
	e.api.notes[id] = map[string]any{"id": id, "createdAt": "2026-12-08T00:00:00.000Z", "userId": user, "visibility": visibility, "text": text, "cw": nil, "fileIds": []string{}}
}

func (e *env) report(t *testing.T, reportID, target string, remote bool) error {
	t.Helper()
	return e.h.ReportAbuse(plugin.AbuseReportEvent{Type: plugin.AbuseReportCreated, ReportID: reportID, TargetUserID: target, ReporterID: "rep1", Remote: remote})
}

func (e *env) row(t *testing.T, reportID string) *Row {
	t.Helper()
	r, err := loadRow(context.Background(), e.db, reportID)
	require.NoError(t, err)
	require.NotNil(t, r, "行がありません: %s", reportID)
	return r
}

// userText returns the user message the model received.
func userText(t *testing.T, req map[string]any) string {
	t.Helper()
	msgs, _ := req["messages"].([]any)
	require.Len(t, msgs, 1)
	m, _ := msgs[0].(map[string]any)
	content, _ := m["content"].([]any)
	var sb strings.Builder
	for _, c := range content {
		if b, ok := c.(map[string]any); ok {
			s, _ := b["text"].(string)
			sb.WriteString(s)
		}
	}
	return sb.String()
}
