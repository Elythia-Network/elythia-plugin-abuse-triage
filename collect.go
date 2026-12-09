package abusetriage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/elythia-network/elythia/plugin"
)

/*
 * 材料集め。
 *
 * 本体の API はすべて readOnly を通して呼ぶ。通報の本文や投稿は誰でも書けるので、
 * モデルの出力やそこから組み立てた値が、書く API へ届く経路を作らないため。
 * 書く API を足そうとしたら、この一覧を変えることになり、レビューで見える。
 */

// readEndpoints are the only endpoints this plugin calls.
var readEndpoints = map[string]bool{
	"admin/abuse-user-reports": true,
	"notes/show":               true,
	"meta":                     true,
	"i":                        true,
}

// errNotReadOnly is returned when code tries to call an endpoint outside
// readEndpoints.
var errNotReadOnly = errors.New("abuse-triage: endpoint is not in the read-only allowlist")

type readOnly struct{ c plugin.Caller }

func (r readOnly) Call(ctx context.Context, endpoint string, params any) (json.RawMessage, error) {
	if !readEndpoints[endpoint] {
		return nil, fmt.Errorf("%w: %s", errNotReadOnly, endpoint)
	}
	return r.c.Call(ctx, endpoint, params)
}

// Material is what is sent to the model about one report.
type Material struct {
	Report      ReportMaterial `json:"report"`
	Target      TargetMaterial `json:"targetUser"`
	Notes       []NoteMaterial `json:"notes"`
	OmittedNote int            `json:"omittedNotes"`
	PastReports []PastReport   `json:"pastReportsAgainstSameUser"`
}

// ReportMaterial is the report itself.
type ReportMaterial struct {
	CreatedAt string `json:"createdAt"`
	Comment   string `json:"comment"`
	// FromRemoteServer means the report came from another server (Flag).
	FromRemoteServer bool `json:"fromRemoteServer"`
	Truncated        bool `json:"truncated,omitempty"`
}

// TargetMaterial is the summary of the reported account.
type TargetMaterial struct {
	Username       string `json:"username"`
	Host           string `json:"host,omitempty"`
	Name           string `json:"name,omitempty"`
	Description    string `json:"description,omitempty"`
	CreatedAt      string `json:"createdAt"`
	NotesCount     int    `json:"notesCount"`
	FollowersCount int    `json:"followersCount"`
	FollowingCount int    `json:"followingCount"`
	IsBot          bool   `json:"isBot"`
	IsSuspended    bool   `json:"isSuspended,omitempty"`
	IsSilenced     bool   `json:"isSilenced,omitempty"`
}

// NoteMaterial is one note the report points to.
type NoteMaterial struct {
	ID         string `json:"id"`
	CreatedAt  string `json:"createdAt"`
	Visibility string `json:"visibility"`
	CW         string `json:"cw,omitempty"`
	Text       string `json:"text"`
	FileCount  int    `json:"fileCount"`
	// ByTarget means the reported account wrote this note.
	ByTarget  bool `json:"byTargetUser"`
	Truncated bool `json:"truncated,omitempty"`
}

// Limits on what is sent. 費用を抑えるために切るので、切ったら truncated を
// 立ててモデルに伝える。
const (
	maxCommentRunes     = 4000
	maxNoteRunes        = 2000
	maxDescriptionRunes = 1000
	maxNotes            = 5
	// maxNoteCalls caps notes/show calls per report. 公開範囲で外れる投稿や
	// 消えた投稿の URL を並べられても、呼び出しが増え続けないようにする。
	maxNoteCalls = 10
)

func truncate(s string, n int) (string, bool) {
	if utf8.RuneCountInString(s) <= n {
		return s, false
	}
	r := []rune(s)
	return string(r[:n]), true
}

// errReportNotFound means admin/abuse-user-reports did not return the report.
var errReportNotFound = errors.New("abuse-triage: report not found")

type apiUser struct {
	ID             string  `json:"id"`
	Username       string  `json:"username"`
	Host           *string `json:"host"`
	Name           *string `json:"name"`
	Description    *string `json:"description"`
	CreatedAt      string  `json:"createdAt"`
	NotesCount     int     `json:"notesCount"`
	FollowersCount int     `json:"followersCount"`
	FollowingCount int     `json:"followingCount"`
	IsBot          bool    `json:"isBot"`
	IsSuspended    bool    `json:"isSuspended"`
	IsSilenced     bool    `json:"isSilenced"`
	IsModerator    bool    `json:"isModerator"`
	IsAdmin        bool    `json:"isAdmin"`
}

type apiReport struct {
	ID           string   `json:"id"`
	CreatedAt    string   `json:"createdAt"`
	Comment      string   `json:"comment"`
	TargetUserID string   `json:"targetUserId"`
	TargetUser   *apiUser `json:"targetUser"`
}

type apiNote struct {
	ID         string   `json:"id"`
	CreatedAt  string   `json:"createdAt"`
	UserID     string   `json:"userId"`
	Visibility string   `json:"visibility"`
	CW         *string  `json:"cw"`
	Text       *string  `json:"text"`
	FileIDs    []string `json:"fileIds"`
}

type apiMeta struct {
	URI         string   `json:"uri"`
	ServerRules []string `json:"serverRules"`
}

func fetchReport(ctx context.Context, c readOnly, reportID string) (*apiReport, error) {
	raw, err := c.Call(ctx, "admin/abuse-user-reports", map[string]any{"reportId": reportID})
	if err != nil {
		return nil, fmt.Errorf("fetch report: %w", err)
	}
	var list []apiReport
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("decode report: %w", err)
	}
	for i := range list {
		if list[i].ID == reportID {
			return &list[i], nil
		}
	}
	return nil, errReportNotFound
}

func fetchMeta(ctx context.Context, c readOnly) (*apiMeta, error) {
	raw, err := c.Call(ctx, "meta", map[string]any{"detail": false})
	if err != nil {
		return nil, fmt.Errorf("fetch meta: %w", err)
	}
	var m apiMeta
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("decode meta: %w", err)
	}
	return &m, nil
}

var noteURLPattern = regexp.MustCompile(`https?://[^\s/]+/notes/([0-9A-Za-z]{8,32})\b`)

// localNoteIDs extracts the IDs of this server's notes linked in comment.
//
// 拾うのはこのサーバーの URL (`<uri>/notes/<id>`) だけ。本家の画面は通報に
// 投稿のこのサーバーでの URL を添え、他のサーバーからの通報 (Flag) も対象の
// 投稿 (= このサーバーの投稿) の URI を添える。他のサーバーの URL を取りに
// 行くと、通報を書いた人が選んだ URL へサーバーにリクエストを出させることに
// なるので、取りに行かない。
func localNoteIDs(comment, localURI string) []string {
	prefix := strings.ToLower(strings.TrimRight(localURI, "/")) + "/notes/"
	if localURI == "" {
		return nil
	}
	var ids []string
	seen := map[string]bool{}
	for _, m := range noteURLPattern.FindAllStringSubmatchIndex(comment, -1) {
		if !strings.HasPrefix(strings.ToLower(comment[m[0]:m[1]]), prefix) {
			continue
		}
		id := comment[m[2]:m[3]]
		if seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}

// allowedVisibility reports whether a note of visibility v may be sent.
func (s Settings) allowedVisibility(v string) bool {
	switch v {
	case "public", "home":
		return true
	case "followers":
		return s.SendFollowers
	case "specified":
		return s.SendSpecified
	default:
		// 知らない公開範囲は送らない。
		return false
	}
}

// collect gathers the material for one report.
func collect(ctx context.Context, c readOnly, s Settings, report *apiReport, meta *apiMeta, remote bool, past []PastReport) (Material, []string, error) {
	var m Material
	m.Report.CreatedAt = report.CreatedAt
	m.Report.Comment, m.Report.Truncated = truncate(report.Comment, maxCommentRunes)
	m.Report.FromRemoteServer = remote
	if u := report.TargetUser; u != nil {
		m.Target = TargetMaterial{
			Username: u.Username, CreatedAt: u.CreatedAt,
			NotesCount: u.NotesCount, FollowersCount: u.FollowersCount, FollowingCount: u.FollowingCount,
			IsBot: u.IsBot, IsSuspended: u.IsSuspended, IsSilenced: u.IsSilenced,
		}
		if u.Host != nil {
			m.Target.Host = *u.Host
		}
		if u.Name != nil {
			m.Target.Name = *u.Name
		}
		if u.Description != nil {
			m.Target.Description, _ = truncate(*u.Description, maxDescriptionRunes)
		}
	}
	m.PastReports = past
	if m.PastReports == nil {
		m.PastReports = []PastReport{}
	}

	m.Notes = []NoteMaterial{}
	var sentIDs []string
	ids := localNoteIDs(report.Comment, meta.URI)
	calls := 0
	for _, id := range ids {
		if len(m.Notes) >= maxNotes || calls >= maxNoteCalls {
			m.OmittedNote++
			continue
		}
		calls++
		raw, err := c.Call(ctx, "notes/show", map[string]any{"noteId": id})
		if err != nil {
			var apiErr *plugin.APIError
			if errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500 && apiErr.Status != http.StatusTooManyRequests {
				// 消された・見えない投稿は外す。
				continue
			}
			return m, nil, fmt.Errorf("fetch note: %w", err)
		}
		var n apiNote
		if err := json.Unmarshal(raw, &n); err != nil {
			return m, nil, fmt.Errorf("decode note: %w", err)
		}
		if !s.allowedVisibility(n.Visibility) {
			m.OmittedNote++
			continue
		}
		nm := NoteMaterial{
			ID: n.ID, CreatedAt: n.CreatedAt, Visibility: n.Visibility,
			FileCount: len(n.FileIDs), ByTarget: n.UserID == report.TargetUserID,
		}
		if n.CW != nil {
			nm.CW, _ = truncate(*n.CW, maxNoteRunes)
		}
		if n.Text != nil {
			nm.Text, nm.Truncated = truncate(*n.Text, maxNoteRunes)
		}
		m.Notes = append(m.Notes, nm)
		sentIDs = append(sentIDs, n.ID)
	}
	return m, sentIDs, nil
}
