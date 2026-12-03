// Wichtelmat organisiert Wichtel-Aktionen: einladen, auslosen, benachrichtigen.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // Zeitzonen auch in minimalen Container-Images

	"github.com/pblumer/wichtelmat/internal/mailer"
	"github.com/pblumer/wichtelmat/internal/store"
	"github.com/pblumer/wichtelmat/internal/web"
)

func env(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("Abbruch", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	appName := env("APP_NAME", "Wichtelmat")
	baseURL := strings.TrimRight(env("BASE_URL", "http://localhost:8080"), "/")
	if u, err := url.Parse(baseURL); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("BASE_URL %q ist keine gültige http(s)-Adresse", baseURL)
	}
	dbPath := env("DB_PATH", "data/wichtelmat.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return fmt.Errorf("Datenverzeichnis anlegen: %w", err)
	}

	sender, err := newSender(appName, log)
	if err != nil {
		return err
	}

	st, err := store.Open(dbPath)
	if err != nil {
		return fmt.Errorf("Datenbank öffnen: %w", err)
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	worker := &mailer.Worker{Store: st, Sender: sender, Log: log, Wake: make(chan struct{}, 1)}
	go worker.Run(ctx)
	go janitor(ctx, st, log)

	srv, err := web.New(web.Config{
		AppName:     appName,
		BaseURL:     baseURL,
		ImprintFile: env("IMPRINT_FILE", ""),
		TrustProxy:  env("TRUST_PROXY", "") == "true",
	}, st, worker.Notify, log)
	if err != nil {
		return err
	}

	httpServer := &http.Server{
		Addr:              env("LISTEN_ADDR", ":8080"),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- httpServer.ListenAndServe() }()
	log.Info("Server gestartet", "adresse", httpServer.Addr, "base_url", baseURL, "datenbank", dbPath)

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	log.Info("Server wird beendet")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// newSender wählt den Mailversand anhand der Umgebung. Ohne SMTP_HOST werden
// Nachrichten nur protokolliert.
func newSender(appName string, log *slog.Logger) (mailer.Sender, error) {
	host := env("SMTP_HOST", "")
	if host == "" {
		log.Warn("SMTP_HOST ist nicht gesetzt: E-Mails werden nicht versendet, sondern samt Zugangslinks und Ergebnissen ins Protokoll geschrieben. Nur für die Entwicklung geeignet.")
		return &mailer.LogSender{W: os.Stdout}, nil
	}
	from := env("SMTP_FROM", "")
	addr, err := mail.ParseAddress(from)
	if err != nil {
		return nil, fmt.Errorf("SMTP_FROM %q ist keine gültige Absenderadresse", from)
	}
	if addr.Name == "" {
		addr.Name = appName
	}
	mode := env("SMTP_TLS", "starttls")
	defaultPort := "587"
	switch mode {
	case "starttls":
	case "tls":
		defaultPort = "465"
	case "none":
		defaultPort = "25"
	default:
		return nil, fmt.Errorf("SMTP_TLS %q ist ungültig (starttls, tls oder none)", mode)
	}
	port, err := strconv.Atoi(env("SMTP_PORT", defaultPort))
	if err != nil {
		return nil, fmt.Errorf("SMTP_PORT ist keine Zahl")
	}
	log.Info("Mailversand über SMTP", "host", host, "port", port, "tls", mode, "absender", addr.Address)
	return &mailer.SMTPSender{
		Host: host, Port: port, Username: env("SMTP_USERNAME", ""), Password: os.Getenv("SMTP_PASSWORD"),
		From: *addr, TLSMode: mode,
	}, nil
}

// janitor setzt stündlich die Löschfristen durch.
func janitor(ctx context.Context, st *store.Store, log *slog.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		n, err := st.Cleanup(ctx, time.Now().Unix())
		if err != nil && ctx.Err() == nil {
			log.Error("Löschlauf", "err", err)
		} else if n > 0 {
			log.Info("Löschlauf", "geloeschte_aktionen", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
