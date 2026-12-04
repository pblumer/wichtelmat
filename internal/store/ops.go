package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Dieser Teil des Stores dient dem Betrieb: Einstellungen, Warnungen,
// Sperrliste, Missbrauchsmeldungen und die Auswertungen der
// Betreiberoberfläche. Die Auswertungen liefern bewusst keine Adressen von
// Wichteln, keine Wunschzettel, keine Postanschriften und keine Zuordnungen.

// ---------------------------------------------------------- Einstellungen

// Schlüssel der Einstellungen.
const (
	SettingRegistrationClosed = "registration_closed"
	SettingMailPaused         = "mail_paused"
	SettingDigestDay          = "digest_day"
)

// Setting liefert den Wert einer Einstellung oder "".
func (s *Store) Setting(ctx context.Context, key string) (string, error) {
	var v string
	err := s.q.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.q.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES (?,?)
		 ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// Flag liest eine Ja/Nein-Einstellung.
func (s *Store) Flag(ctx context.Context, key string) (bool, error) {
	v, err := s.Setting(ctx, key)
	return v == "1", err
}

// -------------------------------------------------------------- Warnungen

// Arten von Warnungen.
const (
	AlertQuotaUser   = "quota_user"
	AlertQuotaTotal  = "quota_total"
	AlertAbuseReport = "abuse_report"
	AlertSignupBurst = "signup_burst"
	AlertMailFailed  = "mail_failed"
	AlertSMTPErrors  = "smtp_errors"
)

type Alert struct {
	ID        int64
	Kind      string
	UserID    sql.NullInt64
	UserEmail string
	Message   string
	CreatedAt int64
	AckedAt   sql.NullInt64
}

// RaiseAlert legt eine Warnung an. Besteht zur selben Art und zum selben
// Konto bereits eine offene Warnung oder eine aus den letzten 24 Stunden,
// geschieht nichts und created ist false.
func (s *Store) RaiseAlert(ctx context.Context, kind string, userID int64, message string, now int64) (created bool, err error) {
	var one int
	err = s.q.QueryRowContext(ctx,
		`SELECT 1 FROM alerts
		  WHERE kind = ? AND COALESCE(user_id, 0) = ? AND (acked_at IS NULL OR created_at > ?) LIMIT 1`,
		kind, userID, now-86400).Scan(&one)
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	uid := sql.NullInt64{Int64: userID, Valid: userID > 0}
	_, err = s.q.ExecContext(ctx,
		`INSERT INTO alerts (kind, user_id, message, created_at) VALUES (?,?,?,?)`, kind, uid, message, now)
	return err == nil, err
}

// Alerts liefert Warnungen, neueste zuerst; mit openOnly nur unquittierte.
func (s *Store) Alerts(ctx context.Context, openOnly bool, limit int) ([]Alert, error) {
	rows, err := s.q.QueryContext(ctx,
		`SELECT a.id, a.kind, a.user_id, COALESCE(u.email, ''), a.message, a.created_at, a.acked_at
		   FROM alerts a LEFT JOIN users u ON u.id = a.user_id
		  WHERE ? = 0 OR a.acked_at IS NULL
		  ORDER BY a.id DESC LIMIT ?`, b2i(openOnly), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Alert
	for rows.Next() {
		var a Alert
		if err := rows.Scan(&a.ID, &a.Kind, &a.UserID, &a.UserEmail, &a.Message, &a.CreatedAt, &a.AckedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) CountOpenAlerts(ctx context.Context) (int, error) {
	var n int
	err := s.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM alerts WHERE acked_at IS NULL`).Scan(&n)
	return n, err
}

func (s *Store) AckAlert(ctx context.Context, id, now int64) error {
	_, err := s.q.ExecContext(ctx, `UPDATE alerts SET acked_at = ? WHERE id = ? AND acked_at IS NULL`, now, id)
	return err
}

// ------------------------------------------------- Sperrliste und Meldungen

// EmailHash liefert den Schlüssel einer Adresse in der Sperrliste. Die
// Sperrliste enthält keine Adressen im Klartext; wer eine Adresse kennt,
// kann aber prüfen, ob sie gesperrt ist.
func EmailHash(email string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))
	return hex.EncodeToString(sum[:])
}

// Suppress nimmt eine Adresse in die Sperrliste auf: Sie erhält keine
// Einladungen mehr.
func (s *Store) Suppress(ctx context.Context, email string, now int64) error {
	_, err := s.q.ExecContext(ctx,
		`INSERT INTO suppressions (email_hash, created_at) VALUES (?,?) ON CONFLICT DO NOTHING`,
		EmailHash(email), now)
	return err
}

func (s *Store) IsSuppressed(ctx context.Context, email string) (bool, error) {
	var one int
	err := s.q.QueryRowContext(ctx, `SELECT 1 FROM suppressions WHERE email_hash = ?`, EmailHash(email)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// Unsuppress entfernt eine Adresse aus der Sperrliste und meldet, ob sie
// darin stand.
func (s *Store) Unsuppress(ctx context.Context, email string) (bool, error) {
	res, err := s.q.ExecContext(ctx, `DELETE FROM suppressions WHERE email_hash = ?`, EmailHash(email))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// DropInvitationsTo verwirft wartende Einladungen an eine Adresse.
func (s *Store) DropInvitationsTo(ctx context.Context, email string) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM outbox WHERE to_email = ? AND kind = ?`, email, MailInvitation)
	return err
}

func (s *Store) AddAbuseReport(ctx context.Context, userID, eventID, now int64) error {
	_, err := s.q.ExecContext(ctx,
		`INSERT INTO abuse_reports (user_id, event_id, created_at) VALUES (?,?,?)`, userID, eventID, now)
	return err
}

type AbuseReport struct {
	CreatedAt  int64
	UserID     int64
	UserEmail  string
	EventTitle string
}

func (s *Store) AbuseReports(ctx context.Context, limit int) ([]AbuseReport, error) {
	rows, err := s.q.QueryContext(ctx,
		`SELECT a.created_at, u.id, u.email, COALESCE(e.title, '')
		   FROM abuse_reports a JOIN users u ON u.id = a.user_id LEFT JOIN events e ON e.id = a.event_id
		  ORDER BY a.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AbuseReport
	for rows.Next() {
		var a AbuseReport
		if err := rows.Scan(&a.CreatedAt, &a.UserID, &a.UserEmail, &a.EventTitle); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// --------------------------------------------------------------- Protokoll

type AdminLogEntry struct {
	Admin     string
	Action    string
	Detail    string
	CreatedAt int64
}

func (s *Store) AddAdminLog(ctx context.Context, admin, action, detail string, now int64) error {
	_, err := s.q.ExecContext(ctx,
		`INSERT INTO admin_log (admin, action, detail, created_at) VALUES (?,?,?,?)`, admin, action, detail, now)
	return err
}

func (s *Store) AdminLog(ctx context.Context, limit int) ([]AdminLogEntry, error) {
	rows, err := s.q.QueryContext(ctx,
		`SELECT admin, action, detail, created_at FROM admin_log ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AdminLogEntry
	for rows.Next() {
		var e AdminLogEntry
		if err := rows.Scan(&e.Admin, &e.Action, &e.Detail, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ------------------------------------------------------------- Kennzahlen

// Stats sind die Kennzahlen der Übersicht.
type Stats struct {
	Users, UsersVerified, UsersBlocked int
	UsersNew7, UsersNew30              int
	UsersActive30                      int // Anmeldung in den letzten 30 Tagen

	Events, EventsDrawn, EventsNew7    int
	Participants, ParticipantsAccepted int // ohne Oberwichtel

	MailsToday, Mails7                  int // an Dritte versendet
	MailsQueued, MailsHeld, MailsFailed int
	Suppressions, Reports30, AlertsOpen int
	SignupsLastHour                     int
}

func (s *Store) Stats(ctx context.Context, now time.Time) (*Stats, error) {
	const day = 86400
	ts := now.Unix()
	var st Stats
	queries := []struct {
		dest  *int
		query string
		args  []any
	}{
		{&st.Users, `SELECT COUNT(*) FROM users`, nil},
		{&st.UsersVerified, `SELECT COUNT(*) FROM users WHERE email_verified_at IS NOT NULL`, nil},
		{&st.UsersBlocked, `SELECT COUNT(*) FROM users WHERE blocked_at IS NOT NULL`, nil},
		{&st.UsersNew7, `SELECT COUNT(*) FROM users WHERE created_at > ?`, []any{ts - 7*day}},
		{&st.UsersNew30, `SELECT COUNT(*) FROM users WHERE created_at > ?`, []any{ts - 30*day}},
		{&st.UsersActive30, `SELECT COUNT(*) FROM users WHERE last_login_at > ?`, []any{ts - 30*day}},
		{&st.SignupsLastHour, `SELECT COUNT(*) FROM users WHERE created_at > ?`, []any{ts - 3600}},
		{&st.Events, `SELECT COUNT(*) FROM events`, nil},
		{&st.EventsDrawn, `SELECT COUNT(*) FROM events WHERE drawn_at IS NOT NULL`, nil},
		{&st.EventsNew7, `SELECT COUNT(*) FROM events WHERE created_at > ?`, []any{ts - 7*day}},
		{&st.Participants, `SELECT COUNT(*) FROM participants WHERE is_organizer = 0`, nil},
		{&st.ParticipantsAccepted, `SELECT COUNT(*) FROM participants WHERE is_organizer = 0 AND status = 'accepted'`, nil},
		{&st.MailsToday, `SELECT COALESCE(SUM(n), 0) FROM mail_counts WHERE day = ? AND kind NOT IN (` + systemKinds + `)`,
			[]any{Day(now)}},
		{&st.Mails7, `SELECT COALESCE(SUM(n), 0) FROM mail_counts WHERE day > ? AND kind NOT IN (` + systemKinds + `)`,
			[]any{Day(now.AddDate(0, 0, -7))}},
		{&st.MailsQueued, `SELECT COUNT(*) FROM outbox WHERE failed = 0 AND held = 0`, nil},
		{&st.MailsHeld, `SELECT COUNT(*) FROM outbox WHERE held = 1`, nil},
		{&st.MailsFailed, `SELECT COUNT(*) FROM outbox WHERE failed = 1`, nil},
		{&st.Suppressions, `SELECT COUNT(*) FROM suppressions`, nil},
		{&st.Reports30, `SELECT COUNT(*) FROM abuse_reports WHERE created_at > ?`, []any{ts - 30*day}},
		{&st.AlertsOpen, `SELECT COUNT(*) FROM alerts WHERE acked_at IS NULL`, nil},
	}
	for _, q := range queries {
		if err := s.q.QueryRowContext(ctx, q.query, q.args...).Scan(q.dest); err != nil {
			return nil, err
		}
	}
	return &st, nil
}

// DayStat fasst einen Kalendertag zusammen.
type DayStat struct {
	Day           string
	Registrations int // heute noch bestehende Konten, die an dem Tag entstanden
	Events        int // heute noch bestehende Aktionen, die an dem Tag entstanden
	Mails         int // an Dritte versendet
}

// DailyStats liefert die letzten days Kalendertage, den heutigen zuerst.
func (s *Store) DailyStats(ctx context.Context, now time.Time, days int) ([]DayStat, error) {
	index := map[string]int{}
	out := make([]DayStat, days)
	for i := range out {
		out[i].Day = Day(now.AddDate(0, 0, -i))
		index[out[i].Day] = i
	}
	since := now.AddDate(0, 0, -days).Unix()
	bucket := func(query string, add func(*DayStat)) error {
		rows, err := s.q.QueryContext(ctx, query, since)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ts int64
			if err := rows.Scan(&ts); err != nil {
				return err
			}
			if i, ok := index[Day(time.Unix(ts, 0))]; ok {
				add(&out[i])
			}
		}
		return rows.Err()
	}
	if err := bucket(`SELECT created_at FROM users WHERE created_at > ?`, func(d *DayStat) { d.Registrations++ }); err != nil {
		return nil, err
	}
	if err := bucket(`SELECT created_at FROM events WHERE created_at > ?`, func(d *DayStat) { d.Events++ }); err != nil {
		return nil, err
	}
	rows, err := s.q.QueryContext(ctx,
		`SELECT day, SUM(n) FROM mail_counts WHERE day >= ? AND kind NOT IN (`+systemKinds+`) GROUP BY day`,
		out[days-1].Day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var day string
		var n int
		if err := rows.Scan(&day, &n); err != nil {
			return nil, err
		}
		if i, ok := index[day]; ok {
			out[i].Mails = n
		}
	}
	return out, rows.Err()
}

// ------------------------------------------------------------------ Konten

// AdminUser ist ein Konto in der Betreibersicht.
type AdminUser struct {
	User
	Events       int
	Participants int // eingeladene Wichtel ohne Oberwichtel
	MailsToday   int
	Mails7       int
	Queued       int
	Held         int
	Failed       int
	Reports      int
}

const adminUserQuery = `SELECT ` + userCols + `,
	(SELECT COUNT(*) FROM events e WHERE e.user_id = u.id),
	(SELECT COUNT(*) FROM participants p JOIN events e ON e.id = p.event_id
	  WHERE e.user_id = u.id AND p.is_organizer = 0),
	(SELECT COALESCE(SUM(n), 0) FROM mail_counts c
	  WHERE c.user_id = u.id AND c.day = ? AND c.kind NOT IN (` + systemKinds + `)),
	(SELECT COALESCE(SUM(n), 0) FROM mail_counts c
	  WHERE c.user_id = u.id AND c.day > ? AND c.kind NOT IN (` + systemKinds + `)),
	(SELECT COUNT(*) FROM outbox o WHERE o.user_id = u.id AND o.failed = 0 AND o.held = 0
	    AND o.kind NOT IN (` + systemKinds + `)),
	(SELECT COUNT(*) FROM outbox o WHERE o.user_id = u.id AND o.held = 1),
	(SELECT COUNT(*) FROM outbox o WHERE o.user_id = u.id AND o.failed = 1),
	(SELECT COUNT(*) FROM abuse_reports a WHERE a.user_id = u.id)
  FROM users u`

func scanAdminUser(row scanner) (*AdminUser, error) {
	var a AdminUser
	u := &a.User
	err := row.Scan(&u.ID, &u.Email, &u.Name, &u.PasswordHash, &u.CreatedAt,
		&u.EmailVerifiedAt, &u.VerifyBy, &u.BlockedAt, &u.LastLoginAt,
		&a.Events, &a.Participants, &a.MailsToday, &a.Mails7, &a.Queued, &a.Held, &a.Failed, &a.Reports)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &a, err
}

// AdminUsers liefert Konten, neueste zuerst. search filtert nach einem
// Teil der Adresse oder des Namens.
func (s *Store) AdminUsers(ctx context.Context, now time.Time, search string, limit int) ([]AdminUser, error) {
	like := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(search) + "%"
	rows, err := s.q.QueryContext(ctx, adminUserQuery+`
		 WHERE ? = '' OR u.email LIKE ? ESCAPE '\' OR u.name LIKE ? ESCAPE '\'
		 ORDER BY u.created_at DESC, u.id DESC LIMIT ?`,
		Day(now), Day(now.AddDate(0, 0, -7)), search, like, like, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AdminUser
	for rows.Next() {
		a, err := scanAdminUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

func (s *Store) AdminUserByID(ctx context.Context, now time.Time, id int64) (*AdminUser, error) {
	return scanAdminUser(s.q.QueryRowContext(ctx, adminUserQuery+` WHERE u.id = ?`,
		Day(now), Day(now.AddDate(0, 0, -7)), id))
}

// DomainCount zählt Wichtel je Mail-Domain.
type DomainCount struct {
	Domain string
	N      int
}

// AdminEvent ist eine Aktion in der Betreibersicht: Rahmendaten und
// Mengen, aber weder Namen noch Adressen der Wichtel.
type AdminEvent struct {
	ID             int64
	Title          string
	OrganizerName  string
	Date           string
	Invitation     string
	CreatedAt      int64
	LastActivityAt int64
	DrawnAt        sql.NullInt64
	Invited        int // ohne Oberwichtel
	Accepted       int
	Declined       int
	Domains        []DomainCount
}

func emailDomain(email string) string {
	if i := strings.LastIndexByte(email, '@'); i >= 0 {
		return email[i+1:]
	}
	return "?"
}

func (s *Store) AdminEventsByUser(ctx context.Context, userID int64) ([]AdminEvent, error) {
	rows, err := s.q.QueryContext(ctx,
		`SELECT id, title, organizer_name, event_date, invitation, created_at, last_activity_at, drawn_at
		   FROM events WHERE user_id = ? ORDER BY created_at DESC, id DESC`, userID)
	if err != nil {
		return nil, err
	}
	var out []AdminEvent
	index := map[int64]int{}
	for rows.Next() {
		var e AdminEvent
		if err := rows.Scan(&e.ID, &e.Title, &e.OrganizerName, &e.Date, &e.Invitation,
			&e.CreatedAt, &e.LastActivityAt, &e.DrawnAt); err != nil {
			rows.Close()
			return nil, err
		}
		index[e.ID] = len(out)
		out = append(out, e)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	rows, err = s.q.QueryContext(ctx,
		`SELECT p.event_id, p.email, p.status
		   FROM participants p JOIN events e ON e.id = p.event_id
		  WHERE e.user_id = ? AND p.is_organizer = 0`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	domains := map[int64]map[string]int{}
	for rows.Next() {
		var eventID int64
		var email, status string
		if err := rows.Scan(&eventID, &email, &status); err != nil {
			return nil, err
		}
		i, ok := index[eventID]
		if !ok {
			continue
		}
		out[i].Invited++
		switch status {
		case StatusAccepted:
			out[i].Accepted++
		case StatusDeclined:
			out[i].Declined++
		}
		if domains[eventID] == nil {
			domains[eventID] = map[string]int{}
		}
		domains[eventID][emailDomain(email)]++
	}
	for id, m := range domains {
		list := make([]DomainCount, 0, len(m))
		for d, n := range m {
			list = append(list, DomainCount{Domain: d, N: n})
		}
		sort.Slice(list, func(a, b int) bool {
			if list[a].N != list[b].N {
				return list[a].N > list[b].N
			}
			return list[a].Domain < list[b].Domain
		})
		out[index[id]].Domains = list
	}
	return out, rows.Err()
}

// KindCount zählt versendete Nachrichten je Tag und Art.
type KindCount struct {
	Day  string
	Kind string
	N    int
}

// MailCountsByUser liefert die Versandzähler eines Kontos seit sinceDay.
func (s *Store) MailCountsByUser(ctx context.Context, userID int64, sinceDay string) ([]KindCount, error) {
	rows, err := s.q.QueryContext(ctx,
		`SELECT day, kind, n FROM mail_counts WHERE user_id = ? AND day >= ? ORDER BY day DESC, kind`,
		userID, sinceDay)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []KindCount
	for rows.Next() {
		var k KindCount
		if err := rows.Scan(&k.Day, &k.Kind, &k.N); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// ----------------------------------------------------------------- Versand

// HeldGroup fasst angehaltene Nachrichten je Konto und Grund zusammen.
type HeldGroup struct {
	UserID    int64
	UserEmail string
	Reason    string
	N         int
}

func (s *Store) HeldGroups(ctx context.Context) ([]HeldGroup, error) {
	rows, err := s.q.QueryContext(ctx,
		`SELECT COALESCE(o.user_id, 0), COALESCE(u.email, ''), o.hold_reason, COUNT(*)
		   FROM outbox o LEFT JOIN users u ON u.id = o.user_id
		  WHERE o.held = 1 GROUP BY o.user_id, o.hold_reason ORDER BY COUNT(*) DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HeldGroup
	for rows.Next() {
		var h HeldGroup
		if err := rows.Scan(&h.UserID, &h.UserEmail, &h.Reason, &h.N); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// ReleaseHeld gibt angehaltene Nachrichten frei; für sie gelten die
// Kontingente danach nicht mehr. userID 0 gibt alle frei.
func (s *Store) ReleaseHeld(ctx context.Context, userID int64) (int64, error) {
	res, err := s.q.ExecContext(ctx,
		`UPDATE outbox SET held = 0, hold_reason = '', exempt = 1
		  WHERE held = 1 AND (? = 0 OR user_id = ?)`, userID, userID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DiscardHeld verwirft angehaltene Nachrichten. userID 0 verwirft alle.
func (s *Store) DiscardHeld(ctx context.Context, userID int64) (int64, error) {
	res, err := s.q.ExecContext(ctx,
		`DELETE FROM outbox WHERE held = 1 AND (? = 0 OR user_id = ?)`, userID, userID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DiscardUserMails verwirft alle noch nicht versendeten Nachrichten, die
// ein Konto an Dritte ausgelöst hat.
func (s *Store) DiscardUserMails(ctx context.Context, userID int64) (int64, error) {
	res, err := s.q.ExecContext(ctx,
		`DELETE FROM outbox WHERE user_id = ? AND kind NOT IN (`+systemKinds+`)`, userID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// FailedMail ist eine endgültig nicht zustellbare Nachricht. Vom Empfänger
// wird nur die Domain geliefert.
type FailedMail struct {
	Kind      string
	Domain    string
	Error     string
	CreatedAt int64
	UserID    int64
	UserEmail string
}

var addressRe = regexp.MustCompile(`[^\s<>@"':;,()]+@([A-Za-z0-9.-]+)`)

// RedactAddresses ersetzt in einem Text den Teil vor dem @ jeder
// E-Mail-Adresse. Fehlermeldungen von Mailservern nennen oft den Empfänger.
func RedactAddresses(s string) string { return addressRe.ReplaceAllString(s, "…@$1") }

func (s *Store) FailedMails(ctx context.Context, limit int) ([]FailedMail, error) {
	rows, err := s.q.QueryContext(ctx,
		`SELECT o.kind, o.to_email, o.last_error, o.created_at, COALESCE(o.user_id, 0), COALESCE(u.email, '')
		   FROM outbox o LEFT JOIN users u ON u.id = o.user_id
		  WHERE o.failed = 1 ORDER BY o.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FailedMail
	for rows.Next() {
		var f FailedMail
		var to string
		if err := rows.Scan(&f.Kind, &to, &f.Error, &f.CreatedAt, &f.UserID, &f.UserEmail); err != nil {
			return nil, err
		}
		f.Domain = emailDomain(to)
		f.Error = RedactAddresses(f.Error)
		out = append(out, f)
	}
	return out, rows.Err()
}

// CountUsersSince zählt Konten, die nach dem Zeitpunkt since entstanden sind.
func (s *Store) CountUsersSince(ctx context.Context, since int64) (int, error) {
	var n int
	err := s.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE created_at > ?`, since).Scan(&n)
	return n, err
}
