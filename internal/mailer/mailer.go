// Package mailer baut und versendet E-Mails und arbeitet den Postausgang ab.
package mailer

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pblumer/wichtelmat/internal/ops"
	"github.com/pblumer/wichtelmat/internal/store"
)

// Message ist eine reine Textnachricht an eine Person.
type Message struct {
	ToName  string
	ToEmail string
	Subject string
	Body    string
}

// Sender stellt eine Nachricht zu.
type Sender interface {
	Send(ctx context.Context, m Message) error
}

// Build erzeugt die Nachricht im Internet-Format (RFC 5322). Kopfzeilen
// werden kodiert; Zeilenumbrüche in einzeiligen Werten werden entfernt.
func Build(from mail.Address, m Message, now time.Time) []byte {
	oneLine := strings.NewReplacer("\r", " ", "\n", " ")
	to := mail.Address{Name: oneLine.Replace(m.ToName), Address: m.ToEmail}

	domain := "localhost"
	if i := strings.LastIndexByte(from.Address, '@'); i >= 0 {
		domain = from.Address[i+1:]
	}
	var id [16]byte
	rand.Read(id[:])

	var b bytes.Buffer
	fmt.Fprintf(&b, "From: %s\r\n", from.String())
	fmt.Fprintf(&b, "To: %s\r\n", to.String())
	fmt.Fprintf(&b, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", oneLine.Replace(m.Subject)))
	fmt.Fprintf(&b, "Date: %s\r\n", now.Format(time.RFC1123Z))
	fmt.Fprintf(&b, "Message-ID: <%s@%s>\r\n", hex.EncodeToString(id[:]), domain)
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	b.WriteString("Content-Transfer-Encoding: quoted-printable\r\n")
	b.WriteString("Auto-Submitted: auto-generated\r\n")
	b.WriteString("\r\n")

	body := strings.ReplaceAll(strings.ReplaceAll(m.Body, "\r\n", "\n"), "\n", "\r\n")
	qp := quotedprintable.NewWriter(&b)
	io.WriteString(qp, body)
	qp.Close()
	return b.Bytes()
}

// LogSender schreibt Nachrichten in ein Protokoll, statt sie zu versenden.
// Er ist für die lokale Entwicklung gedacht: Die Ausgabe enthält persönliche
// Links und Auslosungsergebnisse.
type LogSender struct {
	mu sync.Mutex
	W  io.Writer
}

func (l *LogSender) Send(_ context.Context, m Message) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, err := fmt.Fprintf(l.W, "----- MAIL (nicht versendet) -----\nAn: %s <%s>\nBetreff: %s\n\n%s\n----- ENDE MAIL -----\n",
		m.ToName, m.ToEmail, m.Subject, m.Body)
	return err
}

// SMTPSender versendet über einen SMTP-Server.
type SMTPSender struct {
	Host     string
	Port     int
	Username string
	Password string
	From     mail.Address
	// TLSMode: "starttls" (Standard, Port 587), "tls" (implizit, Port 465)
	// oder "none" (unverschlüsselt, nur für lokale Relays).
	TLSMode string
}

func (s *SMTPSender) Send(ctx context.Context, m Message) error {
	addr := net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
	tlsCfg := &tls.Config{ServerName: s.Host, MinVersion: tls.VersionTLS12}
	dialer := &net.Dialer{Timeout: 15 * time.Second}

	var conn net.Conn
	var err error
	if s.TLSMode == "tls" {
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: tlsCfg}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("Verbindung zu %s: %w", addr, err)
	}
	conn.SetDeadline(time.Now().Add(60 * time.Second))

	c, err := smtp.NewClient(conn, s.Host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("SMTP-Begrüssung: %w", err)
	}
	defer c.Close()

	if s.TLSMode == "starttls" {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("Server bietet kein STARTTLS an")
		}
		if err := c.StartTLS(tlsCfg); err != nil {
			return fmt.Errorf("STARTTLS: %w", err)
		}
	}
	if s.Username != "" {
		if err := c.Auth(smtp.PlainAuth("", s.Username, s.Password, s.Host)); err != nil {
			return fmt.Errorf("Anmeldung: %w", err)
		}
	}
	if err := c.Mail(s.From.Address); err != nil {
		return fmt.Errorf("MAIL FROM: %w", err)
	}
	if err := c.Rcpt(m.ToEmail); err != nil {
		return fmt.Errorf("RCPT TO: %w", err)
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("DATA: %w", err)
	}
	if _, err := w.Write(Build(s.From, m, time.Now())); err != nil {
		return fmt.Errorf("Nachricht senden: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("Nachricht abschliessen: %w", err)
	}
	return c.Quit()
}

// backoff ist die Wartezeit nach dem n-ten Fehlversuch. Nach dem letzten
// Eintrag gilt die Nachricht als nicht zustellbar (insgesamt rund ein Tag).
var backoff = []time.Duration{
	time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour,
	3 * time.Hour, 6 * time.Hour, 12 * time.Hour,
}

// Policy sind die Versandregeln für Nachrichten, die Konten an Dritte
// auslösen. 0 bedeutet: keine Grenze.
type Policy struct {
	QuotaUser  int // Nachrichten je Konto und Kalendertag
	QuotaTotal int // Nachrichten insgesamt je Kalendertag
}

// smtpErrorStreak ist die Zahl aufeinanderfolgender Fehlversuche, ab der
// der Betreiber gewarnt wird.
const smtpErrorStreak = 5

// Worker versendet die Nachrichten aus dem Postausgang.
type Worker struct {
	Store  *store.Store
	Sender Sender
	Log    *slog.Logger
	// Wake stösst den Versand sofort an; ohne Signal wird periodisch geprüft.
	Wake   chan struct{}
	Policy Policy
	// Alerts benachrichtigt den Betreiber; nil schaltet Warnungen ab.
	Alerts *ops.Notifier
	// Now liefert die aktuelle Zeit; nil steht für time.Now.
	Now func() time.Time

	errStreak int
}

func (w *Worker) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

// Notify weckt den Worker, ohne zu blockieren.
func (w *Worker) Notify() {
	select {
	case w.Wake <- struct{}{}:
	default:
	}
}

// Run läuft bis zum Abbruch des Kontexts.
func (w *Worker) Run(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		w.Flush(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-w.Wake:
		}
	}
}

// Flush versendet alle fälligen Nachrichten einmal.
func (w *Worker) Flush(ctx context.Context) {
	for ctx.Err() == nil {
		paused, err := w.Store.Flag(ctx, store.SettingMailPaused)
		if err != nil {
			w.Log.Error("Einstellung lesen", "err", err)
			return
		}
		mails, err := w.Store.DueMails(ctx, w.now().Unix(), 20, paused)
		if err != nil {
			w.Log.Error("Postausgang lesen", "err", err)
			return
		}
		if len(mails) == 0 {
			return
		}
		for _, m := range mails {
			if ctx.Err() != nil {
				return
			}
			if !w.deliver(ctx, m) {
				// Der Stand liess sich nicht speichern. Abbruch bis zum
				// nächsten Lauf, sonst würde dieselbe Mail in einer
				// Schleife erneut versendet.
				return
			}
		}
	}
}

func (w *Worker) raise(ctx context.Context, kind string, userID int64, msg string) {
	if w.Alerts == nil {
		return
	}
	if err := w.Alerts.Raise(ctx, w.Store, kind, userID, msg, w.now().Unix()); err != nil {
		w.Log.Error("Warnung anlegen", "art", kind, "err", err)
	}
}

// screen wendet Sperrliste und Kontingente an. send meldet, ob die
// Nachricht versendet werden darf; ok ist false, wenn sich der Stand nicht
// speichern liess.
func (w *Worker) screen(ctx context.Context, m store.Mail, day string) (send, ok bool) {
	if store.SystemMail(m.Kind) {
		return true, true
	}
	fail := func(what string, err error) (bool, bool) {
		w.Log.Error(what, "id", m.ID, "err", err)
		return false, false
	}
	if m.Kind == store.MailInvitation {
		blocked, err := w.Store.IsSuppressed(ctx, m.ToEmail)
		if err != nil {
			return fail("Sperrliste lesen", err)
		}
		if blocked {
			if err := w.Store.MailDrop(ctx, m.ID); err != nil {
				return fail("Mail verwerfen", err)
			}
			return false, true
		}
	}
	if m.Exempt {
		return true, true
	}
	hold := func(reason, alert string, userID int64, msg string) (bool, bool) {
		if err := w.Store.MailHold(ctx, m.ID, reason); err != nil {
			return fail("Mail anhalten", err)
		}
		w.raise(ctx, alert, userID, msg)
		return false, true
	}
	if w.Policy.QuotaUser > 0 && m.UserID.Valid {
		n, err := w.Store.MailCount(ctx, day, m.UserID.Int64)
		if err != nil {
			return fail("Versandzähler lesen", err)
		}
		if n >= w.Policy.QuotaUser {
			who := fmt.Sprintf("Konto %d", m.UserID.Int64)
			if u, err := w.Store.UserByID(ctx, m.UserID.Int64); err == nil {
				who = "Das Konto " + u.Email
			}
			return hold(store.HoldQuotaUser, store.AlertQuotaUser, m.UserID.Int64, fmt.Sprintf(
				"%s hat das Tageskontingent von %d Nachrichten erreicht. Weitere Nachrichten dieses Kontos werden angehalten, bis sie freigegeben oder verworfen werden.",
				who, w.Policy.QuotaUser))
		}
	}
	if w.Policy.QuotaTotal > 0 {
		n, err := w.Store.MailCount(ctx, day, 0)
		if err != nil {
			return fail("Versandzähler lesen", err)
		}
		if n >= w.Policy.QuotaTotal {
			return hold(store.HoldQuotaTotal, store.AlertQuotaTotal, 0, fmt.Sprintf(
				"Das Tageskontingent der Installation von %d Nachrichten ist erreicht. Weitere Nachrichten aller Konten werden angehalten, bis sie freigegeben oder verworfen werden.",
				w.Policy.QuotaTotal))
		}
	}
	return true, true
}

// deliver versendet eine Nachricht und vermerkt das Ergebnis. Die Rückgabe
// false bedeutet, dass der Vermerk in der Datenbank gescheitert ist.
func (w *Worker) deliver(ctx context.Context, m store.Mail) bool {
	day := store.Day(w.now())
	send, ok := w.screen(ctx, m, day)
	if !send {
		return ok
	}
	err := w.Sender.Send(ctx, Message{ToName: m.ToName, ToEmail: m.ToEmail, Subject: m.Subject, Body: m.Body})
	if err == nil {
		w.errStreak = 0
		if err := w.Store.MailSent(ctx, m, day); err != nil {
			w.Log.Error("Mail als versendet markieren", "id", m.ID, "err", err)
			return false
		}
		return true
	}
	if ctx.Err() != nil {
		return false // Abbruch beim Herunterfahren zählt nicht als Fehlversuch.
	}
	failed := m.Attempts >= len(backoff)
	next := w.now()
	if !failed {
		next = next.Add(backoff[m.Attempts])
	}
	// Die Empfängeradresse wird bewusst nicht protokolliert.
	w.Log.Warn("Mailversand fehlgeschlagen", "id", m.ID, "versuch", m.Attempts+1, "endgültig", failed,
		"err", store.RedactAddresses(err.Error()))
	if err := w.Store.MailRetry(ctx, m.ID, next.Unix(), failed, err.Error()); err != nil {
		w.Log.Error("Fehlversuch vermerken", "id", m.ID, "err", err)
		return false
	}
	w.errStreak++
	if failed {
		w.raise(ctx, store.AlertMailFailed, 0,
			"Mindestens eine Nachricht konnte nach wiederholten Versuchen nicht zugestellt werden. Die Fehlermeldungen stehen unter «Versand».")
	}
	if w.errStreak == smtpErrorStreak {
		w.raise(ctx, store.AlertSMTPErrors, 0, fmt.Sprintf(
			"%d Zustellversuche in Folge sind gescheitert. Möglicherweise ist der Mailserver nicht erreichbar oder lehnt die Anmeldung ab.",
			smtpErrorStreak))
	}
	return true
}
