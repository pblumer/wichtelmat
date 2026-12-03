package web

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/pblumer/wichtelmat/internal/store"
)

func (s *Server) participantURL(p *store.Participant) string {
	return s.cfg.BaseURL + "/w/" + p.Token
}

func (s *Server) signupURL(e *store.Event) string {
	return s.cfg.BaseURL + "/mitmachen/" + e.SignupToken
}

func (s *Server) footer(b *strings.Builder) {
	fmt.Fprintf(b, "\n-- \n%s\n%s\n", s.cfg.AppName, s.cfg.BaseURL)
}

func eventFacts(b *strings.Builder, e *store.Event) {
	fmt.Fprintf(b, "Aktion: %s\n", e.Title)
	fmt.Fprintf(b, "Organisiert von: %s\n", e.OrganizerName)
	fmt.Fprintf(b, "Datum: %s\n", fmtDate(e.Date))
	if e.Budget != "" {
		fmt.Fprintf(b, "Maximaler Geschenkwert: %s\n", e.Budget)
	}
}

func toParticipant(p *store.Participant, subject, body string) store.Mail {
	return store.Mail{
		ParticipantID: sql.NullInt64{Int64: p.ID, Valid: true},
		ToName:        p.Name, ToEmail: p.Email, Subject: subject, Body: body,
	}
}

// invitationMail lädt einen Wichtel ein und enthält den persönlichen Link.
func (s *Server) invitationMail(e *store.Event, p *store.Participant) store.Mail {
	var b strings.Builder
	fmt.Fprintf(&b, "Hallo %s!\n\n", p.Name)
	if e.Invitation != "" {
		b.WriteString(e.Invitation)
	} else {
		fmt.Fprintf(&b, "%s lädt Sie zur Wichtel-Aktion «%s» ein.", e.OrganizerName, e.Title)
	}
	b.WriteString("\n\n")
	eventFacts(&b, e)

	todo := "sagen Sie zu oder ab"
	switch {
	case e.Wishlist && e.Shipping:
		todo += " und hinterlegen Ihren Wunschzettel sowie Ihre Postanschrift"
	case e.Wishlist:
		todo += " und hinterlegen Ihren Wunschzettel"
	case e.Shipping:
		todo += " und hinterlegen Ihre Postanschrift"
	}
	fmt.Fprintf(&b, "\nÜber Ihren persönlichen Link %s:\n%s\n", todo, s.participantURL(p))
	b.WriteString("\nDer Link ist nur für Sie bestimmt. Bitte geben Sie ihn nicht weiter.\n")
	s.footer(&b)
	return toParticipant(p, "Einladung zum Wichteln: "+e.Title, b.String())
}

// resultMail teilt einem Wichtel mit, wen er beschenkt.
func (s *Server) resultMail(e *store.Event, giver, recipient *store.Participant) store.Mail {
	var b strings.Builder
	fmt.Fprintf(&b, "Hallo %s!\n\n", giver.Name)
	fmt.Fprintf(&b, "Die Auslosung für «%s» hat stattgefunden. Sie beschenken:\n\n    %s\n\n", e.Title, recipient.Name)
	eventFacts(&b, e)
	if e.Wishlist {
		if recipient.Wishlist != "" {
			fmt.Fprintf(&b, "\nWunschzettel von %s:\n%s\n", recipient.Name, recipient.Wishlist)
		} else {
			fmt.Fprintf(&b, "\n%s hat keinen Wunschzettel hinterlegt.\n", recipient.Name)
		}
	}
	if e.Shipping && recipient.Address != "" {
		fmt.Fprintf(&b, "\nPostanschrift von %s:\n%s\n", recipient.Name, recipient.Address)
	}
	fmt.Fprintf(&b, "\nDen aktuellen Stand sehen Sie jederzeit über Ihren persönlichen Link:\n%s\n", s.participantURL(giver))
	b.WriteString("\nBitte behalten Sie das Ergebnis für sich.\n")
	s.footer(&b)
	return toParticipant(giver, "Auslosung «"+e.Title+"»: Ihr Wichtel steht fest", b.String())
}

// updateMail informiert nach der Auslosung über geänderte Angaben der
// beschenkten Person.
func (s *Server) updateMail(e *store.Event, giver, recipient *store.Participant) store.Mail {
	var b strings.Builder
	fmt.Fprintf(&b, "Hallo %s!\n\n", giver.Name)
	fmt.Fprintf(&b, "%s hat die Angaben zur Wichtel-Aktion «%s» geändert.\n", recipient.Name, e.Title)
	if e.Wishlist {
		if recipient.Wishlist != "" {
			fmt.Fprintf(&b, "\nWunschzettel von %s:\n%s\n", recipient.Name, recipient.Wishlist)
		} else {
			fmt.Fprintf(&b, "\nDer Wunschzettel von %s ist jetzt leer.\n", recipient.Name)
		}
	}
	if e.Shipping && recipient.Address != "" {
		fmt.Fprintf(&b, "\nPostanschrift von %s:\n%s\n", recipient.Name, recipient.Address)
	}
	fmt.Fprintf(&b, "\nIhr persönlicher Link:\n%s\n", s.participantURL(giver))
	s.footer(&b)
	return toParticipant(giver, "Wichtel-Aktion «"+e.Title+"»: geänderte Angaben", b.String())
}

// statusMail meldet dem Oberwichtel eine Zu- oder Absage.
func (s *Server) statusMail(e *store.Event, organizer *store.User, p *store.Participant) store.Mail {
	what := "zugesagt"
	if p.Status == store.StatusDeclined {
		what = "abgesagt"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Hallo %s!\n\n", e.OrganizerName)
	fmt.Fprintf(&b, "%s hat für die Wichtel-Aktion «%s» %s.\n", p.Name, e.Title, what)
	fmt.Fprintf(&b, "\nZur Aktion:\n%s/aktionen/%d\n", s.cfg.BaseURL, e.ID)
	s.footer(&b)
	return store.Mail{
		ToName: e.OrganizerName, ToEmail: organizer.Email,
		Subject: fmt.Sprintf("%s hat %s: %s", p.Name, what, e.Title), Body: b.String(),
	}
}

func (s *Server) resetMail(u *store.User, token string) store.Mail {
	var b strings.Builder
	fmt.Fprintf(&b, "Hallo %s!\n\n", u.Name)
	fmt.Fprintf(&b, "Für Ihr Konto bei %s wurde das Zurücksetzen des Kennworts angefordert.\n", s.cfg.AppName)
	fmt.Fprintf(&b, "Über den folgenden Link setzen Sie ein neues Kennwort. Er ist eine Stunde gültig:\n%s/kennwort/neu/%s\n", s.cfg.BaseURL, token)
	b.WriteString("\nFalls Sie das nicht angefordert haben, können Sie diese Nachricht ignorieren.\n")
	s.footer(&b)
	return store.Mail{ToName: u.Name, ToEmail: u.Email, Subject: "Kennwort zurücksetzen", Body: b.String()}
}
