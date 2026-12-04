package web

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/pblumer/wichtelmat/internal/store"
)

// Die Bestätigung der Adresse geschieht in zwei Schritten: Der Link aus der
// Mail zeigt nur eine Seite mit einer Schaltfläche. Erst deren Betätigung
// bestätigt die Adresse. Programme, die Links in eingehenden Mails
// vorsorglich abrufen, lösen damit nichts aus.

func (s *Server) verifyForm(w http.ResponseWriter, r *http.Request) {
	_, email, err := s.store.EmailVerification(r.Context(), hashToken(r.PathValue("token")), s.now().Unix())
	if errors.Is(err, store.ErrNotFound) {
		s.render(w, r, http.StatusNotFound, "verify.html", view{"Invalid": true})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "verify.html", view{"Email": email})
}

func (s *Server) verifySubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tokenHash := hashToken(r.PathValue("token"))
	now := s.now().Unix()
	err := s.store.InTx(ctx, func(tx *store.Store) error {
		userID, email, err := tx.EmailVerification(ctx, tokenHash, now)
		if err != nil {
			return err
		}
		u, err := tx.UserByID(ctx, userID)
		if err != nil {
			return err
		}
		if err := tx.MarkEmailVerified(ctx, userID, email, now); err != nil {
			return err
		}
		if email != u.Email {
			return tx.UpdateOrganizerEmail(ctx, userID, email)
		}
		return nil
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		s.render(w, r, http.StatusNotFound, "verify.html", view{"Invalid": true})
		return
	case errors.Is(err, store.ErrDuplicate):
		s.errorPage(w, r, http.StatusConflict, "Diese E-Mail-Adresse wird inzwischen von einem anderen Konto verwendet.")
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	s.wake() // wartende Einladungen werden jetzt versendet
	s.flash(w, "ok", "Ihre E-Mail-Adresse ist bestätigt.")
	target := "/anmelden"
	if currentUser(r) != nil {
		target = "/aktionen"
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// verifyResend sendet den Bestätigungslink erneut: an die noch zu
// bestätigende neue Adresse oder, bei unbestätigtem Konto, an dessen Adresse.
func (s *Server) verifyResend(w http.ResponseWriter, r *http.Request, u *store.User) {
	ctx := r.Context()
	now := s.now()
	back := r.PostFormValue("back")
	if back != "/konto" {
		back = "/aktionen"
	}
	pending, err := s.store.PendingEmail(ctx, u.ID, now.Unix())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	email := pending
	if email == "" {
		if u.Verified() {
			s.flash(w, "ok", "Ihre E-Mail-Adresse ist bereits bestätigt.")
			http.Redirect(w, r, back, http.StatusSeeOther)
			return
		}
		email = u.Email
	}
	if !s.limiter.allow("verify:"+strconv.FormatInt(u.ID, 10), 5, time.Hour, now) {
		s.tooMany(w, r)
		return
	}
	err = s.store.InTx(ctx, func(tx *store.Store) error {
		return s.sendVerification(ctx, tx, u, email, now)
	})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.wake()
	s.flash(w, "ok", "Wir haben den Bestätigungslink erneut an "+email+" gesendet.")
	http.Redirect(w, r, back, http.StatusSeeOther)
}
