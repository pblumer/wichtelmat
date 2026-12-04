// Package store kapselt die SQLite-Datenbank.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound  = errors.New("nicht gefunden")
	ErrDuplicate = errors.New("bereits vorhanden")
)

// Status eines Wichtels.
const (
	StatusInvited  = "invited"
	StatusAccepted = "accepted"
	StatusDeclined = "declined"
)

// Aufbewahrungsfristen in Tagen.
const (
	RetentionAfterDrawDays = 30
	RetentionInactiveDays  = 120
)

type dbtx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Store bietet alle Datenbankzugriffe. Innerhalb von InTx arbeitet eine
// Kopie mit derselben Schnittstelle auf der Transaktion.
type Store struct {
	db *sql.DB
	q  dbtx
}

const schema = `
CREATE TABLE users (
  id            INTEGER PRIMARY KEY,
  email         TEXT NOT NULL UNIQUE,
  name          TEXT NOT NULL,
  password_hash TEXT NOT NULL,
  created_at    INTEGER NOT NULL
);
CREATE TABLE sessions (
  token_hash TEXT PRIMARY KEY,
  user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  expires_at INTEGER NOT NULL
);
CREATE TABLE password_resets (
  token_hash TEXT PRIMARY KEY,
  user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  expires_at INTEGER NOT NULL
);
CREATE TABLE events (
  id               INTEGER PRIMARY KEY,
  user_id          INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  title            TEXT NOT NULL,
  organizer_name   TEXT NOT NULL,
  budget           TEXT NOT NULL DEFAULT '',
  event_date       TEXT NOT NULL,
  wishlist         INTEGER NOT NULL DEFAULT 0,
  shipping         INTEGER NOT NULL DEFAULT 0,
  notify           INTEGER NOT NULL DEFAULT 0,
  invitation       TEXT NOT NULL DEFAULT '',
  signup_token     TEXT NOT NULL UNIQUE,
  drawn_at         INTEGER,
  created_at       INTEGER NOT NULL,
  last_activity_at INTEGER NOT NULL
);
CREATE INDEX events_user ON events(user_id);
CREATE TABLE participants (
  id           INTEGER PRIMARY KEY,
  event_id     INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
  is_organizer INTEGER NOT NULL DEFAULT 0,
  name         TEXT NOT NULL,
  email        TEXT NOT NULL,
  token        TEXT NOT NULL UNIQUE,
  status       TEXT NOT NULL DEFAULT 'invited'
               CHECK (status IN ('invited','accepted','declined')),
  wishlist     TEXT NOT NULL DEFAULT '',
  address      TEXT NOT NULL DEFAULT '',
  recipient_id INTEGER REFERENCES participants(id) ON DELETE SET NULL,
  invited_at   INTEGER NOT NULL,
  UNIQUE (event_id, email)
);
CREATE TABLE exclusions (
  event_id INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
  a_id     INTEGER NOT NULL REFERENCES participants(id) ON DELETE CASCADE,
  b_id     INTEGER NOT NULL REFERENCES participants(id) ON DELETE CASCADE,
  PRIMARY KEY (a_id, b_id),
  CHECK (a_id < b_id)
);
CREATE INDEX exclusions_event ON exclusions(event_id);
CREATE TABLE outbox (
  id              INTEGER PRIMARY KEY,
  participant_id  INTEGER REFERENCES participants(id) ON DELETE CASCADE,
  to_name         TEXT NOT NULL,
  to_email        TEXT NOT NULL,
  subject         TEXT NOT NULL,
  body            TEXT NOT NULL,
  attempts        INTEGER NOT NULL DEFAULT 0,
  next_attempt_at INTEGER NOT NULL,
  failed          INTEGER NOT NULL DEFAULT 0,
  last_error      TEXT NOT NULL DEFAULT '',
  created_at      INTEGER NOT NULL
);
CREATE INDEX outbox_due ON outbox(failed, next_attempt_at);
`

// schemaV2 ergänzt Adressbestätigung, Kontosperre, Versandregeln und die
// Betreiberfunktionen. Bestehende Konten gelten als unbestätigt: Sie
// versenden nichts an Dritte, bis die Adresse bestätigt ist. Eine Frist
// erhalten sie nicht (verify_by = 0), damit kein bestehendes Konto ohne
// Vorwarnung gelöscht wird.
const schemaV2 = `
ALTER TABLE users ADD COLUMN email_verified_at INTEGER;
ALTER TABLE users ADD COLUMN verify_by INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN blocked_at INTEGER;
ALTER TABLE users ADD COLUMN last_login_at INTEGER;
CREATE TABLE email_verifications (
  token_hash TEXT PRIMARY KEY,
  user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  email      TEXT NOT NULL,
  expires_at INTEGER NOT NULL
);
ALTER TABLE outbox ADD COLUMN user_id INTEGER REFERENCES users(id) ON DELETE CASCADE;
ALTER TABLE outbox ADD COLUMN kind TEXT NOT NULL DEFAULT '';
ALTER TABLE outbox ADD COLUMN held INTEGER NOT NULL DEFAULT 0;
ALTER TABLE outbox ADD COLUMN hold_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE outbox ADD COLUMN exempt INTEGER NOT NULL DEFAULT 0;
UPDATE outbox SET user_id = (SELECT e.user_id FROM participants p JOIN events e ON e.id = p.event_id
                              WHERE p.id = outbox.participant_id)
 WHERE participant_id IS NOT NULL;
CREATE INDEX outbox_user ON outbox(user_id);
CREATE TABLE mail_counts (
  day     TEXT NOT NULL,
  user_id INTEGER NOT NULL,
  kind    TEXT NOT NULL,
  n       INTEGER NOT NULL,
  PRIMARY KEY (day, user_id, kind)
);
CREATE TABLE alerts (
  id         INTEGER PRIMARY KEY,
  kind       TEXT NOT NULL,
  user_id    INTEGER REFERENCES users(id) ON DELETE SET NULL,
  message    TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  acked_at   INTEGER
);
CREATE TABLE admin_log (
  id         INTEGER PRIMARY KEY,
  admin      TEXT NOT NULL,
  action     TEXT NOT NULL,
  detail     TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE TABLE settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE suppressions (
  email_hash TEXT PRIMARY KEY,
  created_at INTEGER NOT NULL
);
CREATE TABLE abuse_reports (
  id         INTEGER PRIMARY KEY,
  user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  event_id   INTEGER NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE INDEX abuse_reports_user ON abuse_reports(user_id);
`

// Open öffnet die Datenbankdatei und legt bei Bedarf das Schema an.
func Open(path string) (*Store, error) {
	dsn := "file:" + path +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)" +
		"&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, q: db}
	if err := s.migrate(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("Schema-Version lesen: %w", err)
	}
	steps := []string{schema, schemaV2}
	for version < len(steps) {
		step := steps[version]
		version++
		err := s.InTx(ctx, func(tx *Store) error {
			if _, err := tx.q.ExecContext(ctx, step); err != nil {
				return fmt.Errorf("Schema Version %d anlegen: %w", version, err)
			}
			_, err := tx.q.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version))
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// InTx führt fn in einer Schreibtransaktion aus. Die Transaktion sperrt
// sofort (BEGIN IMMEDIATE), parallele Schreibzugriffe laufen nacheinander.
func (s *Store) InTx(ctx context.Context, fn func(tx *Store) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(&Store{db: s.db, q: tx}); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func isUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---------------------------------------------------------------- Konten

type User struct {
	ID              int64
	Email           string
	Name            string
	PasswordHash    string
	CreatedAt       int64
	EmailVerifiedAt sql.NullInt64
	VerifyBy        int64 // Frist zur Bestätigung der Adresse
	BlockedAt       sql.NullInt64
	LastLoginAt     sql.NullInt64
}

// Verified meldet, ob die E-Mail-Adresse des Kontos bestätigt ist.
func (u *User) Verified() bool { return u.EmailVerifiedAt.Valid }

// Blocked meldet, ob der Betreiber das Konto gesperrt hat.
func (u *User) Blocked() bool { return u.BlockedAt.Valid }

// VerifyGraceDays ist die Frist, nach der unbestätigte Konten gelöscht werden.
const VerifyGraceDays = 7

func (s *Store) CreateUser(ctx context.Context, email, name, hash string, now int64) (int64, error) {
	res, err := s.q.ExecContext(ctx,
		`INSERT INTO users (email, name, password_hash, created_at, verify_by) VALUES (?,?,?,?,?)`,
		email, name, hash, now, now+VerifyGraceDays*86400)
	if isUnique(err) {
		return 0, ErrDuplicate
	}
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func scanUserRow(row scanner) (*User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Email, &u.Name, &u.PasswordHash, &u.CreatedAt,
		&u.EmailVerifiedAt, &u.VerifyBy, &u.BlockedAt, &u.LastLoginAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &u, err
}

const userCols = `u.id, u.email, u.name, u.password_hash, u.created_at,
	u.email_verified_at, u.verify_by, u.blocked_at, u.last_login_at`

func (s *Store) UserByEmail(ctx context.Context, email string) (*User, error) {
	return scanUserRow(s.q.QueryRowContext(ctx, `SELECT `+userCols+` FROM users u WHERE u.email = ?`, email))
}

func (s *Store) UserByID(ctx context.Context, id int64) (*User, error) {
	return scanUserRow(s.q.QueryRowContext(ctx, `SELECT `+userCols+` FROM users u WHERE u.id = ?`, id))
}

// SetLastLogin vermerkt den Zeitpunkt der letzten Anmeldung.
func (s *Store) SetLastLogin(ctx context.Context, id, now int64) error {
	_, err := s.q.ExecContext(ctx, `UPDATE users SET last_login_at = ? WHERE id = ?`, now, id)
	return err
}

// SetBlocked sperrt (at gültig) oder entsperrt ein Konto.
func (s *Store) SetBlocked(ctx context.Context, id int64, at sql.NullInt64) error {
	_, err := s.q.ExecContext(ctx, `UPDATE users SET blocked_at = ? WHERE id = ?`, at, id)
	return err
}

// ------------------------------------------------------ Adressbestätigung

// CreateEmailVerification hinterlegt ein Token, mit dem das Konto die
// Adresse email bestätigt. Frühere Tokens des Kontos verfallen.
func (s *Store) CreateEmailVerification(ctx context.Context, tokenHash string, userID int64, email string, expiresAt int64) error {
	if _, err := s.q.ExecContext(ctx, `DELETE FROM email_verifications WHERE user_id = ?`, userID); err != nil {
		return err
	}
	_, err := s.q.ExecContext(ctx,
		`INSERT INTO email_verifications (token_hash, user_id, email, expires_at) VALUES (?,?,?,?)`,
		tokenHash, userID, email, expiresAt)
	return err
}

// EmailVerification liefert Konto und Adresse zu einem gültigen Token.
func (s *Store) EmailVerification(ctx context.Context, tokenHash string, now int64) (userID int64, email string, err error) {
	err = s.q.QueryRowContext(ctx,
		`SELECT user_id, email FROM email_verifications WHERE token_hash = ? AND expires_at > ?`,
		tokenHash, now).Scan(&userID, &email)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", ErrNotFound
	}
	return userID, email, err
}

// MarkEmailVerified bestätigt die Adresse email für das Konto. Weicht sie
// von der bisherigen ab, wird sie damit zur Adresse des Kontos.
func (s *Store) MarkEmailVerified(ctx context.Context, userID int64, email string, now int64) error {
	_, err := s.q.ExecContext(ctx,
		`UPDATE users SET email = ?, email_verified_at = ? WHERE id = ?`, email, now, userID)
	if isUnique(err) {
		return ErrDuplicate
	}
	if err != nil {
		return err
	}
	_, err = s.q.ExecContext(ctx, `DELETE FROM email_verifications WHERE user_id = ?`, userID)
	return err
}

// PendingEmail liefert die Adresse, deren Bestätigung noch aussteht.
func (s *Store) PendingEmail(ctx context.Context, userID, now int64) (string, error) {
	var email string
	err := s.q.QueryRowContext(ctx,
		`SELECT email FROM email_verifications WHERE user_id = ? AND expires_at > ?`, userID, now).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return email, err
}

// UpdateUserName ändert den Namen. Die Adresse ändert sich erst mit ihrer
// Bestätigung (MarkEmailVerified).
func (s *Store) UpdateUserName(ctx context.Context, id int64, name string) error {
	_, err := s.q.ExecContext(ctx, `UPDATE users SET name = ? WHERE id = ?`, name, id)
	return err
}

func (s *Store) UpdateUserPassword(ctx context.Context, id int64, hash string) error {
	_, err := s.q.ExecContext(ctx, `UPDATE users SET password_hash = ? WHERE id = ?`, hash, id)
	return err
}

// DeleteUser löscht das Konto samt allen Aktionen, Wichteln und Sitzungen.
func (s *Store) DeleteUser(ctx context.Context, id int64) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)
	return err
}

// -------------------------------------------------------------- Sitzungen

func (s *Store) CreateSession(ctx context.Context, tokenHash string, userID, expiresAt int64) error {
	_, err := s.q.ExecContext(ctx,
		`INSERT INTO sessions (token_hash, user_id, expires_at) VALUES (?,?,?)`,
		tokenHash, userID, expiresAt)
	return err
}

// UserBySession liefert das Konto zu einer gültigen Sitzung. Gesperrte
// Konten gelten als abgemeldet.
func (s *Store) UserBySession(ctx context.Context, tokenHash string, now int64) (*User, error) {
	return scanUserRow(s.q.QueryRowContext(ctx,
		`SELECT `+userCols+`
		   FROM sessions s JOIN users u ON u.id = s.user_id
		  WHERE s.token_hash = ? AND s.expires_at > ? AND u.blocked_at IS NULL`, tokenHash, now))
}

func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// DeleteUserSessions beendet alle Sitzungen eines Kontos ausser except.
func (s *Store) DeleteUserSessions(ctx context.Context, userID int64, except string) error {
	_, err := s.q.ExecContext(ctx,
		`DELETE FROM sessions WHERE user_id = ? AND token_hash <> ?`, userID, except)
	return err
}

func (s *Store) CreatePasswordReset(ctx context.Context, tokenHash string, userID, expiresAt int64) error {
	_, err := s.q.ExecContext(ctx,
		`INSERT INTO password_resets (token_hash, user_id, expires_at) VALUES (?,?,?)`,
		tokenHash, userID, expiresAt)
	return err
}

// PasswordResetUser liefert das Konto zu einem gültigen Reset-Token.
func (s *Store) PasswordResetUser(ctx context.Context, tokenHash string, now int64) (int64, error) {
	var id int64
	err := s.q.QueryRowContext(ctx,
		`SELECT user_id FROM password_resets WHERE token_hash = ? AND expires_at > ?`,
		tokenHash, now).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return id, err
}

func (s *Store) DeletePasswordResets(ctx context.Context, userID int64) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM password_resets WHERE user_id = ?`, userID)
	return err
}

// ---------------------------------------------------------------- Aktionen

type Event struct {
	ID             int64
	UserID         int64
	Title          string
	OrganizerName  string
	Budget         string
	Date           string // JJJJ-MM-TT
	Wishlist       bool
	Shipping       bool
	Notify         bool
	Invitation     string
	SignupToken    string
	DrawnAt        sql.NullInt64
	CreatedAt      int64
	LastActivityAt int64
}

func (e *Event) Drawn() bool { return e.DrawnAt.Valid }

const eventCols = `id, user_id, title, organizer_name, budget, event_date, wishlist,
	shipping, notify, invitation, signup_token, drawn_at, created_at, last_activity_at`

type scanner interface{ Scan(dest ...any) error }

func scanEvent(row scanner) (*Event, error) {
	var e Event
	err := row.Scan(&e.ID, &e.UserID, &e.Title, &e.OrganizerName, &e.Budget, &e.Date,
		&e.Wishlist, &e.Shipping, &e.Notify, &e.Invitation, &e.SignupToken,
		&e.DrawnAt, &e.CreatedAt, &e.LastActivityAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &e, err
}

func (s *Store) CreateEvent(ctx context.Context, e *Event) (int64, error) {
	res, err := s.q.ExecContext(ctx,
		`INSERT INTO events (user_id, title, organizer_name, budget, event_date, wishlist,
			shipping, notify, invitation, signup_token, created_at, last_activity_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		e.UserID, e.Title, e.OrganizerName, e.Budget, e.Date, b2i(e.Wishlist),
		b2i(e.Shipping), b2i(e.Notify), e.Invitation, e.SignupToken, e.CreatedAt, e.CreatedAt)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) EventByID(ctx context.Context, id int64) (*Event, error) {
	return scanEvent(s.q.QueryRowContext(ctx, `SELECT `+eventCols+` FROM events WHERE id = ?`, id))
}

func (s *Store) EventBySignupToken(ctx context.Context, token string) (*Event, error) {
	return scanEvent(s.q.QueryRowContext(ctx,
		`SELECT `+eventCols+` FROM events WHERE signup_token = ?`, token))
}

// EventSummary ergänzt eine Aktion um Zähler für die Übersicht.
type EventSummary struct {
	Event
	Total    int
	Accepted int
}

func (s *Store) EventsByUser(ctx context.Context, userID int64) ([]EventSummary, error) {
	rows, err := s.q.QueryContext(ctx,
		`SELECT `+eventCols+`,
			(SELECT COUNT(*) FROM participants p WHERE p.event_id = events.id),
			(SELECT COUNT(*) FROM participants p WHERE p.event_id = events.id AND p.status = 'accepted')
		   FROM events WHERE user_id = ? ORDER BY event_date DESC, id DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EventSummary
	for rows.Next() {
		var es EventSummary
		e := &es.Event
		if err := rows.Scan(&e.ID, &e.UserID, &e.Title, &e.OrganizerName, &e.Budget, &e.Date,
			&e.Wishlist, &e.Shipping, &e.Notify, &e.Invitation, &e.SignupToken,
			&e.DrawnAt, &e.CreatedAt, &e.LastActivityAt, &es.Total, &es.Accepted); err != nil {
			return nil, err
		}
		out = append(out, es)
	}
	return out, rows.Err()
}

func (s *Store) CountEventsByUser(ctx context.Context, userID int64) (int, error) {
	var n int
	err := s.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE user_id = ?`, userID).Scan(&n)
	return n, err
}

// UpdateEvent speichert die Rahmendaten einer noch nicht ausgelosten Aktion.
func (s *Store) UpdateEvent(ctx context.Context, e *Event, now int64) error {
	_, err := s.q.ExecContext(ctx,
		`UPDATE events SET title = ?, organizer_name = ?, budget = ?, event_date = ?,
			wishlist = ?, shipping = ?, notify = ?, invitation = ?, last_activity_at = ?
		  WHERE id = ? AND drawn_at IS NULL`,
		e.Title, e.OrganizerName, e.Budget, e.Date, b2i(e.Wishlist), b2i(e.Shipping),
		b2i(e.Notify), e.Invitation, now, e.ID)
	return err
}

func (s *Store) SetSignupToken(ctx context.Context, eventID int64, token string, now int64) error {
	_, err := s.q.ExecContext(ctx,
		`UPDATE events SET signup_token = ?, last_activity_at = ? WHERE id = ?`, token, now, eventID)
	return err
}

func (s *Store) TouchEvent(ctx context.Context, eventID, now int64) error {
	_, err := s.q.ExecContext(ctx, `UPDATE events SET last_activity_at = ? WHERE id = ?`, now, eventID)
	return err
}

func (s *Store) MarkDrawn(ctx context.Context, eventID, now int64) error {
	_, err := s.q.ExecContext(ctx,
		`UPDATE events SET drawn_at = ?, last_activity_at = ? WHERE id = ? AND drawn_at IS NULL`,
		now, now, eventID)
	return err
}

func (s *Store) DeleteEvent(ctx context.Context, id int64) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM events WHERE id = ?`, id)
	return err
}

// ----------------------------------------------------------------- Wichtel

type Participant struct {
	ID          int64
	EventID     int64
	IsOrganizer bool
	Name        string
	Email       string
	Token       string
	Status      string
	Wishlist    string
	Address     string
	RecipientID sql.NullInt64
	InvitedAt   int64
}

const participantCols = `id, event_id, is_organizer, name, email, token, status,
	wishlist, address, recipient_id, invited_at`

func scanParticipant(row scanner) (*Participant, error) {
	var p Participant
	err := row.Scan(&p.ID, &p.EventID, &p.IsOrganizer, &p.Name, &p.Email, &p.Token,
		&p.Status, &p.Wishlist, &p.Address, &p.RecipientID, &p.InvitedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &p, err
}

func (s *Store) AddParticipant(ctx context.Context, p *Participant) (int64, error) {
	res, err := s.q.ExecContext(ctx,
		`INSERT INTO participants (event_id, is_organizer, name, email, token, status, invited_at)
		 VALUES (?,?,?,?,?,?,?)`,
		p.EventID, b2i(p.IsOrganizer), p.Name, p.Email, p.Token, p.Status, p.InvitedAt)
	if isUnique(err) {
		return 0, ErrDuplicate
	}
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ParticipantsByEvent liefert die Wichtel in der Reihenfolge der Erfassung.
func (s *Store) ParticipantsByEvent(ctx context.Context, eventID int64) ([]Participant, error) {
	rows, err := s.q.QueryContext(ctx,
		`SELECT `+participantCols+` FROM participants WHERE event_id = ? ORDER BY id`, eventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Participant
	for rows.Next() {
		p, err := scanParticipant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func (s *Store) ParticipantByToken(ctx context.Context, token string) (*Participant, error) {
	return scanParticipant(s.q.QueryRowContext(ctx,
		`SELECT `+participantCols+` FROM participants WHERE token = ?`, token))
}

func (s *Store) ParticipantByID(ctx context.Context, id int64) (*Participant, error) {
	return scanParticipant(s.q.QueryRowContext(ctx,
		`SELECT `+participantCols+` FROM participants WHERE id = ?`, id))
}

func (s *Store) ParticipantByEmail(ctx context.Context, eventID int64, email string) (*Participant, error) {
	return scanParticipant(s.q.QueryRowContext(ctx,
		`SELECT `+participantCols+` FROM participants WHERE event_id = ? AND email = ?`, eventID, email))
}

// GiverOf liefert die Person, die recipientID beschenkt.
func (s *Store) GiverOf(ctx context.Context, recipientID int64) (*Participant, error) {
	return scanParticipant(s.q.QueryRowContext(ctx,
		`SELECT `+participantCols+` FROM participants WHERE recipient_id = ?`, recipientID))
}

func (s *Store) CountParticipants(ctx context.Context, eventID int64) (int, error) {
	var n int
	err := s.q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM participants WHERE event_id = ?`, eventID).Scan(&n)
	return n, err
}

func (s *Store) DeleteParticipant(ctx context.Context, id int64) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM participants WHERE id = ?`, id)
	return err
}

func (s *Store) UpdateParticipant(ctx context.Context, id int64, status, wishlist, address string) error {
	_, err := s.q.ExecContext(ctx,
		`UPDATE participants SET status = ?, wishlist = ?, address = ? WHERE id = ?`,
		status, wishlist, address, id)
	return err
}

// RenameOrganizer übernimmt den Namen des Oberwichtels in dessen Wichtel-Eintrag.
func (s *Store) RenameOrganizer(ctx context.Context, eventID int64, name string) error {
	_, err := s.q.ExecContext(ctx,
		`UPDATE participants SET name = ? WHERE event_id = ? AND is_organizer = 1`, name, eventID)
	return err
}

// UpdateOrganizerEmail übernimmt eine geänderte Konto-Adresse in die
// Wichtel-Einträge des Oberwichtels in noch nicht ausgelosten Aktionen. Ist
// die neue Adresse dort bereits als anderer Wichtel erfasst, bleibt der
// Eintrag unverändert.
func (s *Store) UpdateOrganizerEmail(ctx context.Context, userID int64, email string) error {
	_, err := s.q.ExecContext(ctx,
		`UPDATE OR IGNORE participants SET email = ?
		  WHERE is_organizer = 1
		    AND event_id IN (SELECT id FROM events WHERE user_id = ? AND drawn_at IS NULL)`,
		email, userID)
	return err
}

func (s *Store) SetInvitedAt(ctx context.Context, id, now int64) error {
	_, err := s.q.ExecContext(ctx, `UPDATE participants SET invited_at = ? WHERE id = ?`, now, id)
	return err
}

func (s *Store) SetRecipient(ctx context.Context, giverID, recipientID int64) error {
	_, err := s.q.ExecContext(ctx,
		`UPDATE participants SET recipient_id = ? WHERE id = ?`, recipientID, giverID)
	return err
}

// --------------------------------------------------------------- Ausnahmen

// Exclusion ist ein ungeordnetes Paar, das sich gegenseitig nicht zieht.
type Exclusion struct{ A, B int64 }

func orderPair(a, b int64) (int64, int64) {
	if a > b {
		return b, a
	}
	return a, b
}

func (s *Store) AddExclusion(ctx context.Context, eventID, a, b int64) error {
	a, b = orderPair(a, b)
	_, err := s.q.ExecContext(ctx,
		`INSERT INTO exclusions (event_id, a_id, b_id) VALUES (?,?,?)`, eventID, a, b)
	if isUnique(err) {
		return ErrDuplicate
	}
	return err
}

func (s *Store) DeleteExclusion(ctx context.Context, eventID, a, b int64) error {
	a, b = orderPair(a, b)
	_, err := s.q.ExecContext(ctx,
		`DELETE FROM exclusions WHERE event_id = ? AND a_id = ? AND b_id = ?`, eventID, a, b)
	return err
}

func (s *Store) ExclusionsByEvent(ctx context.Context, eventID int64) ([]Exclusion, error) {
	rows, err := s.q.QueryContext(ctx,
		`SELECT a_id, b_id FROM exclusions WHERE event_id = ? ORDER BY a_id, b_id`, eventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Exclusion
	for rows.Next() {
		var e Exclusion
		if err := rows.Scan(&e.A, &e.B); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------- Postausgang

// Arten von Nachrichten. Betriebsnachrichten gehen an das Konto selbst oder
// an den Betreiber und unterliegen keinen Versandregeln. Alle übrigen
// Nachrichten löst ein Konto gegenüber Dritten aus; für sie gelten
// Adressbestätigung, Kontingente, Sperren und der Versandstopp.
const (
	MailInvitation = "invitation"
	MailResult     = "result"
	MailUpdate     = "update"
	MailStatus     = "status"

	MailVerify = "verify"
	MailReset  = "reset"
	MailAlert  = "alert"
	MailDigest = "digest"
)

const systemKinds = `'verify','reset','alert','digest'`

// SystemMail meldet, ob kind eine Betriebsnachricht ist.
func SystemMail(kind string) bool {
	switch kind {
	case MailVerify, MailReset, MailAlert, MailDigest:
		return true
	}
	return false
}

// Gründe, aus denen eine Nachricht angehalten wird.
const (
	HoldQuotaUser  = "quota_user"
	HoldQuotaTotal = "quota_total"
)

// Mail ist eine zu versendende Nachricht. Sie wird in derselben Transaktion
// wie die auslösende Änderung gespeichert und danach asynchron versendet.
type Mail struct {
	ID            int64
	ParticipantID sql.NullInt64
	UserID        sql.NullInt64 // auslösendes Konto
	Kind          string
	ToName        string
	ToEmail       string
	Subject       string
	Body          string
	Attempts      int
	Exempt        bool // vom Betreiber freigegeben: Kontingente gelten nicht
}

func (s *Store) Enqueue(ctx context.Context, m Mail, now int64) error {
	_, err := s.q.ExecContext(ctx,
		`INSERT INTO outbox (participant_id, user_id, kind, to_name, to_email, subject, body, next_attempt_at, created_at)
		 VALUES (?,?,?,?,?,?,?,?,?)`,
		m.ParticipantID, m.UserID, m.Kind, m.ToName, m.ToEmail, m.Subject, m.Body, now, now)
	return err
}

// DueMails liefert fällige Nachrichten. Nachrichten eines Kontos an Dritte
// sind erst fällig, wenn dessen Adresse bestätigt und das Konto nicht
// gesperrt ist; mit paused werden nur Betriebsnachrichten geliefert.
func (s *Store) DueMails(ctx context.Context, now int64, limit int, paused bool) ([]Mail, error) {
	rows, err := s.q.QueryContext(ctx,
		`SELECT o.id, o.participant_id, o.user_id, o.kind, o.to_name, o.to_email, o.subject, o.body,
		        o.attempts, o.exempt
		   FROM outbox o LEFT JOIN users u ON u.id = o.user_id
		  WHERE o.failed = 0 AND o.held = 0 AND o.next_attempt_at <= ?
		    AND (o.kind IN (`+systemKinds+`)
		         OR (? = 0 AND (u.id IS NULL OR (u.email_verified_at IS NOT NULL AND u.blocked_at IS NULL))))
		  ORDER BY o.id LIMIT ?`, now, b2i(paused), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Mail
	for rows.Next() {
		var m Mail
		if err := rows.Scan(&m.ID, &m.ParticipantID, &m.UserID, &m.Kind, &m.ToName, &m.ToEmail,
			&m.Subject, &m.Body, &m.Attempts, &m.Exempt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Day liefert den Kalendertag, unter dem der Versand gezählt wird.
func Day(t time.Time) string { return t.Format("2006-01-02") }

// MailSent entfernt eine zugestellte Nachricht samt Inhalt und zählt sie
// für den Tag day. Gespeichert werden nur Tag, Konto, Art und Anzahl.
func (s *Store) MailSent(ctx context.Context, m Mail, day string) error {
	return s.InTx(ctx, func(tx *Store) error {
		if _, err := tx.q.ExecContext(ctx, `DELETE FROM outbox WHERE id = ?`, m.ID); err != nil {
			return err
		}
		_, err := tx.q.ExecContext(ctx,
			`INSERT INTO mail_counts (day, user_id, kind, n) VALUES (?,?,?,1)
			 ON CONFLICT (day, user_id, kind) DO UPDATE SET n = n + 1`,
			day, m.UserID.Int64, m.Kind)
		return err
	})
}

// MailDrop verwirft eine Nachricht, ohne sie zu versenden.
func (s *Store) MailDrop(ctx context.Context, id int64) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM outbox WHERE id = ?`, id)
	return err
}

// MailHold hält eine Nachricht an, bis der Betreiber sie freigibt.
func (s *Store) MailHold(ctx context.Context, id int64, reason string) error {
	_, err := s.q.ExecContext(ctx, `UPDATE outbox SET held = 1, hold_reason = ? WHERE id = ?`, reason, id)
	return err
}

// MailCount liefert, wie viele Nachrichten an Dritte am Tag day versendet
// wurden: für ein Konto oder, mit userID 0, insgesamt.
func (s *Store) MailCount(ctx context.Context, day string, userID int64) (int, error) {
	var n int
	err := s.q.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(n), 0) FROM mail_counts
		  WHERE day = ? AND kind NOT IN (`+systemKinds+`) AND (? = 0 OR user_id = ?)`,
		day, userID, userID).Scan(&n)
	return n, err
}

// MailRetry vermerkt einen Fehlversuch. Mit failed = true wird nicht mehr
// versucht zuzustellen.
func (s *Store) MailRetry(ctx context.Context, id, nextAttemptAt int64, failed bool, lastErr string) error {
	_, err := s.q.ExecContext(ctx,
		`UPDATE outbox SET attempts = attempts + 1, next_attempt_at = ?, failed = ?, last_error = ?
		  WHERE id = ?`, nextAttemptAt, b2i(failed), lastErr, id)
	return err
}

// MailState beschreibt den Versandstand je Wichtel.
type MailState struct{ Pending, Failed, Held bool }

func (s *Store) MailStatesByEvent(ctx context.Context, eventID int64) (map[int64]MailState, error) {
	rows, err := s.q.QueryContext(ctx,
		`SELECT o.participant_id, MAX(o.failed), MIN(o.failed), MAX(o.held)
		   FROM outbox o JOIN participants p ON p.id = o.participant_id
		  WHERE p.event_id = ? GROUP BY o.participant_id`, eventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]MailState{}
	for rows.Next() {
		var id int64
		var maxFailed, minFailed, held int
		if err := rows.Scan(&id, &maxFailed, &minFailed, &held); err != nil {
			return nil, err
		}
		out[id] = MailState{Pending: minFailed == 0, Failed: maxFailed == 1, Held: held == 1}
	}
	return out, rows.Err()
}

// ClearMails verwirft ausstehende und gescheiterte Mails an einen Wichtel,
// bevor eine neue Nachricht eingereiht wird.
func (s *Store) ClearMails(ctx context.Context, participantID int64) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM outbox WHERE participant_id = ?`, participantID)
	return err
}

// ----------------------------------------------------------------- Löschung

// OpsRetentionDays ist die Aufbewahrungsfrist für Versandzähler, Warnungen,
// Missbrauchsmeldungen und das Betreiberprotokoll.
const OpsRetentionDays = 90

// Cleanup setzt die Aufbewahrungsfristen durch und liefert die Anzahl
// gelöschter Aktionen.
//
// Ausgeloste Aktionen: 30 Tage nach dem späteren von Auslosung und
// Aktionsdatum. Nicht ausgeloste Aktionen: nach 120 Tagen ohne Aktivität.
// Konten mit unbestätigter Adresse: nach Ablauf der Bestätigungsfrist.
func (s *Store) Cleanup(ctx context.Context, now int64) (int64, error) {
	const day = 86400
	res, err := s.q.ExecContext(ctx,
		`DELETE FROM events
		  WHERE (drawn_at IS NOT NULL
		         AND MAX(drawn_at, COALESCE(CAST(strftime('%s', event_date) AS INTEGER), 0)) + ? < ?)
		     OR (drawn_at IS NULL AND last_activity_at + ? < ?)`,
		RetentionAfterDrawDays*day, now, RetentionInactiveDays*day, now)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	opsCutoff := now - OpsRetentionDays*day
	steps := []struct {
		query string
		arg   any
	}{
		{`DELETE FROM sessions WHERE expires_at <= ?`, now},
		{`DELETE FROM password_resets WHERE expires_at <= ?`, now},
		{`DELETE FROM email_verifications WHERE expires_at <= ?`, now},
		{`DELETE FROM users WHERE email_verified_at IS NULL AND verify_by > 0 AND verify_by < ?`, now},
		// Gescheiterte und angehaltene Mails werden zwei Wochen aufbewahrt.
		{`DELETE FROM outbox WHERE (failed = 1 OR held = 1) AND created_at < ?`, now - 14*day},
		{`DELETE FROM mail_counts WHERE day < ?`, Day(time.Unix(opsCutoff, 0))},
		{`DELETE FROM alerts WHERE created_at < ?`, opsCutoff},
		{`DELETE FROM abuse_reports WHERE created_at < ?`, opsCutoff},
		{`DELETE FROM admin_log WHERE created_at < ?`, opsCutoff},
	}
	for _, st := range steps {
		if _, err := s.q.ExecContext(ctx, st.query, st.arg); err != nil {
			return n, err
		}
	}
	return n, nil
}
