package web

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pblumer/wichtelmat/internal/store"
)

type testEnv struct {
	t     *testing.T
	srv   *Server
	store *store.Store
	http  *httptest.Server
}

const adminEmail = "chef@example.org"

func newTestEnv(t *testing.T) *testEnv { return newTestEnvWith(t, nil) }

func newTestEnvWith(t *testing.T, adjust func(*Config)) *testEnv {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := Config{AppName: "Testwichtel", BaseURL: "http://wichtel.test", AdminEmails: []string{adminEmail}}
	if adjust != nil {
		adjust(&cfg)
	}
	srv, err := New(cfg, st, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &testEnv{t: t, srv: srv, store: st, http: ts}
}

// client liefert einen Browser-Ersatz mit eigenem Cookie-Speicher.
func (e *testEnv) client() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
}

func (e *testEnv) get(c *http.Client, path string) (int, string) {
	e.t.Helper()
	resp, err := c.Get(e.http.URL + path)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func (e *testEnv) post(c *http.Client, path string, form url.Values) (int, string) {
	e.t.Helper()
	resp, err := c.PostForm(e.http.URL+path, form)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// drain liefert alle fälligen Mails und leert den Postausgang.
func (e *testEnv) drain() []store.Mail {
	e.t.Helper()
	ctx := context.Background()
	// Wie der Mailversand berücksichtigt der Helfer den Versandstopp.
	paused, err := e.store.Flag(ctx, store.SettingMailPaused)
	if err != nil {
		e.t.Fatal(err)
	}
	mails, err := e.store.DueMails(ctx, time.Now().Add(time.Hour).Unix(), 1000, paused)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, m := range mails {
		if err := e.store.MailSent(ctx, m, store.Day(time.Now())); err != nil {
			e.t.Fatal(err)
		}
	}
	return mails
}

var verifyRe = regexp.MustCompile(`/bestaetigen/[A-Za-z0-9_-]+`)

// verifyPath sucht in den Mails den Bestätigungslink an die Adresse email.
func verifyPath(t *testing.T, mails []store.Mail, email string) string {
	t.Helper()
	for _, m := range mails {
		if m.Kind == store.MailVerify && m.ToEmail == email {
			if path := verifyRe.FindString(m.Body); path != "" {
				return path
			}
		}
	}
	t.Fatalf("keine Bestätigungsmail an %s", email)
	return ""
}

// register legt Konto und erste Aktion an und bestätigt die Adresse über
// den zugesandten Link. Der Postausgang ist danach leer.
func (e *testEnv) register(c *http.Client, email string) {
	e.t.Helper()
	status, body := e.post(c, "/start", startForm(email))
	if status != http.StatusOK {
		e.t.Fatalf("Start: Status %d\n%s", status, body)
	}
	_, body = e.post(c, verifyPath(e.t, e.drain(), email), nil)
	mustContain(e.t, body, "Ihre E-Mail-Adresse ist bestätigt.")
}

var linkRe = regexp.MustCompile(`http://wichtel\.test(/w/[A-Za-z0-9_-]+)`)

func personalLink(t *testing.T, m store.Mail) string {
	t.Helper()
	match := linkRe.FindStringSubmatch(m.Body)
	if match == nil {
		t.Fatalf("kein persönlicher Link in Mail an %s:\n%s", m.ToEmail, m.Body)
	}
	return match[1]
}

func mustContain(t *testing.T, body, want string) {
	t.Helper()
	if !strings.Contains(body, want) {
		t.Fatalf("erwarteter Text %q fehlt in:\n%s", want, body)
	}
}

func futureDate() string { return time.Now().AddDate(0, 1, 0).Format("2006-01-02") }

func startForm(email string) url.Values {
	return url.Values{
		"email": {email}, "password": {"sehr-geheim-123"},
		"title": {"Weihnachten im Büro"}, "organizer_name": {"Olga"},
		"date": {futureDate()}, "budget": {"CHF 20"},
		"wishlist": {"1"}, "notify": {"1"},
		"invitation": {"Wir wichteln wieder."},
	}
}

func TestFullFlow(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	organizer := e.client()

	// Konto und Aktion anlegen.
	status, body := e.post(organizer, "/start", startForm("olga@example.org"))
	if status != http.StatusOK {
		t.Fatalf("Start: Status %d\n%s", status, body)
	}
	mustContain(t, body, "Laden Sie nun die Wichtel ein")
	mustContain(t, body, "Weihnachten im Büro")
	if strings.Contains(body, "no value") {
		t.Fatal("Vorlage gibt «no value» aus")
	}
	e.post(organizer, verifyPath(t, e.drain(), "olga@example.org"), nil)

	// Drei Wichtel einladen.
	for _, p := range [][2]string{{"Anna", "anna@example.org"}, {"Ben", "ben@example.org"}, {"Cleo", "cleo@example.org"}} {
		_, body = e.post(organizer, "/aktionen/1/wichtel", url.Values{"name": {p[0]}, "email": {p[1]}})
		mustContain(t, body, p[0]+" wurde eingeladen.")
	}
	_, body = e.post(organizer, "/aktionen/1/wichtel", url.Values{"name": {"Anna 2"}, "email": {"ANNA@example.org"}})
	mustContain(t, body, "bereits erfasst")

	invites := e.drain()
	if len(invites) != 3 {
		t.Fatalf("%d Einladungen, erwartet 3", len(invites))
	}
	links := map[string]string{}
	for _, m := range invites {
		mustContain(t, m.Body, "Wir wichteln wieder.")
		mustContain(t, m.Body, "CHF 20")
		links[m.ToEmail] = personalLink(t, m)
	}

	// Vor der Auslosung: zu wenige Zusagen.
	_, body = e.post(organizer, "/aktionen/1/auslosen", nil)
	mustContain(t, body, "mindestens 3 bestätigte Wichtel")

	// Anna und Ben sagen zu, Cleo sagt ab.
	guest := e.client()
	status, body = e.get(guest, links["anna@example.org"])
	if status != http.StatusOK {
		t.Fatalf("Teilnehmerseite: Status %d", status)
	}
	mustContain(t, body, "Hallo Anna!")
	if strings.Contains(body, "no value") {
		t.Fatal("Vorlage gibt «no value» aus")
	}
	_, body = e.post(guest, links["anna@example.org"], url.Values{"action": {"accept"}, "wishlist": {"Ein Buch"}})
	mustContain(t, body, "Sie haben zugesagt")
	e.post(guest, links["ben@example.org"], url.Values{"action": {"accept"}, "wishlist": {"Socken"}})
	_, body = e.post(guest, links["cleo@example.org"], url.Values{"action": {"decline"}})
	mustContain(t, body, "Sie haben abgesagt")

	notes := e.drain()
	if len(notes) != 3 {
		t.Fatalf("%d Statusmeldungen, erwartet 3", len(notes))
	}
	for _, m := range notes {
		if m.ToEmail != "olga@example.org" {
			t.Fatalf("Statusmeldung an %s statt an den Oberwichtel", m.ToEmail)
		}
	}

	// Bei drei Wichteln macht eine Ausnahme die Auslosung unmöglich.
	parts, _ := e.store.ParticipantsByEvent(ctx, 1)
	ids := map[string]string{}
	for _, p := range parts {
		ids[p.Name] = itoa(p.ID)
	}
	_, body = e.post(organizer, "/aktionen/1/ausnahmen", url.Values{"a": {ids["Olga"]}, "b": {ids["Anna"]}})
	mustContain(t, body, "Die Ausnahme wurde gespeichert.")
	mustContain(t, body, "keine Auslosung möglich")
	_, body = e.post(organizer, "/aktionen/1/auslosen", nil)
	mustContain(t, body, "keine Auslosung möglich")
	if ev, _ := e.store.EventByID(ctx, 1); ev.Drawn() {
		t.Fatal("Aktion trotz unmöglicher Auslosung als ausgelost markiert")
	}
	e.post(organizer, "/aktionen/1/ausnahmen/entfernen", url.Values{"a": {ids["Olga"]}, "b": {ids["Anna"]}})

	// Auslosung.
	_, body = e.post(organizer, "/aktionen/1/auslosen", nil)
	mustContain(t, body, "Die Auslosung ist erfolgt. 3 Wichtel")
	parts, _ = e.store.ParticipantsByEvent(ctx, 1)
	received := map[int64]bool{}
	names := map[int64]string{}
	for _, p := range parts {
		names[p.ID] = p.Name
	}
	for _, p := range parts {
		if p.Name == "Cleo" {
			if p.RecipientID.Valid {
				t.Fatal("abgesagter Wichtel wurde ausgelost")
			}
			continue
		}
		if !p.RecipientID.Valid || p.RecipientID.Int64 == p.ID {
			t.Fatalf("%s hat keine gültige Zuordnung", p.Name)
		}
		if names[p.RecipientID.Int64] == "Cleo" || received[p.RecipientID.Int64] {
			t.Fatalf("ungültige Zuordnung für %s", p.Name)
		}
		received[p.RecipientID.Int64] = true
		// Die Übersicht des Oberwichtels darf fremde Zugangslinks nicht enthalten.
		if !p.IsOrganizer && strings.Contains(body, p.Token) {
			t.Fatalf("Zugangslink von %s erscheint in der Übersicht des Oberwichtels", p.Name)
		}
	}

	results := e.drain()
	if len(results) != 3 {
		t.Fatalf("%d Ergebnis-Mails, erwartet 3", len(results))
	}
	for _, m := range results {
		mustContain(t, m.Body, "Sie beschenken:")
	}

	// Teilnehmerseite zeigt das Ergebnis.
	var anna store.Participant
	for _, p := range parts {
		if p.Name == "Anna" {
			anna = p
		}
	}
	_, body = e.get(guest, links["anna@example.org"])
	mustContain(t, body, "Sie beschenken")
	mustContain(t, body, names[anna.RecipientID.Int64])

	// Wunschzettel nach der Auslosung ändern: Die schenkende Person wird informiert.
	_, body = e.post(guest, links["anna@example.org"], url.Values{"action": {"accept"}, "wishlist": {"Doch lieber Tee"}})
	mustContain(t, body, "Ihr Wichtel wird per E-Mail informiert")
	updates := e.drain()
	if len(updates) != 1 {
		t.Fatalf("%d Änderungs-Mails, erwartet 1", len(updates))
	}
	giver, _ := e.store.GiverOf(ctx, anna.ID)
	if updates[0].ToEmail != giver.Email {
		t.Fatalf("Änderungs-Mail an %s, erwartet %s", updates[0].ToEmail, giver.Email)
	}
	mustContain(t, updates[0].Body, "Doch lieber Tee")

	// Nach der Auslosung sind Änderungen gesperrt.
	_, body = e.post(organizer, "/aktionen/1/wichtel", url.Values{"name": {"Dora"}, "email": {"dora@example.org"}})
	mustContain(t, body, "Es können keine Wichtel mehr eingeladen werden")
	_, body = e.post(guest, links["cleo@example.org"], url.Values{"action": {"accept"}})
	mustContain(t, body, "Die Auslosung hat bereits stattgefunden")

	// Ein fremdes Konto sieht die Aktion nicht.
	stranger := e.client()
	e.post(stranger, "/start", startForm("fremd@example.org"))
	if status, _ := e.get(stranger, "/aktionen/1"); status != http.StatusNotFound {
		t.Fatalf("fremde Aktion: Status %d, erwartet 404", status)
	}
	if status, _ := e.post(stranger, "/aktionen/1/loeschen", nil); status != http.StatusNotFound {
		t.Fatalf("fremde Aktion löschen: Status %d, erwartet 404", status)
	}

	// Ohne Anmeldung führt der Weg zur Anmeldeseite.
	_, body = e.get(e.client(), "/aktionen/1")
	mustContain(t, body, "Bitte melden Sie sich an.")
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestSelfSignup(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	organizer := e.client()
	e.register(organizer, "olga@example.org")
	ev, err := e.store.EventByID(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	path := "/mitmachen/" + ev.SignupToken

	guest := e.client()
	_, body := e.get(guest, path)
	mustContain(t, body, "Weihnachten im Büro")
	_, body = e.post(guest, path, url.Values{"name": {"Dora"}, "email": {"dora@example.org"}})
	mustContain(t, body, "Wir haben eine E-Mail an dora@example.org gesendet")

	mails := e.drain()
	if len(mails) != 1 {
		t.Fatalf("%d Mails, erwartet 1", len(mails))
	}
	parts, _ := e.store.ParticipantsByEvent(ctx, 1)
	if len(parts) != 2 || parts[1].Status != store.StatusInvited {
		t.Fatalf("Selbstanmeldung muss als offene Einladung erfasst sein: %+v", parts)
	}

	// Wiederholte Anmeldung: gleiche Antwort, kein zweiter Eintrag, keine Mail-Flut.
	_, body = e.post(guest, path, url.Values{"name": {"Dora"}, "email": {"dora@example.org"}})
	mustContain(t, body, "Wir haben eine E-Mail an dora@example.org gesendet")
	if n, _ := e.store.CountParticipants(ctx, 1); n != 2 {
		t.Fatalf("%d Wichtel, erwartet 2", n)
	}
	if again := e.drain(); len(again) != 0 {
		t.Fatalf("%d zusätzliche Mails trotz Sperrfrist", len(again))
	}

	// Honeypot: gleiche Antwort, aber kein Eintrag.
	e.post(guest, path, url.Values{"name": {"Bot"}, "email": {"bot@example.org"}, "website": {"x"}})
	if n, _ := e.store.CountParticipants(ctx, 1); n != 2 {
		t.Fatal("Honeypot-Anmeldung wurde gespeichert")
	}

	// Erneuerter Link sperrt den alten.
	e.post(organizer, "/aktionen/1/link-erneuern", nil)
	if status, _ := e.get(guest, path); status != http.StatusNotFound {
		t.Fatalf("alter Anmeldelink: Status %d, erwartet 404", status)
	}
}

func TestLoginAndPasswordReset(t *testing.T) {
	e := newTestEnv(t)
	c := e.client()
	e.register(c, "olga@example.org")
	e.post(c, "/abmelden", nil)

	_, body := e.post(c, "/anmelden", url.Values{"email": {"olga@example.org"}, "password": {"falsch-falsch"}})
	mustContain(t, body, "nicht korrekt")
	_, body = e.post(c, "/anmelden", url.Values{"email": {"Olga@Example.org"}, "password": {"sehr-geheim-123"}})
	mustContain(t, body, "Meine Aktionen")

	// Zurücksetzen: unbekannte Adresse erzeugt keine Mail, bekannte genau eine.
	e.post(c, "/kennwort/vergessen", url.Values{"email": {"niemand@example.org"}})
	if n := len(e.drain()); n != 0 {
		t.Fatalf("%d Mails für unbekannte Adresse", n)
	}
	_, body = e.post(c, "/kennwort/vergessen", url.Values{"email": {"olga@example.org"}})
	mustContain(t, body, "Falls zu dieser Adresse ein Konto besteht")
	mails := e.drain()
	if len(mails) != 1 {
		t.Fatalf("%d Reset-Mails, erwartet 1", len(mails))
	}
	path := regexp.MustCompile(`/kennwort/neu/[A-Za-z0-9_-]+`).FindString(mails[0].Body)
	if path == "" {
		t.Fatal("kein Reset-Link in der Mail")
	}
	_, body = e.post(e.client(), path, url.Values{"password": {"neues-kennwort-456"}})
	mustContain(t, body, "Das Kennwort wurde geändert")

	// Der Link ist verbraucht, die alte Sitzung beendet, das alte Kennwort ungültig.
	if status, _ := e.get(e.client(), path); status != http.StatusNotFound {
		t.Fatalf("verbrauchter Reset-Link: Status %d", status)
	}
	_, body = e.get(c, "/aktionen")
	mustContain(t, body, "Bitte melden Sie sich an.")
	_, body = e.post(c, "/anmelden", url.Values{"email": {"olga@example.org"}, "password": {"sehr-geheim-123"}})
	mustContain(t, body, "nicht korrekt")
	_, body = e.post(c, "/anmelden", url.Values{"email": {"olga@example.org"}, "password": {"neues-kennwort-456"}})
	mustContain(t, body, "Meine Aktionen")

	// Konto löschen entfernt auch die Aktionen.
	e.post(c, "/konto/loeschen", url.Values{"current_password": {"neues-kennwort-456"}})
	if _, err := e.store.EventByID(context.Background(), 1); err == nil {
		t.Fatal("Aktion besteht nach Kontolöschung weiter")
	}
}

func TestCrossSitePostRejected(t *testing.T) {
	e := newTestEnv(t)
	req, _ := http.NewRequest(http.MethodPost, e.http.URL+"/anmelden", strings.NewReader("email=a&password=b"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Cross-Site-POST: Status %d, erwartet 403", resp.StatusCode)
	}
}

func TestShippingRequiresAddress(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	c := e.client()
	form := startForm("olga@example.org")
	form.Set("shipping", "1")
	e.post(c, "/start", form)
	parts, _ := e.store.ParticipantsByEvent(ctx, 1)
	self := "/w/" + parts[0].Token

	_, body := e.post(c, self, url.Values{"action": {"accept"}, "wishlist": {"Tee"}})
	mustContain(t, body, "Bitte geben Sie Ihre Postanschrift an")
	mustContain(t, body, "Tee") // Eingabe bleibt erhalten
	_, body = e.get(c, "/aktionen/1")
	mustContain(t, body, "Anschrift fehlt")
	_, body = e.post(c, self, url.Values{"action": {"accept"}, "address": {"Musterweg 1\n8000 Zürich"}})
	mustContain(t, body, "Ihre Zusage und Ihre Angaben wurden gespeichert")
}

func TestCleanupRetention(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	const day = 86400
	now := time.Now().Unix()
	uid, err := e.store.CreateUser(ctx, "olga@example.org", "Olga", "x", now)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(title, date string, created int64, drawnAgo int64) int64 {
		id, err := e.store.CreateEvent(ctx, &store.Event{UserID: uid, Title: title, OrganizerName: "Olga",
			Date: date, SignupToken: title, CreatedAt: created})
		if err != nil {
			t.Fatal(err)
		}
		if drawnAgo >= 0 {
			if err := e.store.MarkDrawn(ctx, id, now-drawnAgo); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	past := time.Now().AddDate(0, 0, -60).Format("2006-01-02")
	future := time.Now().AddDate(0, 0, 20).Format("2006-01-02")

	oldDrawn := mk("alt-ausgelost", past, now-90*day, 40*day)       // löschen
	drawnFuture := mk("ausgelost-datum-offen", future, now, 40*day) // behalten: Datum liegt noch vor uns
	recentDrawn := mk("frisch-ausgelost", past, now, 5*day)         // behalten
	stale := mk("inaktiv", future, now-130*day, -1)                 // löschen
	active := mk("aktiv", future, now-10*day, -1)                   // behalten

	n, err := e.store.Cleanup(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("%d Aktionen gelöscht, erwartet 2", n)
	}
	for id, keep := range map[int64]bool{oldDrawn: false, drawnFuture: true, recentDrawn: true, stale: false, active: true} {
		_, err := e.store.EventByID(ctx, id)
		if keep && err != nil {
			t.Errorf("Aktion %d wurde fälschlich gelöscht", id)
		}
		if !keep && err == nil {
			t.Errorf("Aktion %d wurde nicht gelöscht", id)
		}
	}
}
