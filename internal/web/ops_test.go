package web

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pblumer/wichtelmat/internal/mailer"
	"github.com/pblumer/wichtelmat/internal/store"
)

func mustNotContain(t *testing.T, body, unwanted string) {
	t.Helper()
	if strings.Contains(body, unwanted) {
		t.Fatalf("unerwünschter Text %q in:\n%s", unwanted, body)
	}
}

func (e *testEnv) user(email string) *store.User {
	e.t.Helper()
	u, err := e.store.UserByEmail(context.Background(), email)
	if err != nil {
		e.t.Fatalf("Konto %s: %v", email, err)
	}
	return u
}

func (e *testEnv) invite(c *http.Client, eventID int64, name, email string) string {
	e.t.Helper()
	_, body := e.post(c, "/aktionen/"+itoa(eventID)+"/wichtel", url.Values{"name": {name}, "email": {email}})
	return body
}

// admin registriert das Betreiberkonto und bestätigt dessen Adresse.
func (e *testEnv) admin() *http.Client {
	e.t.Helper()
	c := e.client()
	e.register(c, adminEmail)
	return c
}

// recorder sammelt versendete Nachrichten.
type recorder struct {
	mu   sync.Mutex
	sent []mailer.Message
}

func (r *recorder) Send(_ context.Context, m mailer.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, m)
	return nil
}

func (r *recorder) take() []mailer.Message {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.sent
	r.sent = nil
	return out
}

func (e *testEnv) worker(policy mailer.Policy) (*mailer.Worker, *recorder) {
	rec := &recorder{}
	return &mailer.Worker{
		Store: e.store, Sender: rec, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Wake: make(chan struct{}, 1), Policy: policy, Alerts: e.srv.ops,
	}, rec
}

func TestVerificationGatesMail(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	c := e.client()
	_, body := e.post(c, "/start", startForm("olga@example.org"))
	mustContain(t, body, "Ihre E-Mail-Adresse ist noch nicht bestätigt.")
	mustContain(t, e.invite(c, 1, "Anna", "anna@example.org"), "Anna wurde eingeladen.")

	// Vor der Bestätigung verlässt nur die Bestätigungsmail den Postausgang.
	mails := e.drain()
	if len(mails) != 1 || mails[0].Kind != store.MailVerify || mails[0].ToEmail != "olga@example.org" {
		t.Fatalf("vor der Bestätigung dürfen nur Bestätigungsmails fällig sein: %+v", mails)
	}
	_, body = e.get(c, "/aktionen/1")
	mustContain(t, body, "wartet auf Ihre Adressbestätigung")

	// Die Selbstanmeldung ist bis zur Bestätigung geschlossen.
	ev, _ := e.store.EventByID(ctx, 1)
	if status, _ := e.get(e.client(), "/mitmachen/"+ev.SignupToken); status != http.StatusForbidden {
		t.Fatalf("Selbstanmeldung bei unbestätigtem Konto: Status %d, erwartet 403", status)
	}

	// Der Abruf des Links allein bestätigt nichts (Mail-Scanner).
	path := verifyPath(t, mails, "olga@example.org")
	status, body := e.get(e.client(), path)
	if status != http.StatusOK {
		t.Fatalf("Bestätigungsseite: Status %d", status)
	}
	mustContain(t, body, "Adresse bestätigen")
	if e.user("olga@example.org").Verified() {
		t.Fatal("der Abruf des Links hat die Adresse bestätigt")
	}

	_, body = e.post(e.client(), path, nil)
	mustContain(t, body, "Ihre E-Mail-Adresse ist bestätigt.")
	if !e.user("olga@example.org").Verified() {
		t.Fatal("Adresse ist nach der Bestätigung nicht bestätigt")
	}
	if status, _ := e.post(e.client(), path, nil); status != http.StatusNotFound {
		t.Fatalf("verbrauchter Bestätigungslink: Status %d, erwartet 404", status)
	}

	mails = e.drain()
	if len(mails) != 1 || mails[0].Kind != store.MailInvitation || mails[0].ToEmail != "anna@example.org" {
		t.Fatalf("nach der Bestätigung muss die Einladung fällig sein: %+v", mails)
	}
	_, body = e.get(c, "/aktionen/1")
	mustNotContain(t, body, "noch nicht bestätigt")
}

func TestVerificationResendAndPasswordReset(t *testing.T) {
	e := newTestEnv(t)
	c := e.client()
	e.post(c, "/start", startForm("olga@example.org"))
	first := verifyPath(t, e.drain(), "olga@example.org")

	_, body := e.post(c, "/konto/bestaetigung", nil)
	mustContain(t, body, "erneut an olga@example.org gesendet")
	second := verifyPath(t, e.drain(), "olga@example.org")
	if status, _ := e.get(e.client(), first); status != http.StatusNotFound {
		t.Fatalf("ersetzter Bestätigungslink: Status %d, erwartet 404", status)
	}
	if status, _ := e.get(e.client(), second); status != http.StatusOK {
		t.Fatalf("neuer Bestätigungslink: Status %d", status)
	}

	// Wer das Kennwort über den zugesandten Link zurücksetzt, hat die
	// Adresse damit ebenfalls bestätigt.
	e.post(e.client(), "/kennwort/vergessen", url.Values{"email": {"olga@example.org"}})
	reset := regexp.MustCompile(`/kennwort/neu/[A-Za-z0-9_-]+`).FindString(e.drain()[0].Body)
	e.post(e.client(), reset, url.Values{"password": {"neues-kennwort-456"}})
	if !e.user("olga@example.org").Verified() {
		t.Fatal("Zurücksetzen des Kennworts hat die Adresse nicht bestätigt")
	}
}

func TestEmailChangeNeedsConfirmation(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	c := e.client()
	e.register(c, "olga@example.org")
	other := e.client()
	e.register(other, "besetzt@example.org")

	form := url.Values{"name": {"Olga"}, "current_password": {"sehr-geheim-123"}}
	form.Set("email", "besetzt@example.org")
	_, body := e.post(c, "/konto/profil", form)
	mustContain(t, body, "wird bereits von einem anderen Konto verwendet")

	form.Set("email", "neu@example.org")
	_, body = e.post(c, "/konto/profil", form)
	mustContain(t, body, "wartet auf Bestätigung")
	if u := e.user("olga@example.org"); !u.Verified() {
		t.Fatal("die bisherige Adresse muss bis zur Bestätigung gültig bleiben")
	}
	if _, err := e.store.UserByEmail(ctx, "neu@example.org"); err == nil {
		t.Fatal("die neue Adresse gilt bereits vor der Bestätigung")
	}

	_, body = e.post(c, verifyPath(t, e.drain(), "neu@example.org"), nil)
	mustContain(t, body, "Ihre E-Mail-Adresse ist bestätigt.")
	if u := e.user("neu@example.org"); !u.Verified() {
		t.Fatal("neue Adresse ist nicht bestätigt")
	}
	parts, _ := e.store.ParticipantsByEvent(ctx, 1)
	if parts[0].Email != "neu@example.org" {
		t.Fatalf("Adresse des Oberwichtels in der Aktion: %s", parts[0].Email)
	}
}

func TestAdminAccess(t *testing.T) {
	e := newTestEnv(t)
	paths := []string{"/admin", "/admin/konten", "/admin/konten/1", "/admin/versand", "/admin/protokoll"}

	// Unangemeldet und als gewöhnliches Konto: nicht vorhanden.
	user := e.client()
	e.register(user, "olga@example.org")
	for _, c := range []*http.Client{e.client(), user} {
		for _, p := range paths {
			if status, _ := e.get(c, p); status != http.StatusNotFound {
				t.Fatalf("%s ohne Betreiberrechte: Status %d, erwartet 404", p, status)
			}
		}
		if status, _ := e.post(c, "/admin/schalter", url.Values{"key": {"mail"}, "value": {"1"}}); status != http.StatusNotFound {
			t.Fatalf("Schalter ohne Betreiberrechte: Status %d, erwartet 404", status)
		}
	}
	if paused, _ := e.store.Flag(context.Background(), store.SettingMailPaused); paused {
		t.Fatal("Schalter wurde ohne Betreiberrechte gestellt")
	}
	_, body := e.get(user, "/aktionen")
	mustNotContain(t, body, `href="/admin"`)

	// Die Betreiberadresse allein genügt nicht: Sie muss bestätigt sein.
	// Sonst könnte jede Person das Konto vor dem Betreiber anlegen.
	admin := e.client()
	e.post(admin, "/start", startForm(adminEmail))
	if status, _ := e.get(admin, "/admin"); status != http.StatusNotFound {
		t.Fatalf("unbestätigte Betreiberadresse: Status %d, erwartet 404", status)
	}
	e.post(admin, verifyPath(t, e.drain(), adminEmail), nil)
	for _, p := range paths {
		status, body := e.get(admin, p)
		if status != http.StatusOK {
			t.Fatalf("%s als Betreiber: Status %d\n%s", p, status, body)
		}
		mustNotContain(t, body, "no value")
	}
	_, body = e.get(admin, "/admin")
	mustContain(t, body, "Betriebsübersicht")
	mustContain(t, body, `href="/admin"`)
	// Kodierte Schreibweisen des Pfads erreichen die Betreiberseiten nicht,
	// auch nicht für den Betreiber: Ein vorgeschalteter Schutz für /admin
	// liesse sich sonst umgehen.
	for _, p := range []string{"/%61dmin", "/admin%2Fkonten", "/adm%69n/konten"} {
		if status, _ := e.get(admin, p); status != http.StatusNotFound {
			t.Fatalf("%s: Status %d, erwartet 404", p, status)
		}
	}
	_, body = e.get(admin, "/admin/konten?q=olga@")
	mustContain(t, body, "olga@example.org")
	mustNotContain(t, body, adminEmail+"</a>")
}

func TestAdminShowsNoParticipantData(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin()
	c := e.client()
	e.register(c, "olga@example.org")
	olga := e.user("olga@example.org")
	events, _ := e.store.EventsByUser(ctx, olga.ID)
	eventID := events[0].ID

	e.invite(c, eventID, "Zacharias Wichtel", "zach@geheim.example")
	e.invite(c, eventID, "Yvonne Wichtel", "yvonne@geheim.example")
	link := personalLink(t, e.drain()[0])
	e.post(e.client(), link, url.Values{"action": {"accept"}, "wishlist": {"Streng geheimer Wunsch"}})
	e.drain()

	pages := []string{"/admin", "/admin/konten", "/admin/konten/" + itoa(olga.ID), "/admin/versand", "/admin/protokoll"}
	for _, p := range pages {
		_, body := e.get(admin, p)
		for _, secret := range []string{"Zacharias", "Yvonne", "zach@", "yvonne@", "Streng geheimer Wunsch", strings.TrimPrefix(link, "/w/")} {
			mustNotContain(t, body, secret)
		}
	}
	// Sichtbar sind Rahmendaten, Einladungstext, Mengen und Domains.
	_, body := e.get(admin, "/admin/konten/"+itoa(olga.ID))
	mustContain(t, body, "Weihnachten im Büro")
	mustContain(t, body, "Wir wichteln wieder.")
	mustContain(t, body, "geheim.example (2)")
	mustContain(t, body, "2 eingeladen, 1 zugesagt")
}

func TestQuotaHoldAndRelease(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin()
	c := e.client()
	e.register(c, "olga@example.org")
	olga := e.user("olga@example.org")
	events, _ := e.store.EventsByUser(ctx, olga.ID)
	eventID := events[0].ID
	w, rec := e.worker(mailer.Policy{QuotaUser: 2})

	for _, name := range []string{"anna", "ben", "cleo"} {
		e.invite(c, eventID, name, name+"@example.org")
	}
	w.Flush(ctx)
	invitations, alerts := 0, 0
	for _, m := range rec.take() {
		switch {
		case strings.HasPrefix(m.Subject, "Einladung"):
			invitations++
		case m.ToEmail == adminEmail && strings.Contains(m.Subject, "Warnung"):
			alerts++
			mustContain(t, m.Body, "olga@example.org hat das Tageskontingent von 2 Nachrichten erreicht")
		}
	}
	if invitations != 2 || alerts != 1 {
		t.Fatalf("%d Einladungen und %d Warnungen versendet, erwartet 2 und 1", invitations, alerts)
	}

	_, body := e.get(c, "/aktionen/"+itoa(eventID))
	mustContain(t, body, "Versand angehalten")
	_, body = e.get(admin, "/admin")
	mustContain(t, body, "Tageskontingent eines Kontos erreicht")
	_, body = e.get(admin, "/admin/versand")
	mustContain(t, body, "Tageskontingent des Kontos erreicht")

	// Ein weiterer Lauf ändert nichts: Angehaltenes bleibt liegen, und die
	// Warnung wird nicht wiederholt.
	w.Flush(ctx)
	if again := rec.take(); len(again) != 0 {
		t.Fatalf("%d Nachrichten trotz angehaltenem Versand", len(again))
	}

	_, body = e.post(admin, "/admin/konten/"+itoa(olga.ID)+"/mails", url.Values{"action": {"release"}})
	mustContain(t, body, "Freigegeben: 1 Nachricht.")
	w.Flush(ctx)
	if sent := rec.take(); len(sent) != 1 || !strings.HasPrefix(sent[0].Subject, "Einladung") {
		t.Fatalf("freigegebene Einladung wurde nicht versendet: %+v", sent)
	}
	_, body = e.get(admin, "/admin/protokoll")
	mustContain(t, body, "Angehaltene Nachrichten freigegeben")
}

var reportRe = regexp.MustCompile(`http://wichtel\.test(/melden/[A-Za-z0-9_-]+)`)

func TestReportAndSuppression(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin()
	c := e.client()
	e.register(c, "olga@example.org")
	olga := e.user("olga@example.org")
	events, _ := e.store.EventsByUser(ctx, olga.ID)
	eventID := events[0].ID

	e.invite(c, eventID, "Anna", "anna@example.org")
	invite := e.drain()[0]
	match := reportRe.FindStringSubmatch(invite.Body)
	if match == nil {
		t.Fatalf("kein Meldelink in der Einladung:\n%s", invite.Body)
	}
	guest := e.client()
	status, body := e.get(guest, match[1])
	if status != http.StatusOK {
		t.Fatalf("Meldeseite: Status %d", status)
	}
	mustContain(t, body, "Als Missbrauch melden")

	_, body = e.post(guest, match[1], url.Values{"action": {"report"}})
	mustContain(t, body, "keine Einladungen mehr")
	mustContain(t, body, "an den Betreiber weitergeleitet")
	// Eine wiederholte Meldung derselben Einladung zählt nicht erneut.
	e.post(guest, match[1], url.Values{"action": {"report"}})

	p, _ := e.store.ParticipantByEmail(ctx, eventID, "anna@example.org")
	if p.Status != store.StatusDeclined {
		t.Fatalf("Status nach der Meldung: %s", p.Status)
	}
	au, _ := e.store.AdminUserByID(ctx, time.Now(), olga.ID)
	if au.Reports != 1 {
		t.Fatalf("%d Meldungen gezählt, erwartet 1", au.Reports)
	}
	mails := e.drain()
	if len(mails) != 1 || mails[0].Kind != store.MailAlert || mails[0].ToEmail != adminEmail {
		t.Fatalf("erwartet genau eine Warnmail an den Betreiber: %+v", mails)
	}
	_, body = e.get(admin, "/admin")
	mustContain(t, body, "Missbrauchsmeldung")
	_, body = e.get(admin, "/admin/versand")
	mustContain(t, body, "olga@example.org")

	// Die Adresse lässt sich nicht mehr einladen, auch nicht von anderen
	// Konten und nicht über die Selbstanmeldung.
	mustContain(t, e.invite(c, eventID, "Anna", "anna@example.org"), "möchte keine Einladungen erhalten")
	_, body = e.post(c, "/aktionen/"+itoa(eventID)+"/wichtel/"+itoa(p.ID)+"/senden", nil)
	mustContain(t, body, "möchte keine Einladungen erhalten")
	second := e.client()
	e.register(second, "peter@example.org")
	peter := e.user("peter@example.org")
	events, _ = e.store.EventsByUser(ctx, peter.ID)
	mustContain(t, e.invite(second, events[0].ID, "Anna", "Anna@Example.org"), "möchte keine Einladungen erhalten")
	ev, _ := e.store.EventByID(ctx, events[0].ID)
	_, body = e.post(e.client(), "/mitmachen/"+ev.SignupToken, url.Values{"name": {"Anna"}, "email": {"anna@example.org"}})
	mustContain(t, body, "Wir haben eine E-Mail an anna@example.org gesendet")
	if n, _ := e.store.CountParticipants(ctx, events[0].ID); n != 1 {
		t.Fatalf("gesperrte Adresse wurde über die Selbstanmeldung erfasst (%d Wichtel)", n)
	}
	if left := e.drain(); len(left) != 0 {
		t.Fatalf("%d Mails an eine gesperrte Adresse", len(left))
	}

	// Der Betreiber hebt die Sperre auf.
	_, body = e.post(admin, "/admin/sperrliste/entfernen", url.Values{"email": {"anna@example.org"}})
	mustContain(t, body, "von der Sperrliste entfernt")
	mustContain(t, e.invite(second, events[0].ID, "Anna", "anna@example.org"), "Anna wurde eingeladen.")
	_, body = e.get(admin, "/admin/protokoll")
	mustContain(t, body, "Domain example.org")
	mustNotContain(t, body, "anna@example.org")

	// Der Meldelink des Oberwichtels existiert nicht.
	parts, _ := e.store.ParticipantsByEvent(ctx, eventID)
	if status, _ := e.get(guest, "/melden/"+parts[0].Token); status != http.StatusNotFound {
		t.Fatalf("Meldelink des Oberwichtels: Status %d, erwartet 404", status)
	}
}

func TestSuppressionDropsQueuedInvitation(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	c := e.client()
	e.register(c, "olga@example.org")
	w, rec := e.worker(mailer.Policy{})
	e.invite(c, 1, "Anna", "anna@example.org")
	// Die Sperre entsteht, während die Einladung noch im Postausgang liegt.
	if err := e.store.Suppress(ctx, "anna@example.org", time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	w.Flush(ctx)
	if sent := rec.take(); len(sent) != 0 {
		t.Fatalf("Einladung an gesperrte Adresse versendet: %+v", sent)
	}
	states, _ := e.store.MailStatesByEvent(ctx, 1)
	if len(states) != 0 {
		t.Fatalf("verworfene Einladung liegt weiter im Postausgang: %+v", states)
	}
}

func TestAdminBlockAndSwitches(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin()
	c := e.client()
	e.register(c, "olga@example.org")
	olga := e.user("olga@example.org")
	events, _ := e.store.EventsByUser(ctx, olga.ID)
	eventID := events[0].ID
	account := "/admin/konten/" + itoa(olga.ID)
	e.invite(c, eventID, "Anna", "anna@example.org")

	// Sperre: abgemeldet, keine Anmeldung, kein Versand.
	_, body := e.post(admin, account+"/sperren", nil)
	mustContain(t, body, "Das Konto wurde gesperrt")
	_, body = e.get(c, "/aktionen")
	mustContain(t, body, "Bitte melden Sie sich an.")
	_, body = e.post(c, "/anmelden", url.Values{"email": {"olga@example.org"}, "password": {"sehr-geheim-123"}})
	mustContain(t, body, "vom Betreiber gesperrt")
	if mails := e.drain(); len(mails) != 0 {
		t.Fatalf("%d Mails eines gesperrten Kontos versendet", len(mails))
	}
	ev, _ := e.store.EventByID(ctx, eventID)
	if status, _ := e.get(e.client(), "/mitmachen/"+ev.SignupToken); status != http.StatusForbidden {
		t.Fatalf("Selbstanmeldung bei gesperrtem Konto: Status %d, erwartet 403", status)
	}

	_, body = e.post(admin, account+"/entsperren", nil)
	mustContain(t, body, "Die Sperre wurde aufgehoben")
	if mails := e.drain(); len(mails) != 1 || mails[0].Kind != store.MailInvitation {
		t.Fatalf("nach der Entsperrung muss die Einladung fällig sein: %+v", mails)
	}

	// Das eigene Konto lässt sich weder sperren noch löschen.
	self := "/admin/konten/" + itoa(e.user(adminEmail).ID)
	_, body = e.post(admin, self+"/sperren", nil)
	mustContain(t, body, "Das eigene Konto lässt sich nicht sperren.")
	e.post(admin, self+"/loeschen", nil)
	if status, _ := e.get(admin, "/admin"); status != http.StatusOK {
		t.Fatal("Betreiber hat sich selbst ausgesperrt")
	}

	// Versandstopp: Nachrichten an Dritte warten, Betriebsmails nicht.
	_, body = e.post(admin, "/admin/schalter", url.Values{"key": {"mail"}, "value": {"1"}})
	mustContain(t, body, "Versand an Dritte gestoppt.")
	e.post(c, "/anmelden", url.Values{"email": {"olga@example.org"}, "password": {"sehr-geheim-123"}})
	e.invite(c, eventID, "Ben", "ben@example.org")
	e.post(e.client(), "/kennwort/vergessen", url.Values{"email": {"olga@example.org"}})
	mails := e.drain()
	if len(mails) != 1 || mails[0].Kind != store.MailReset {
		t.Fatalf("bei gestopptem Versand darf nur die Kennwort-Mail fällig sein: %+v", mails)
	}
	e.post(admin, "/admin/schalter", url.Values{"key": {"mail"}, "value": {"0"}})
	if mails := e.drain(); len(mails) != 1 || mails[0].ToEmail != "ben@example.org" {
		t.Fatalf("nach dem Fortsetzen muss die Einladung fällig sein: %+v", mails)
	}

	// Geschlossene Registrierung.
	e.post(admin, "/admin/schalter", url.Values{"key": {"registration"}, "value": {"1"}})
	if status, _ := e.get(e.client(), "/start"); status != http.StatusForbidden {
		t.Fatalf("Registrierungsformular bei geschlossener Registrierung: Status %d", status)
	}
	status, body := e.post(e.client(), "/start", startForm("spaet@example.org"))
	if status != http.StatusForbidden {
		t.Fatalf("Registrierung bei geschlossener Registrierung: Status %d", status)
	}
	mustContain(t, body, "keine neuen Konten")
	if _, err := e.store.UserByEmail(ctx, "spaet@example.org"); err == nil {
		t.Fatal("Konto wurde trotz geschlossener Registrierung angelegt")
	}

	// Aktion und Konto löschen.
	_, body = e.post(admin, "/admin/aktionen/"+itoa(eventID)+"/loeschen", nil)
	mustContain(t, body, "wurde gelöscht")
	if _, err := e.store.EventByID(ctx, eventID); err == nil {
		t.Fatal("Aktion besteht nach dem Löschen durch den Betreiber weiter")
	}
	_, body = e.post(admin, account+"/loeschen", nil)
	mustContain(t, body, "wurde mit allen Aktionen gelöscht")
	if _, err := e.store.UserByEmail(ctx, "olga@example.org"); err == nil {
		t.Fatal("Konto besteht nach dem Löschen durch den Betreiber weiter")
	}
	_, body = e.get(admin, "/admin/protokoll")
	for _, want := range []string{"Konto gesperrt", "Konto entsperrt", "Versand an Dritte gestoppt", "Registrierung geschlossen", "Aktion gelöscht", "Konto gelöscht"} {
		mustContain(t, body, want)
	}
}

func TestSignupBurstAlert(t *testing.T) {
	e := newTestEnvWith(t, func(c *Config) { c.AlertSignupsPerHour = 2 })
	e.post(e.client(), "/start", startForm("eins@example.org"))
	if n, _ := e.store.CountOpenAlerts(context.Background()); n != 0 {
		t.Fatalf("%d Warnungen nach der ersten Registrierung", n)
	}
	e.post(e.client(), "/start", startForm("zwei@example.org"))
	e.post(e.client(), "/start", startForm("drei@example.org"))
	if n, _ := e.store.CountOpenAlerts(context.Background()); n != 1 {
		t.Fatalf("%d Warnungen, erwartet genau 1", n)
	}
	alerts := 0
	for _, m := range e.drain() {
		if m.Kind == store.MailAlert {
			alerts++
			mustContain(t, m.Subject, "Viele Registrierungen")
		}
	}
	if alerts != 1 {
		t.Fatalf("%d Warnmails, erwartet 1", alerts)
	}
}

func TestCleanupUnverifiedAccounts(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	const day = 86400
	now := time.Now().Unix()
	old, _ := e.store.CreateUser(ctx, "alt@example.org", "Alt", "x", now-(store.VerifyGraceDays+1)*day)
	fresh, _ := e.store.CreateUser(ctx, "neu@example.org", "Neu", "x", now-day)
	confirmed, _ := e.store.CreateUser(ctx, "fest@example.org", "Fest", "x", now-30*day)
	if err := e.store.MarkEmailVerified(ctx, confirmed, "fest@example.org", now-29*day); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.Cleanup(ctx, now); err != nil {
		t.Fatal(err)
	}
	for id, keep := range map[int64]bool{old: false, fresh: true, confirmed: true} {
		_, err := e.store.UserByID(ctx, id)
		if keep && err != nil {
			t.Errorf("Konto %d wurde fälschlich gelöscht", id)
		}
		if !keep && err == nil {
			t.Errorf("unbestätigtes Konto %d wurde nicht gelöscht", id)
		}
	}
}
