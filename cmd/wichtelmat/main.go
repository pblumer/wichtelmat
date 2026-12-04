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
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // Zeitzonen auch in minimalen Container-Images

	"github.com/pblumer/wichtelmat/internal/mailer"
	"github.com/pblumer/wichtelmat/internal/ops"
	"github.com/pblumer/wichtelmat/internal/store"
	"github.com/pblumer/wichtelmat/internal/web"
)

func env(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// envInt liest eine nicht negative Ganzzahl. 0 schaltet die jeweilige
// Grenze ab.
func envInt(key string, fallback int) (int, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s %q ist keine nicht negative Ganzzahl", key, v)
	}
	return n, nil
}

// version liefert den Stand des Programms aus den Build-Informationen.
func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	rev, modified := "", false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	if rev == "" {
		return info.GoVersion
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if modified {
		rev += " (geändert)"
	}
	return rev + ", " + info.GoVersion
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

	quotaUser, err := envInt("MAIL_QUOTA_USER_DAY", 150)
	if err != nil {
		return err
	}
	quotaTotal, err := envInt("MAIL_QUOTA_TOTAL_DAY", 500)
	if err != nil {
		return err
	}
	alertSignups, err := envInt("ALERT_SIGNUPS_PER_HOUR", 20)
	if err != nil {
		return err
	}
	admins := ops.ParseAdminEmails(os.Getenv("ADMIN_EMAILS"))
	for _, a := range admins {
		if addr, err := mail.ParseAddress(a); err != nil || addr.Address != a {
			return fmt.Errorf("ADMIN_EMAILS enthält keine gültige Adresse: %q", a)
		}
	}
	if len(admins) == 0 {
		log.Warn("ADMIN_EMAILS ist nicht gesetzt: Es gibt keine Betreiberoberfläche, und Warnungen werden nicht per E-Mail versendet.")
	}
	notifier := &ops.Notifier{AppName: appName, BaseURL: baseURL, AdminEmails: admins}

	st, err := store.Open(dbPath)
	if err != nil {
		return fmt.Errorf("Datenbank öffnen: %w", err)
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	worker := &mailer.Worker{
		Store: st, Sender: sender, Log: log, Wake: make(chan struct{}, 1),
		Policy: mailer.Policy{QuotaUser: quotaUser, QuotaTotal: quotaTotal}, Alerts: notifier,
	}
	go worker.Run(ctx)
	go janitor(ctx, st, notifier, worker.Notify, log)

	srv, err := web.New(web.Config{
		AppName:     appName,
		BaseURL:     baseURL,
		ImprintFile: env("IMPRINT_FILE", ""),
		TrustProxy:  env("TRUST_PROXY", "") == "true",

		AdminEmails:         admins,
		AlertSignupsPerHour: alertSignups,
		QuotaUser:           quotaUser,
		QuotaTotal:          quotaTotal,
		Version:             version(),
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
	log.Info("Server gestartet", "adresse", httpServer.Addr, "base_url", baseURL, "datenbank", dbPath,
		"betreiber", len(admins), "kontingent_konto", quotaUser, "kontingent_gesamt", quotaTotal)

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

// janitor setzt stündlich die Löschfristen durch und versendet den
// täglichen Kurzbericht an den Betreiber.
func janitor(ctx context.Context, st *store.Store, notifier *ops.Notifier, wake func(), log *slog.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		n, err := st.Cleanup(ctx, time.Now().Unix())
		if err != nil && ctx.Err() == nil {
			log.Error("Löschlauf", "err", err)
		} else if n > 0 {
			log.Info("Löschlauf", "geloeschte_aktionen", n)
		}
		if err := notifier.Digest(ctx, st, time.Now()); err != nil && ctx.Err() == nil {
			log.Error("Kurzbericht", "err", err)
		} else {
			wake()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
