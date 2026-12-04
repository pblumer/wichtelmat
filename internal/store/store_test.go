package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// TestMigrateFromV1 prüft die Umstellung einer Datenbank im ersten
// Schemastand: Bestehende Konten bleiben erhalten, gelten als unbestätigt
// und versenden bis zur Bestätigung nichts an Dritte.
func TestMigrateFromV1(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "alt.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	for _, stmt := range []string{
		schema,
		"PRAGMA user_version = 1",
		`INSERT INTO users (id, email, name, password_hash, created_at) VALUES (1, 'olga@example.org', 'Olga', 'x', 1)`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Umstellung: %v", err)
	}
	defer st.Close()
	eventID, err := st.CreateEvent(ctx, &Event{UserID: 1, Title: "Alt", OrganizerName: "Olga",
		Date: "2030-12-24", SignupToken: "s", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	p := &Participant{EventID: eventID, Name: "Anna", Email: "anna@example.org", Token: "t",
		Status: StatusInvited, InvitedAt: now}
	if p.ID, err = st.AddParticipant(ctx, p); err != nil {
		t.Fatal(err)
	}
	mail := Mail{ParticipantID: sql.NullInt64{Int64: p.ID, Valid: true}, UserID: sql.NullInt64{Int64: 1, Valid: true},
		Kind: MailInvitation, ToName: "Anna", ToEmail: "anna@example.org", Subject: "s", Body: "b"}
	if err := st.Enqueue(ctx, mail, now); err != nil {
		t.Fatal(err)
	}

	u, err := st.UserByID(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if u.Verified() || u.Blocked() || u.VerifyBy != 0 {
		t.Fatalf("bestehendes Konto nach der Umstellung: %+v", u)
	}
	if due, _ := st.DueMails(ctx, now+1, 10, false); len(due) != 0 {
		t.Fatalf("%d Mails eines unbestätigten Kontos fällig", len(due))
	}
	// Ohne Frist wird das bestehende Konto nicht gelöscht.
	if _, err := st.Cleanup(ctx, now+365*86400); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UserByID(ctx, 1); err != nil {
		t.Fatalf("bestehendes Konto wurde gelöscht: %v", err)
	}
}

func TestRaiseAlertDeduplicates(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const now = 1_800_000_000
	raise := func(kind string, userID, at int64) bool {
		created, err := st.RaiseAlert(ctx, kind, userID, "m", at)
		if err != nil {
			t.Fatal(err)
		}
		return created
	}
	if !raise(AlertSMTPErrors, 0, now) || raise(AlertSMTPErrors, 0, now+10) {
		t.Fatal("offene Warnung derselben Art muss eine zweite unterdrücken")
	}
	if !raise(AlertMailFailed, 0, now) {
		t.Fatal("eine andere Art ist eine eigene Warnung")
	}
	alerts, _ := st.Alerts(ctx, true, 10)
	for _, a := range alerts {
		if err := st.AckAlert(ctx, a.ID, now+20); err != nil {
			t.Fatal(err)
		}
	}
	// Quittiert, aber jünger als 24 Stunden: weiterhin keine Wiederholung.
	if raise(AlertSMTPErrors, 0, now+3600) {
		t.Fatal("quittierte Warnung wurde innerhalb von 24 Stunden wiederholt")
	}
	if !raise(AlertSMTPErrors, 0, now+90000) {
		t.Fatal("nach 24 Stunden muss eine neue Warnung möglich sein")
	}
}

func TestRedactAddresses(t *testing.T) {
	got := RedactAddresses("550 5.1.1 <anna.muster@example.org>: Recipient address rejected")
	want := "550 5.1.1 <…@example.org>: Recipient address rejected"
	if got != want {
		t.Fatalf("%q, erwartet %q", got, want)
	}
}
