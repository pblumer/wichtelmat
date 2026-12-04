// Package ops enthält, was den Betreiber informiert: Warnungen und den
// täglichen Kurzbericht.
package ops

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/pblumer/wichtelmat/internal/store"
)

// Notifier legt Warnungen an und benachrichtigt die Betreiberadressen.
type Notifier struct {
	AppName     string
	BaseURL     string
	AdminEmails []string
}

// ParseAdminEmails zerlegt eine kommagetrennte Liste in kleingeschriebene
// Adressen.
func ParseAdminEmails(list string) []string {
	var out []string
	for _, a := range strings.Split(list, ",") {
		if a = strings.ToLower(strings.TrimSpace(a)); a != "" {
			out = append(out, a)
		}
	}
	return out
}

// IsAdmin meldet, ob das Konto Betreiberrechte hat: Die Adresse steht in
// der Liste, ist bestätigt, und das Konto ist nicht gesperrt.
func (n *Notifier) IsAdmin(u *store.User) bool {
	if n == nil || u == nil || !u.Verified() || u.Blocked() {
		return false
	}
	for _, a := range n.AdminEmails {
		if a == u.Email {
			return true
		}
	}
	return false
}

func (n *Notifier) enqueue(ctx context.Context, st *store.Store, kind, subject, body string, now int64) error {
	for _, to := range n.AdminEmails {
		m := store.Mail{Kind: kind, ToName: n.AppName, ToEmail: to, Subject: subject, Body: body}
		if err := st.Enqueue(ctx, m, now); err != nil {
			return err
		}
	}
	return nil
}

// Raise legt eine Warnung an und sendet sie an die Betreiberadressen. Eine
// Warnung derselben Art zum selben Konto wird nicht wiederholt, solange sie
// offen ist oder jünger als 24 Stunden. st darf eine Transaktion sein.
// userID 0 steht für eine Warnung ohne Bezug zu einem Konto.
func (n *Notifier) Raise(ctx context.Context, st *store.Store, kind string, userID int64, message string, now int64) error {
	created, err := st.RaiseAlert(ctx, kind, userID, message, now)
	if err != nil || !created {
		return err
	}
	body := fmt.Sprintf("%s\n\nZur Betreiberübersicht:\n%s/admin\n\n-- \n%s\n%s\n", message, n.BaseURL, n.AppName, n.BaseURL)
	return n.enqueue(ctx, st, store.MailAlert, "["+n.AppName+"] Warnung: "+AlertTitle(kind), body, now)
}

// AlertTitle ist die Kurzbezeichnung einer Warnungsart.
func AlertTitle(kind string) string {
	switch kind {
	case store.AlertQuotaUser:
		return "Tageskontingent eines Kontos erreicht"
	case store.AlertQuotaTotal:
		return "Tageskontingent der Installation erreicht"
	case store.AlertAbuseReport:
		return "Missbrauchsmeldung"
	case store.AlertSignupBurst:
		return "Viele Registrierungen"
	case store.AlertMailFailed:
		return "E-Mail nicht zustellbar"
	case store.AlertSMTPErrors:
		return "Mailversand gestört"
	}
	return kind
}

// digestHour ist die Stunde, ab der der Kurzbericht des Vortags versendet wird.
const digestHour = 7

// Digest sendet einmal pro Tag einen Kurzbericht über den Vortag, sofern es
// etwas zu berichten gibt. Der Bericht nennt Mengen, keine Adressen.
func (n *Notifier) Digest(ctx context.Context, st *store.Store, now time.Time) error {
	if len(n.AdminEmails) == 0 || now.Hour() < digestHour {
		return nil
	}
	today := store.Day(now)
	return st.InTx(ctx, func(tx *store.Store) error {
		last, err := tx.Setting(ctx, store.SettingDigestDay)
		if err != nil || last == today {
			return err
		}
		if err := tx.SetSetting(ctx, store.SettingDigestDay, today); err != nil {
			return err
		}
		days, err := tx.DailyStats(ctx, now, 2)
		if err != nil {
			return err
		}
		stats, err := tx.Stats(ctx, now)
		if err != nil {
			return err
		}
		y := days[1]
		if y.Registrations == 0 && y.Events == 0 && stats.AlertsOpen == 0 && stats.MailsHeld == 0 && stats.MailsFailed == 0 {
			return nil
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Kurzbericht für den %s\n\n", fmtDay(y.Day))
		fmt.Fprintf(&b, "Neue Konten:               %d\n", y.Registrations)
		fmt.Fprintf(&b, "Neue Aktionen:             %d\n", y.Events)
		fmt.Fprintf(&b, "Versendete Mails:          %d\n", y.Mails)
		b.WriteString("\nAktueller Stand\n\n")
		fmt.Fprintf(&b, "Konten gesamt:             %d (bestätigt: %d)\n", stats.Users, stats.UsersVerified)
		fmt.Fprintf(&b, "Aktionen gesamt:           %d\n", stats.Events)
		fmt.Fprintf(&b, "Offene Warnungen:          %d\n", stats.AlertsOpen)
		fmt.Fprintf(&b, "Angehaltene Mails:         %d\n", stats.MailsHeld)
		fmt.Fprintf(&b, "Nicht zustellbare Mails:   %d\n", stats.MailsFailed)
		fmt.Fprintf(&b, "\nZur Betreiberübersicht:\n%s/admin\n\n-- \n%s\n%s\n", n.BaseURL, n.AppName, n.BaseURL)
		return n.enqueue(ctx, tx, store.MailDigest, "["+n.AppName+"] Kurzbericht "+fmtDay(y.Day), b.String(), now.Unix())
	})
}

func fmtDay(iso string) string {
	t, err := time.Parse("2006-01-02", iso)
	if err != nil {
		return iso
	}
	return t.Format("02.01.2006")
}
