// Package allowlist is the per-installation chat authorization engine (docs/ALLOWLIST.md).
//
// Levels: none (not listed) < read (notifies; writes need the owner's approval) < auto (writes run directly).
// Everything is read from archive.db on every check, so CLI changes take effect without a restart.
//
// Fail-closed: an empty list, a database error or an identity that cannot be resolved (@lid with no known phone
// number) all mean none. With the engine nil or disabled, callers must skip it entirely (see On).
package allowlist

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"time"
)

type Level string

const (
	None Level = "none"
	Read Level = "read"
	Auto Level = "auto"
)

func rank(l Level) int {
	switch l {
	case Read:
		return 1
	case Auto:
		return 2
	}
	return 0
}

// Strictest returns the more restrictive level (none > read > auto). Unknown values count as none.
func Strictest(a, b Level) Level {
	m := min(rank(a), rank(b))
	return [...]Level{None, Read, Auto}[m]
}

const pnSuffix = "@s.whatsapp.net"

var (
	e164Re  = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)
	pnRe    = regexp.MustCompile(`^[1-9][0-9]{4,19}@s\.whatsapp\.net$`)
	lidRe   = regexp.MustCompile(`^[0-9]{5,25}@lid$`)
	groupRe = regexp.MustCompile(`^[0-9]{5,25}(-[0-9]{5,15})?@g\.us$`)
)

// Querier is *sql.DB or *sql.Tx (ingestion checks inside its own transaction).
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

type Engine struct {
	DB      *sql.DB
	Enabled bool
	TTL     time.Duration // lifetime of a pending approval; 0 = 24 h
	// Own returns the account's JIDs (either may be empty). When the number is unknown, sync_state is used.
	Own func() (pn, lid string)
}

// On reports whether the allowlist applies. Safe on a nil engine.
func (e *Engine) On() bool { return e != nil && e.Enabled }

func (e *Engine) ApprovalTTL() time.Duration {
	if e == nil || e.TTL <= 0 {
		return 24 * time.Hour
	}
	return e.TTL
}

// Decision is the outcome of a check. Err is set (and Level is none) when the list could not be read; callers that
// can retry may use it to tell "not authorized" from "could not tell".
type Decision struct {
	Level   Level
	Matched string // entry that matched (or the own JID)
	Label   string
	Self    bool
	Err     error
}

// Check returns the current level of one chat. q == nil uses e.DB.
func (e *Engine) Check(ctx context.Context, q Querier, jid string) Decision {
	if q == nil {
		if e.DB == nil {
			return Decision{Level: None, Err: errors.New("allowlist: no database")}
		}
		q = e.DB
	}
	d, err := e.check(ctx, q, strings.TrimSpace(jid))
	if err != nil {
		return Decision{Level: None, Err: err}
	}
	return d
}

func (e *Engine) check(ctx context.Context, q Querier, jid string) (Decision, error) {
	none := Decision{Level: None}
	if groupRe.MatchString(jid) {
		return lookup(ctx, q, "group", []string{jid})
	}
	if !pnRe.MatchString(jid) && !lidRe.MatchString(jid) {
		return none, nil
	}
	ownPN, ownLID, err := e.own(ctx, q)
	if err != nil {
		return none, err
	}
	if ownLID != "" && jid == ownLID {
		return Decision{Level: Auto, Matched: jid, Self: true}, nil
	}
	pns := []string{jid}
	if strings.HasSuffix(jid, "@lid") {
		if pns, err = column(ctx, q, `SELECT pn_jid FROM lid_pn_map WHERE lid_jid=?`, jid); err != nil {
			return none, err
		}
	}
	if len(pns) == 0 {
		return none, nil // unresolved identity
	}
	// A LID may have been seen with more than one number. Every one of them must be authorized.
	var out Decision
	for i, pn := range pns {
		d := none
		if samePerson(pn, ownPN) {
			d = Decision{Level: Auto, Matched: ownPN, Self: true}
		} else if d, err = e.checkPN(ctx, q, pn); err != nil {
			return none, err
		}
		if i == 0 || rank(d.Level) < rank(out.Level) {
			out = d
		}
	}
	return out, nil
}

func (e *Engine) checkPN(ctx context.Context, q Querier, pn string) (Decision, error) {
	keys := Variants(pn)
	if len(keys) == 0 {
		return Decision{Level: None}, nil
	}
	// The CLI never stores @lid entries, but one present in the table still matches its number, provided the LID maps
	// to this person only.
	lids, err := column(ctx, q, `SELECT DISTINCT m.lid_jid FROM lid_pn_map m JOIN chat_allowlist a ON a.jid=m.lid_jid WHERE m.pn_jid IN (`+marks(len(keys))+`)`, anys(keys)...)
	if err != nil {
		return Decision{Level: None}, err
	}
	for _, lid := range lids {
		all, err := column(ctx, q, `SELECT pn_jid FROM lid_pn_map WHERE lid_jid=?`, lid)
		if err != nil {
			return Decision{Level: None}, err
		}
		only := true
		for _, p := range all {
			only = only && samePerson(p, pn)
		}
		if only {
			keys = append(keys, lid)
		}
	}
	return lookup(ctx, q, "dm", keys)
}

// lookup returns the strictest entry among the keys (they all mean the same chat).
func lookup(ctx context.Context, q Querier, kind string, keys []string) (Decision, error) {
	none := Decision{Level: None}
	rows, err := q.QueryContext(ctx, `SELECT jid, level, label FROM chat_allowlist WHERE kind=? AND jid IN (`+marks(len(keys))+`)`, append([]any{kind}, anys(keys)...)...)
	if err != nil {
		return none, err
	}
	defer rows.Close()
	out, found := none, false
	for rows.Next() {
		var d Decision
		if err := rows.Scan(&d.Matched, &d.Level, &d.Label); err != nil {
			return none, err
		}
		if rank(d.Level) == 0 {
			return none, nil
		}
		if !found || rank(d.Level) < rank(out.Level) {
			out, found = d, true
		}
	}
	if err := rows.Err(); err != nil {
		return none, err
	}
	return out, nil
}

func (e *Engine) own(ctx context.Context, q Querier) (pn, lid string, err error) {
	if e.Own != nil {
		pn, lid = e.Own()
	}
	if pn != "" {
		return pn, lid, nil
	}
	v, err := column(ctx, q, `SELECT value FROM sync_state WHERE key='own_pn'`)
	if err != nil {
		return "", "", err
	}
	if len(v) == 1 {
		pn = v[0]
	}
	if lid == "" {
		if v, err = column(ctx, q, `SELECT value FROM sync_state WHERE key='own_lid'`); err != nil {
			return "", "", err
		}
		if len(v) == 1 {
			lid = v[0]
		}
	}
	return pn, lid, nil
}

// ---------- identity ----------

// Variants returns the JIDs that mean the same phone number: the JID itself and, for Brazilian mobile numbers, the form
// with/without the ninth digit. Area code and last eight digits always have to be identical.
func Variants(pn string) []string {
	if !pnRe.MatchString(pn) {
		return nil
	}
	d := strings.TrimSuffix(pn, pnSuffix)
	if a := brAlternate(d); a != "" {
		return []string{pn, a + pnSuffix}
	}
	return []string{pn}
}

func brAlternate(d string) string {
	if !strings.HasPrefix(d, "55") || len(d) < 12 || d[2:4] < "11" {
		return ""
	}
	mobile := func(c byte) bool { return c >= '6' && c <= '9' } // 2..5 = landline
	switch {
	case len(d) == 13 && d[4] == '9' && mobile(d[5]):
		return d[:4] + d[5:]
	case len(d) == 12 && mobile(d[4]):
		return d[:4] + "9" + d[4:]
	}
	return ""
}

func samePerson(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	for _, v := range Variants(a) {
		if v == b {
			return true
		}
	}
	return false
}

var phoneSeparators = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "", ".", "", "\u00a0", "")

// Normalize parses what the owner types: +<country><number> (separators allowed), <digits>@s.whatsapp.net or <id>@g.us.
func Normalize(in string) (jid, kind string, err error) {
	s := strings.TrimSpace(in)
	switch {
	case groupRe.MatchString(s):
		return s, "group", nil
	case strings.HasSuffix(s, pnSuffix):
		s = "+" + strings.TrimSuffix(s, pnSuffix)
	case strings.Contains(s, "@"):
		return "", "", errors.New("unsupported JID: use +<country code><number>, <digits>@s.whatsapp.net or <id>@g.us")
	default:
		s = phoneSeparators.Replace(s)
	}
	if !e164Re.MatchString(s) {
		return "", "", errors.New("invalid phone number: use the international format, +<country code><number>")
	}
	return s[1:] + pnSuffix, "dm", nil
}

// ---------- SQL helpers ----------

func column(ctx context.Context, q Querier, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

func anys(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}
