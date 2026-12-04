package web

import (
	"fmt"

	"github.com/pblumer/wichtelmat/internal/store"
)

// count setzt eine Anzahl mit der passenden Wortform zusammen.
func count[N int | int64](n N, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// kindLabel benennt eine Nachrichtenart für die Betreiberoberfläche.
func kindLabel(kind string) string {
	switch kind {
	case store.MailInvitation:
		return "Einladung"
	case store.MailResult:
		return "Ergebnis"
	case store.MailUpdate:
		return "Geänderte Angaben"
	case store.MailStatus:
		return "Zu- oder Absage"
	case store.MailVerify:
		return "Adressbestätigung"
	case store.MailReset:
		return "Kennwort zurücksetzen"
	case store.MailAlert:
		return "Warnung"
	case store.MailDigest:
		return "Kurzbericht"
	case "":
		return "unbekannt"
	}
	return kind
}

// holdLabel benennt den Grund, aus dem eine Nachricht angehalten wurde.
func holdLabel(reason string) string {
	switch reason {
	case store.HoldQuotaUser:
		return "Tageskontingent des Kontos erreicht"
	case store.HoldQuotaTotal:
		return "Tageskontingent der Installation erreicht"
	}
	return reason
}
