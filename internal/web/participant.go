package web

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/pblumer/wichtelmat/internal/store"
)

// participantPage rendert die persönliche Seite eines Wichtels.
func (s *Server) participantPage(w http.ResponseWriter, r *http.Request, status int, p *store.Participant, extra view) {
	ctx := r.Context()
	e, err := s.store.EventByID(ctx, p.EventID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	data := view{
		"Event": e, "P": p, "Wishlist": p.Wishlist, "Address": p.Address,
		"DeleteAfter": deleteAfter(e).Format("02.01.2006"),
	}
	if e.Drawn() && p.RecipientID.Valid {
		recipient, err := s.store.ParticipantByID(ctx, p.RecipientID.Int64)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		data["Recipient"] = recipient
	}
	for k, v := range extra {
		data[k] = v
	}
	s.render(w, r, status, "participant.html", data)
}

func (s *Server) participantShow(w http.ResponseWriter, r *http.Request) {
	p, err := s.store.ParticipantByToken(r.Context(), r.PathValue("token"))
	if errors.Is(err, store.ErrNotFound) {
		s.errorPage(w, r, http.StatusNotFound,
			"Dieser persönliche Link ist ungültig. Möglicherweise wurde die Aktion bereits gelöscht.")
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.participantPage(w, r, http.StatusOK, p, nil)
}

// participantSubmit verarbeitet Zusage, Absage und geänderte Angaben.
func (s *Server) participantSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	token := r.PathValue("token")
	action := r.PostFormValue("action")
	wishlist := cleanText(r.PostFormValue("wishlist"))
	address := cleanText(r.PostFormValue("address"))
	now := s.now().Unix()
	okMsg := ""

	err := s.store.InTx(ctx, func(tx *store.Store) error {
		p, err := tx.ParticipantByToken(ctx, token)
		if err != nil {
			return err
		}
		e, err := tx.EventByID(ctx, p.EventID)
		if err != nil {
			return err
		}
		if !e.Wishlist {
			wishlist = p.Wishlist
		}
		if !e.Shipping {
			address = p.Address
		}
		switch {
		case runeLen(wishlist) > maxWishlistLen:
			return userError("Der Wunschzettel ist zu lang.")
		case runeLen(address) > maxAddressLen:
			return userError("Die Postanschrift ist zu lang.")
		}

		// Nach der Auslosung lassen sich nur noch die eigenen Angaben
		// ändern; wer beschenkt, wird darüber informiert.
		if e.Drawn() {
			if !p.RecipientID.Valid {
				return userError("Die Auslosung hat bereits stattgefunden.")
			}
			if e.Shipping && address == "" {
				return userError("Bitte geben Sie Ihre Postanschrift an.")
			}
			if wishlist == p.Wishlist && address == p.Address {
				return nil
			}
			if err := tx.UpdateParticipant(ctx, p.ID, p.Status, wishlist, address); err != nil {
				return err
			}
			p.Wishlist, p.Address = wishlist, address
			giver, err := tx.GiverOf(ctx, p.ID)
			if err != nil {
				return err
			}
			okMsg = "Ihre Angaben wurden gespeichert. Ihr Wichtel wird per E-Mail informiert."
			return tx.Enqueue(ctx, s.updateMail(e, giver, p), now)
		}

		previous := p.Status
		switch action {
		case "accept":
			if e.Shipping && address == "" {
				return userError("Bitte geben Sie Ihre Postanschrift an, damit Ihr Geschenk ankommt.")
			}
			p.Status = store.StatusAccepted
			okMsg = "Ihre Zusage und Ihre Angaben wurden gespeichert."
		case "decline":
			// Mit der Absage werden die Angaben nicht weiter benötigt.
			p.Status, wishlist, address = store.StatusDeclined, "", ""
			okMsg = "Ihre Absage wurde gespeichert."
		default:
			return userError("Unbekannte Aktion.")
		}
		if err := tx.UpdateParticipant(ctx, p.ID, p.Status, wishlist, address); err != nil {
			return err
		}
		if err := tx.TouchEvent(ctx, e.ID, now); err != nil {
			return err
		}
		if e.Notify && !p.IsOrganizer && p.Status != previous {
			organizer, err := tx.UserByID(ctx, e.UserID)
			if err != nil {
				return err
			}
			return tx.Enqueue(ctx, s.statusMail(e, organizer, p), now)
		}
		return nil
	})

	var ue userError
	switch {
	case err == nil:
		s.wake()
		if okMsg != "" {
			s.flash(w, "ok", okMsg)
		}
		http.Redirect(w, r, "/w/"+token, http.StatusSeeOther)
	case errors.As(err, &ue):
		// Eingaben bleiben erhalten, damit nichts erneut getippt werden muss.
		p, lookupErr := s.store.ParticipantByToken(ctx, token)
		if lookupErr != nil {
			s.notFound(w, r)
			return
		}
		s.participantPage(w, r, http.StatusUnprocessableEntity, p, view{
			"Error":    string(ue),
			"Wishlist": cleanText(r.PostFormValue("wishlist")),
			"Address":  cleanText(r.PostFormValue("address")),
		})
	case errors.Is(err, store.ErrNotFound):
		s.notFound(w, r)
	default:
		s.serverError(w, r, err)
	}
}

// ----------------------------------------------------------- Selbstanmeldung

func (s *Server) signupEvent(w http.ResponseWriter, r *http.Request) (*store.Event, bool) {
	e, err := s.store.EventBySignupToken(r.Context(), r.PathValue("token"))
	if errors.Is(err, store.ErrNotFound) {
		s.errorPage(w, r, http.StatusNotFound,
			"Dieser Anmeldelink ist ungültig. Bitte fragen Sie die Person, die Sie eingeladen hat, nach dem aktuellen Link.")
		return nil, false
	}
	if err != nil {
		s.serverError(w, r, err)
		return nil, false
	}
	// Solange das Konto des Oberwichtels unbestätigt oder gesperrt ist,
	// wird nichts versendet. Eine Anmeldung bliebe ohne Antwort.
	organizer, err := s.store.UserByID(r.Context(), e.UserID)
	if err != nil {
		s.serverError(w, r, err)
		return nil, false
	}
	switch {
	case organizer.Blocked():
		s.errorPage(w, r, http.StatusForbidden, "Die Anmeldung zu dieser Aktion ist derzeit nicht möglich.")
		return nil, false
	case !organizer.Verified():
		s.errorPage(w, r, http.StatusForbidden,
			"Die Anmeldung ist noch nicht möglich, weil "+e.OrganizerName+" die eigene E-Mail-Adresse noch nicht bestätigt hat. Bitte versuchen Sie es später erneut.")
		return nil, false
	}
	return e, true
}

func (s *Server) signupForm(w http.ResponseWriter, r *http.Request) {
	e, ok := s.signupEvent(w, r)
	if !ok {
		return
	}
	s.render(w, r, http.StatusOK, "signup.html", view{"Event": e})
}

// signupSubmit trägt eine Person als eingeladen ein und sendet ihr den
// persönlichen Link. Erst die Zusage über diesen Link bestätigt die
// Teilnahme; damit ist zugleich die E-Mail-Adresse geprüft.
func (s *Server) signupSubmit(w http.ResponseWriter, r *http.Request) {
	e, ok := s.signupEvent(w, r)
	if !ok {
		return
	}
	now := s.now()
	if !s.limiter.allow("signup-ip:"+s.clientIP(r), 10, time.Hour, now) ||
		!s.limiter.allow("signup-event:"+r.PathValue("token"), 150, time.Hour, now) {
		s.tooMany(w, r)
		return
	}
	name := cleanLine(r.PostFormValue("name"))
	email, okEmail := normalizeEmail(r.PostFormValue("email"))
	fail := func(msg string) {
		s.render(w, r, http.StatusUnprocessableEntity, "signup.html", view{
			"Event": e, "Error": msg, "Name": name, "Email": r.PostFormValue("email"),
		})
	}
	switch {
	case e.Drawn():
		fail("Die Auslosung hat bereits stattgefunden.")
		return
	case validateName(name) != "":
		fail(validateName(name))
		return
	case !okEmail:
		fail("Bitte geben Sie eine gültige E-Mail-Adresse an.")
		return
	}
	// Honeypot: Bots erhalten dieselbe Bestätigung, es geschieht aber nichts.
	if r.PostFormValue("website") != "" {
		s.render(w, r, http.StatusOK, "signup.html", view{"Event": e, "Sent": true, "Email": email})
		return
	}

	ctx := r.Context()
	err := s.store.InTx(ctx, func(tx *store.Store) error {
		cur, err := tx.EventByID(ctx, e.ID)
		if err != nil {
			return err
		}
		if cur.Drawn() {
			return userError("Die Auslosung hat bereits stattgefunden.")
		}
		// Adressen auf der Sperrliste erhalten nichts. Die Antwort bleibt
		// dieselbe, damit sie nicht verrät, ob eine Adresse gesperrt ist.
		if blocked, err := tx.IsSuppressed(ctx, email); err != nil || blocked {
			return err
		}
		existing, err := tx.ParticipantByEmail(ctx, e.ID, email)
		if err == nil {
			// Bereits erfasst: Der Link wird erneut zugestellt, ohne dass
			// die Antwort verrät, ob die Adresse schon bekannt war.
			if now.Sub(time.Unix(existing.InvitedAt, 0)) < resendInterval {
				return nil
			}
			if err := tx.ClearMails(ctx, existing.ID); err != nil {
				return err
			}
			if err := tx.Enqueue(ctx, s.invitationMail(cur, existing), now.Unix()); err != nil {
				return err
			}
			return tx.SetInvitedAt(ctx, existing.ID, now.Unix())
		}
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		n, err := tx.CountParticipants(ctx, e.ID)
		if err != nil {
			return err
		}
		if n >= maxParticipants {
			return userError("Für diese Aktion sind keine weiteren Anmeldungen möglich.")
		}
		p := &store.Participant{EventID: e.ID, Name: name, Email: email, Token: newToken(),
			Status: store.StatusInvited, InvitedAt: now.Unix()}
		if p.ID, err = tx.AddParticipant(ctx, p); err != nil {
			return err
		}
		if err := tx.Enqueue(ctx, s.invitationMail(cur, p), now.Unix()); err != nil {
			return err
		}
		return tx.TouchEvent(ctx, e.ID, now.Unix())
	})
	var ue userError
	if errors.As(err, &ue) {
		fail(string(ue))
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.wake()
	s.render(w, r, http.StatusOK, "signup.html", view{"Event": e, "Sent": true, "Email": email})
}

// ------------------------------------------------- Einladungen sperren, melden

// reportTarget lädt den Wichtel zu einem Meldelink. Der Link steht in jeder
// Einladung und verwendet das persönliche Token.
func (s *Server) reportTarget(w http.ResponseWriter, r *http.Request) (*store.Participant, *store.Event, bool) {
	p, err := s.store.ParticipantByToken(r.Context(), r.PathValue("token"))
	if err == nil && p.IsOrganizer {
		err = store.ErrNotFound
	}
	if errors.Is(err, store.ErrNotFound) {
		s.errorPage(w, r, http.StatusNotFound,
			"Dieser Link ist ungültig. Möglicherweise wurde die Aktion bereits gelöscht; dann erhalten Sie von ihr keine Nachrichten mehr.")
		return nil, nil, false
	}
	if err != nil {
		s.serverError(w, r, err)
		return nil, nil, false
	}
	e, err := s.store.EventByID(r.Context(), p.EventID)
	if err != nil {
		s.serverError(w, r, err)
		return nil, nil, false
	}
	return p, e, true
}

func (s *Server) reportForm(w http.ResponseWriter, r *http.Request) {
	p, e, ok := s.reportTarget(w, r)
	if !ok {
		return
	}
	s.render(w, r, http.StatusOK, "report.html", view{"Event": e, "P": p})
}

// reportSubmit nimmt die Adresse in die Sperrliste auf und sagt die
// Teilnahme ab. Mit action=report wird zusätzlich der Betreiber informiert.
func (s *Server) reportSubmit(w http.ResponseWriter, r *http.Request) {
	p, e, ok := s.reportTarget(w, r)
	if !ok {
		return
	}
	action := r.PostFormValue("action")
	if action != "block" && action != "report" {
		s.errorPage(w, r, http.StatusBadRequest, "Unbekannte Aktion.")
		return
	}
	now := s.now()
	if !s.limiter.allow("report-ip:"+s.clientIP(r), 20, time.Hour, now) {
		s.tooMany(w, r)
		return
	}
	// Je Einladung zählt eine Meldung pro Tag; Wiederholungen ändern nichts.
	countReport := action == "report" && s.limiter.allow("report:"+hashToken(p.Token), 1, 24*time.Hour, now)

	ctx := r.Context()
	err := s.store.InTx(ctx, func(tx *store.Store) error {
		if err := tx.Suppress(ctx, p.Email, now.Unix()); err != nil {
			return err
		}
		if err := tx.DropInvitationsTo(ctx, p.Email); err != nil {
			return err
		}
		cur, err := tx.EventByID(ctx, e.ID)
		if err != nil {
			return err
		}
		if !cur.Drawn() && p.Status != store.StatusDeclined {
			if err := tx.UpdateParticipant(ctx, p.ID, store.StatusDeclined, "", ""); err != nil {
				return err
			}
		}
		if !countReport {
			return nil
		}
		if err := tx.AddAbuseReport(ctx, e.UserID, e.ID, now.Unix()); err != nil {
			return err
		}
		organizer, err := tx.UserByID(ctx, e.UserID)
		if err != nil {
			return err
		}
		return s.ops.Raise(ctx, tx, store.AlertAbuseReport, e.UserID, fmt.Sprintf(
			"Eine eingeladene Person hat eine Einladung des Kontos %s zur Aktion «%s» als Missbrauch gemeldet.",
			organizer.Email, e.Title), now.Unix())
	})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.wake()
	s.render(w, r, http.StatusOK, "report.html", view{"Event": e, "P": p, "Done": true, "Reported": action == "report"})
}
