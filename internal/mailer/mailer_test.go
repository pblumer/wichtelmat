package mailer

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pblumer/wichtelmat/internal/ops"
	"github.com/pblumer/wichtelmat/internal/store"
)

func TestBuild(t *testing.T) {
	from := mail.Address{Name: "Wichtelmat", Address: "wichtel@example.org"}
	body := "Hallo Zoë!\n\nSie beschenken: Jürg\n" + strings.Repeat("sehr lange Zeile ", 20) + "\n"
	raw := Build(from, Message{
		// Zeilenumbrüche dürfen keine zusätzlichen Kopfzeilen erzeugen.
		ToName:  "Zoë\r\nBcc: boese@example.org",
		ToEmail: "zoe@example.org",
		Subject: "Auslosung «Büro»\r\nX-Injected: 1",
		Body:    body,
	}, time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC))

	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if msg.Header.Get("Bcc") != "" || msg.Header.Get("X-Injected") != "" {
		t.Fatal("Kopfzeilen wurden eingeschleust")
	}
	to, err := mail.ParseAddress(msg.Header.Get("To"))
	if err != nil || to.Address != "zoe@example.org" {
		t.Fatalf("Empfänger falsch: %v %v", to, err)
	}
	subject, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	if err != nil || !strings.HasPrefix(subject, "Auslosung «Büro»") {
		t.Fatalf("Betreff falsch: %q %v", subject, err)
	}
	decoded, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.ReplaceAll(string(decoded), "\r\n", "\n"); got != body {
		t.Fatalf("Text verändert:\n%q\n%q", got, body)
	}
	for _, line := range strings.Split(string(raw), "\r\n") {
		if len(line) > 998 {
			t.Fatal("Zeile überschreitet die SMTP-Grenze")
		}
	}
}

// fakeSMTP ist ein minimaler SMTP-Server für genau eine Verbindung.
func fakeSMTP(t *testing.T) (host string, port int, received chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	received = make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		say := func(s string) { conn.Write([]byte(s + "\r\n")) }
		say("220 test ESMTP")
		var data strings.Builder
		inData := false
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			if inData {
				if line == ".\r\n" {
					inData = false
					received <- data.String()
					say("250 OK")
					continue
				}
				data.WriteString(line)
				continue
			}
			switch cmd := strings.ToUpper(line); {
			case strings.HasPrefix(cmd, "EHLO"):
				say("250 test")
			case strings.HasPrefix(cmd, "MAIL FROM:<WICHTEL@EXAMPLE.ORG>"), strings.HasPrefix(cmd, "RCPT TO:<ZOE@EXAMPLE.ORG>"):
				say("250 OK")
			case strings.HasPrefix(cmd, "DATA"):
				inData = true
				say("354 Go ahead")
			case strings.HasPrefix(cmd, "QUIT"):
				say("221 Bye")
				return
			default:
				say("500 unerwartet: " + strings.TrimSpace(line))
			}
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", addr.Port, received
}

func TestSMTPSender(t *testing.T) {
	host, port, received := fakeSMTP(t)
	s := &SMTPSender{Host: host, Port: port, TLSMode: "none",
		From: mail.Address{Name: "Wichtelmat", Address: "wichtel@example.org"}}
	err := s.Send(context.Background(), Message{ToName: "Zoë", ToEmail: "zoe@example.org", Subject: "Test", Body: "Hallo Zoë"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case raw := <-received:
		if !strings.Contains(raw, "Subject: Test") || !strings.Contains(raw, "Hallo Zo=C3=AB") {
			t.Fatalf("unerwartete Nachricht:\n%s", raw)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("keine Nachricht empfangen")
	}
}

func TestSMTPSenderRequiresStartTLS(t *testing.T) {
	host, port, _ := fakeSMTP(t)
	s := &SMTPSender{Host: host, Port: port, TLSMode: "starttls",
		From: mail.Address{Address: "wichtel@example.org"}}
	err := s.Send(context.Background(), Message{ToEmail: "zoe@example.org", Subject: "Test", Body: "x"})
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("Versand ohne STARTTLS muss scheitern, erhalten: %v", err)
	}
}

type fakeSender struct {
	fail bool
	sent []Message
}

func (f *fakeSender) Send(_ context.Context, m Message) error {
	if f.fail {
		return errors.New("550 <anna@example.org> abgelehnt")
	}
	f.sent = append(f.sent, m)
	return nil
}

func newWorker(t *testing.T, policy Policy) (*Worker, *fakeSender, *store.Store, int64) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Now().Unix()
	uid, err := st.CreateUser(ctx, "olga@example.org", "Olga", "x", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkEmailVerified(ctx, uid, "olga@example.org", now); err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{}
	w := &Worker{
		Store: st, Sender: sender, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Wake: make(chan struct{}, 1), Policy: policy,
		Alerts: &ops.Notifier{AppName: "Test", BaseURL: "http://wichtel.test", AdminEmails: []string{"chef@example.org"}},
	}
	return w, sender, st, uid
}

func enqueue(t *testing.T, st *store.Store, uid int64, kind, to string) {
	t.Helper()
	m := store.Mail{UserID: sql.NullInt64{Int64: uid, Valid: uid > 0}, Kind: kind, ToEmail: to, Subject: kind, Body: "x"}
	if err := st.Enqueue(context.Background(), m, time.Now().Unix()-1); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerTotalQuota(t *testing.T) {
	ctx := context.Background()
	w, sender, st, uid := newWorker(t, Policy{QuotaTotal: 2})
	for _, to := range []string{"a@example.org", "b@example.org", "c@example.org"} {
		enqueue(t, st, uid, store.MailInvitation, to)
	}
	// Betriebsnachrichten zählen nicht zum Kontingent und werden nie angehalten.
	enqueue(t, st, uid, store.MailReset, "olga@example.org")
	w.Flush(ctx)

	var invitations, resets, alerts int
	for _, m := range sender.sent {
		switch {
		case m.Subject == store.MailInvitation:
			invitations++
		case m.Subject == store.MailReset:
			resets++
		case m.ToEmail == "chef@example.org":
			alerts++
		}
	}
	if invitations != 2 || resets != 1 || alerts != 1 {
		t.Fatalf("%d Einladungen, %d Kennwort-Mails, %d Warnungen; erwartet 2, 1, 1", invitations, resets, alerts)
	}
	groups, _ := st.HeldGroups(ctx)
	if len(groups) != 1 || groups[0].N != 1 || groups[0].Reason != store.HoldQuotaTotal {
		t.Fatalf("erwartet eine angehaltene Nachricht wegen des Gesamtkontingents: %+v", groups)
	}

	// Freigegebene Nachrichten unterliegen dem Kontingent nicht mehr.
	if _, err := st.ReleaseHeld(ctx, 0); err != nil {
		t.Fatal(err)
	}
	sender.sent = nil
	w.Flush(ctx)
	if len(sender.sent) != 1 || sender.sent[0].Subject != store.MailInvitation {
		t.Fatalf("freigegebene Nachricht nicht versendet: %+v", sender.sent)
	}
	if n, _ := st.MailCount(ctx, store.Day(time.Now()), 0); n != 3 {
		t.Fatalf("%d Nachrichten gezählt, erwartet 3", n)
	}
}

func TestWorkerWarnsOnRepeatedErrors(t *testing.T) {
	ctx := context.Background()
	w, sender, st, uid := newWorker(t, Policy{})
	sender.fail = true
	for i := 0; i < smtpErrorStreak; i++ {
		enqueue(t, st, uid, store.MailInvitation, "anna@example.org")
	}
	w.Flush(ctx)
	alerts, _ := st.Alerts(ctx, true, 10)
	if len(alerts) != 1 || alerts[0].Kind != store.AlertSMTPErrors {
		t.Fatalf("erwartet genau eine Warnung zum gestörten Versand: %+v", alerts)
	}
	// Die Warnmail läuft über denselben Mailserver: Sie erreicht den
	// Betreiber erst, wenn der Versand wieder funktioniert.
	sender.fail = false
	w.Now = func() time.Time { return time.Now().Add(24 * time.Hour) }
	w.Flush(ctx)
	warned := 0
	for _, m := range sender.sent {
		if m.ToEmail == "chef@example.org" {
			warned++
		}
	}
	if warned != 1 {
		t.Fatalf("%d Warnmails nach Ende der Störung, erwartet 1: %+v", warned, sender.sent)
	}
}
