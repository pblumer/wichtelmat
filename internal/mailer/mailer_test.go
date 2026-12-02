package mailer

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"strings"
	"testing"
	"time"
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
