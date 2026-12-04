package ops

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pblumer/wichtelmat/internal/store"
)

func TestDigest(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	n := &Notifier{AppName: "Testwichtel", BaseURL: "http://wichtel.test", AdminEmails: []string{"chef@example.org"}}
	morning := time.Date(2026, 12, 4, 6, 30, 0, 0, time.Local)
	later := time.Date(2026, 12, 4, 7, 30, 0, 0, time.Local)
	due := func() []store.Mail {
		mails, err := st.DueMails(ctx, later.Add(48*time.Hour).Unix(), 10, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range mails {
			if err := st.MailDrop(ctx, m.ID); err != nil {
				t.Fatal(err)
			}
		}
		return mails
	}

	// Nichts zu berichten: kein Bericht.
	if err := n.Digest(ctx, st, later); err != nil {
		t.Fatal(err)
	}
	if mails := due(); len(mails) != 0 {
		t.Fatalf("%d Berichte ohne Anlass", len(mails))
	}

	// Am Folgetag gibt es eine Registrierung des Vortags zu melden.
	if _, err := st.CreateUser(ctx, "olga@example.org", "Olga", "x", later.Unix()); err != nil {
		t.Fatal(err)
	}
	if err := n.Digest(ctx, st, morning.AddDate(0, 0, 1)); err != nil {
		t.Fatal(err)
	}
	if mails := due(); len(mails) != 0 {
		t.Fatal("Bericht vor der vorgesehenen Stunde versendet")
	}
	for range 2 { // Der zweite Aufruf am selben Tag sendet nichts mehr.
		if err := n.Digest(ctx, st, later.AddDate(0, 0, 1)); err != nil {
			t.Fatal(err)
		}
	}
	mails := due()
	if len(mails) != 1 || mails[0].Kind != store.MailDigest || mails[0].ToEmail != "chef@example.org" {
		t.Fatalf("erwartet genau ein Bericht an den Betreiber: %+v", mails)
	}
	if !strings.Contains(mails[0].Body, "Neue Konten:               1") {
		t.Fatalf("Bericht nennt die Registrierung nicht:\n%s", mails[0].Body)
	}
	if strings.Contains(mails[0].Body, "olga@") {
		t.Fatal("Bericht enthält eine Adresse")
	}
}

func TestIsAdmin(t *testing.T) {
	n := &Notifier{AdminEmails: ParseAdminEmails(" Chef@Example.org, ,zwei@example.org ")}
	if len(n.AdminEmails) != 2 || n.AdminEmails[0] != "chef@example.org" {
		t.Fatalf("Liste falsch zerlegt: %v", n.AdminEmails)
	}
	u := &store.User{Email: "chef@example.org"}
	if n.IsAdmin(u) {
		t.Fatal("unbestätigte Adresse darf keine Betreiberrechte geben")
	}
	u.EmailVerifiedAt.Valid = true
	if !n.IsAdmin(u) {
		t.Fatal("bestätigte Betreiberadresse muss Betreiberrechte geben")
	}
	u.BlockedAt.Valid = true
	if n.IsAdmin(u) || n.IsAdmin(nil) || n.IsAdmin(&store.User{Email: "x@example.org"}) {
		t.Fatal("gesperrte, fehlende oder fremde Konten dürfen keine Betreiberrechte haben")
	}
}
