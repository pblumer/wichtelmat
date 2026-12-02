package web

import (
	"net/http"
	"net/mail"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Obergrenzen für Eingaben.
const (
	maxNameLen       = 80
	maxTitleLen      = 100
	maxBudgetLen     = 40
	maxEmailLen      = 254
	maxInvitationLen = 3000
	maxWishlistLen   = 3000
	maxAddressLen    = 500
	minPasswordLen   = 10
	maxPasswordBytes = 72 // technische Grenze von bcrypt
	maxParticipants  = 100
	maxEventsPerUser = 25
)

// cleanLine normalisiert einzeilige Eingaben: Steuerzeichen (inklusive
// Zeilenumbrüche) werden zu Leerzeichen, Ränder werden entfernt. Das
// verhindert unter anderem das Einschleusen von Mail-Kopfzeilen.
func cleanLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

// cleanText normalisiert mehrzeilige Eingaben: einheitliche Zeilenumbrüche,
// keine sonstigen Steuerzeichen.
func cleanText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	return strings.TrimSpace(s)
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

// normalizeEmail prüft die Form der Adresse und liefert sie kleingeschrieben.
// Ob die Adresse existiert, zeigt erst die Zustellung.
func normalizeEmail(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || len(s) > maxEmailLen || strings.ContainsAny(s, " \t\r\n<>,;\"") {
		return "", false
	}
	addr, err := mail.ParseAddress(s)
	if err != nil || addr.Address != s {
		return "", false
	}
	at := strings.LastIndexByte(s, '@')
	domain := s[at+1:]
	if at < 1 || !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return "", false
	}
	return s, true
}

func validatePassword(pw string) string {
	switch {
	case runeLen(pw) < minPasswordLen:
		return "Das Kennwort muss mindestens 10 Zeichen lang sein."
	case len(pw) > maxPasswordBytes:
		return "Das Kennwort ist zu lang (maximal 72 Bytes)."
	}
	return ""
}

func validateName(name string) string {
	switch {
	case name == "":
		return "Bitte geben Sie einen Namen an."
	case runeLen(name) > maxNameLen:
		return "Der Name ist zu lang."
	}
	return ""
}

// eventForm sind die Rahmendaten einer Aktion.
type eventForm struct {
	Title         string
	OrganizerName string
	Budget        string
	Date          string
	Invitation    string
	Wishlist      bool
	Shipping      bool
	Notify        bool
}

// parseEventForm liest und prüft die Rahmendaten. minDate ist das früheste
// zulässige Aktionsdatum (JJJJ-MM-TT) oder leer.
func parseEventForm(r *http.Request, minDate string) (eventForm, map[string]string) {
	f := eventForm{
		Title:         cleanLine(r.PostFormValue("title")),
		OrganizerName: cleanLine(r.PostFormValue("organizer_name")),
		Budget:        cleanLine(r.PostFormValue("budget")),
		Date:          strings.TrimSpace(r.PostFormValue("date")),
		Invitation:    cleanText(r.PostFormValue("invitation")),
		Wishlist:      r.PostFormValue("wishlist") == "1",
		Shipping:      r.PostFormValue("shipping") == "1",
		Notify:        r.PostFormValue("notify") == "1",
	}
	errs := map[string]string{}
	switch {
	case f.Title == "":
		errs["title"] = "Bitte geben Sie einen Titel an."
	case runeLen(f.Title) > maxTitleLen:
		errs["title"] = "Der Titel ist zu lang."
	}
	if msg := validateName(f.OrganizerName); msg != "" {
		errs["organizer_name"] = msg
	}
	if runeLen(f.Budget) > maxBudgetLen {
		errs["budget"] = "Die Angabe ist zu lang."
	}
	if _, err := time.Parse("2006-01-02", f.Date); err != nil {
		errs["date"] = "Bitte geben Sie ein gültiges Datum an."
	} else if minDate != "" && f.Date < minDate {
		errs["date"] = "Das Datum darf nicht in der Vergangenheit liegen."
	}
	if runeLen(f.Invitation) > maxInvitationLen {
		errs["invitation"] = "Der Einladungstext ist zu lang."
	}
	return f, errs
}
