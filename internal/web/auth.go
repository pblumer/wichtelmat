package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/pblumer/wichtelmat/internal/store"
)

func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "home.html", nil)
}

func (s *Server) imprint(w http.ResponseWriter, r *http.Request) {
	text := ""
	if s.cfg.ImprintFile != "" {
		b, err := readFileLimited(s.cfg.ImprintFile, 64<<10)
		if err != nil {
			s.log.Error("Impressum lesen", "err", err)
		}
		text = string(b)
	}
	s.render(w, r, http.StatusOK, "imprint.html", view{"Text": text})
}

// ----------------------------------------------- Konto und erste Aktion

func (s *Server) today() string { return s.now().Format("2006-01-02") }

func (s *Server) startForm(w http.ResponseWriter, r *http.Request) {
	if currentUser(r) != nil {
		http.Redirect(w, r, "/aktionen/neu", http.StatusSeeOther)
		return
	}
	if s.registrationClosed(w, r) {
		return
	}
	s.render(w, r, http.StatusOK, "event_form.html", view{
		"Mode": "start", "Form": eventForm{}, "Errors": map[string]string{}, "Today": s.today(),
	})
}

// registrationClosed beantwortet die Anfrage, falls der Betreiber die
// Registrierung geschlossen hat, und meldet das zurück.
func (s *Server) registrationClosed(w http.ResponseWriter, r *http.Request) bool {
	closed, err := s.store.Flag(r.Context(), store.SettingRegistrationClosed)
	if err != nil {
		s.serverError(w, r, err)
		return true
	}
	if closed {
		s.errorPage(w, r, http.StatusForbidden,
			"Derzeit können keine neuen Konten angelegt werden. Bestehende Konten können sich weiterhin anmelden.")
	}
	return closed
}

// sendVerification hinterlegt ein Bestätigungstoken für die Adresse email
// und reiht die zugehörige Mail ein.
func (s *Server) sendVerification(ctx context.Context, tx *store.Store, u *store.User, email string, now time.Time) error {
	token := newToken()
	if err := tx.CreateEmailVerification(ctx, hashToken(token), u.ID, email, now.Add(verifyLifetime).Unix()); err != nil {
		return err
	}
	return tx.Enqueue(ctx, s.verifyMail(u, email, token), now.Unix())
}

func (s *Server) startSubmit(w http.ResponseWriter, r *http.Request) {
	if currentUser(r) != nil {
		http.Redirect(w, r, "/aktionen/neu", http.StatusSeeOther)
		return
	}
	if s.registrationClosed(w, r) {
		return
	}
	if !s.limiter.allow("start:"+s.clientIP(r), 10, time.Hour, s.now()) {
		s.tooMany(w, r)
		return
	}
	form, errs := parseEventForm(r, s.today())
	email, okEmail := normalizeEmail(r.PostFormValue("email"))
	password := r.PostFormValue("password")
	if !okEmail {
		errs["email"] = "Bitte geben Sie eine gültige E-Mail-Adresse an."
	}
	if msg := validatePassword(password); msg != "" {
		errs["password"] = msg
	}
	rerender := func(status int) {
		s.render(w, r, status, "event_form.html", view{
			"Mode": "start", "Form": form, "Errors": errs, "Today": s.today(),
			"Email": r.PostFormValue("email"),
		})
	}
	// Honeypot: Für Menschen unsichtbares Feld, das nur Bots ausfüllen.
	if r.PostFormValue("website") != "" {
		errs["form"] = "Die Anfrage konnte nicht verarbeitet werden."
		rerender(http.StatusUnprocessableEntity)
		return
	}
	if len(errs) > 0 {
		rerender(http.StatusUnprocessableEntity)
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		s.serverError(w, r, err)
		return
	}

	var userID, eventID int64
	err = s.store.InTx(r.Context(), func(tx *store.Store) error {
		var err error
		now := s.now()
		userID, err = tx.CreateUser(r.Context(), email, form.OrganizerName, string(hash), now.Unix())
		if err != nil {
			return err
		}
		u := &store.User{ID: userID, Email: email, Name: form.OrganizerName}
		if eventID, err = s.createEvent(r, tx, u, form); err != nil {
			return err
		}
		if err := s.sendVerification(r.Context(), tx, u, email, now); err != nil {
			return err
		}
		if err := tx.SetLastLogin(r.Context(), userID, now.Unix()); err != nil {
			return err
		}
		if limit := s.cfg.AlertSignupsPerHour; limit > 0 {
			n, err := tx.CountUsersSince(r.Context(), now.Add(-time.Hour).Unix())
			if err != nil {
				return err
			}
			if n >= limit {
				return s.ops.Raise(r.Context(), tx, store.AlertSignupBurst, 0, fmt.Sprintf(
					"In der letzten Stunde wurden %d Konten angelegt. Die Registrierung lässt sich in der Betreiberübersicht schliessen.", n),
					now.Unix())
			}
		}
		return nil
	})
	if errors.Is(err, store.ErrDuplicate) {
		errs["email"] = "Für diese Adresse besteht bereits ein Konto. Bitte melden Sie sich an oder setzen Sie das Kennwort zurück."
		rerender(http.StatusUnprocessableEntity)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if err := s.startSession(w, r, userID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.wake()
	s.flash(w, "ok", "Die Aktion wurde angelegt. Laden Sie nun die Wichtel ein. Die Einladungen werden versendet, sobald Sie Ihre E-Mail-Adresse bestätigt haben.")
	http.Redirect(w, r, fmt.Sprintf("/aktionen/%d", eventID), http.StatusSeeOther)
}

// createEvent legt eine Aktion an und trägt den Oberwichtel als bestätigten
// Wichtel ein.
func (s *Server) createEvent(r *http.Request, tx *store.Store, u *store.User, f eventForm) (int64, error) {
	now := s.now().Unix()
	id, err := tx.CreateEvent(r.Context(), &store.Event{
		UserID: u.ID, Title: f.Title, OrganizerName: f.OrganizerName, Budget: f.Budget,
		Date: f.Date, Wishlist: f.Wishlist, Shipping: f.Shipping, Notify: f.Notify,
		Invitation: f.Invitation, SignupToken: newToken(), CreatedAt: now,
	})
	if err != nil {
		return 0, err
	}
	_, err = tx.AddParticipant(r.Context(), &store.Participant{
		EventID: id, IsOrganizer: true, Name: f.OrganizerName, Email: u.Email,
		Token: newToken(), Status: store.StatusAccepted, InvitedAt: now,
	})
	return id, err
}

// ---------------------------------------------------------------- Anmeldung

func (s *Server) loginForm(w http.ResponseWriter, r *http.Request) {
	if currentUser(r) != nil {
		http.Redirect(w, r, "/aktionen", http.StatusSeeOther)
		return
	}
	s.render(w, r, http.StatusOK, "login.html", nil)
}

func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	rawEmail := r.PostFormValue("email")
	email, _ := normalizeEmail(rawEmail)
	password := r.PostFormValue("password")
	now := s.now()
	if !s.limiter.allow("login-ip:"+s.clientIP(r), 30, 10*time.Minute, now) ||
		!s.limiter.allow("login-mail:"+email, 10, 10*time.Minute, now) {
		s.tooMany(w, r)
		return
	}

	u, err := s.store.UserByEmail(r.Context(), email)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.serverError(w, r, err)
		return
	}
	hash := s.dummyHash
	if u != nil {
		hash = []byte(u.PasswordHash)
	}
	match := bcrypt.CompareHashAndPassword(hash, []byte(password)) == nil
	if u == nil || !match || len(password) > maxPasswordBytes {
		s.render(w, r, http.StatusUnauthorized, "login.html", view{
			"Email": rawEmail, "Error": "E-Mail-Adresse oder Kennwort ist nicht korrekt.",
		})
		return
	}
	if u.Blocked() {
		s.render(w, r, http.StatusForbidden, "login.html", view{
			"Email": rawEmail, "Error": "Dieses Konto wurde vom Betreiber gesperrt. Die Kontaktangaben finden Sie im Impressum.",
		})
		return
	}
	if err := s.store.SetLastLogin(r.Context(), u.ID, now.Unix()); err != nil {
		s.serverError(w, r, err)
		return
	}
	if err := s.startSession(w, r, u.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/aktionen", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if hash := currentSession(r); hash != "" {
		if err := s.store.DeleteSession(r.Context(), hash); err != nil {
			s.log.Error("Sitzung löschen", "err", err)
		}
	}
	s.clearSessionCookie(w)
	s.flash(w, "ok", "Sie sind abgemeldet.")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// ------------------------------------------------------ Kennwort vergessen

func (s *Server) forgotForm(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "forgot.html", nil)
}

func (s *Server) forgotSubmit(w http.ResponseWriter, r *http.Request) {
	email, ok := normalizeEmail(r.PostFormValue("email"))
	now := s.now()
	if !s.limiter.allow("forgot-ip:"+s.clientIP(r), 10, time.Hour, now) {
		s.tooMany(w, r)
		return
	}
	// Die Antwort ist unabhängig davon, ob ein Konto existiert.
	if ok && s.limiter.allow("forgot-mail:"+email, 3, time.Hour, now) {
		u, err := s.store.UserByEmail(r.Context(), email)
		if err == nil {
			token := newToken()
			err = s.store.InTx(r.Context(), func(tx *store.Store) error {
				if err := tx.CreatePasswordReset(r.Context(), hashToken(token), u.ID, now.Add(resetLifetime).Unix()); err != nil {
					return err
				}
				return tx.Enqueue(r.Context(), s.resetMail(u, token), now.Unix())
			})
			if err != nil {
				s.serverError(w, r, err)
				return
			}
			s.wake()
		} else if !errors.Is(err, store.ErrNotFound) {
			s.serverError(w, r, err)
			return
		}
	}
	s.render(w, r, http.StatusOK, "forgot.html", view{"Sent": true})
}

func (s *Server) resetForm(w http.ResponseWriter, r *http.Request) {
	_, err := s.store.PasswordResetUser(r.Context(), hashToken(r.PathValue("token")), s.now().Unix())
	if errors.Is(err, store.ErrNotFound) {
		s.render(w, r, http.StatusNotFound, "reset.html", view{"Invalid": true})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "reset.html", nil)
}

func (s *Server) resetSubmit(w http.ResponseWriter, r *http.Request) {
	tokenHash := hashToken(r.PathValue("token"))
	password := r.PostFormValue("password")
	if msg := validatePassword(password); msg != "" {
		s.render(w, r, http.StatusUnprocessableEntity, "reset.html", view{"Error": msg})
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	err = s.store.InTx(r.Context(), func(tx *store.Store) error {
		userID, err := tx.PasswordResetUser(r.Context(), tokenHash, s.now().Unix())
		if err != nil {
			return err
		}
		if err := tx.UpdateUserPassword(r.Context(), userID, string(hash)); err != nil {
			return err
		}
		if err := tx.DeletePasswordResets(r.Context(), userID); err != nil {
			return err
		}
		// Der Link kam per E-Mail an die Adresse des Kontos: Wer ihn
		// benutzt, hat damit zugleich die Adresse bestätigt.
		u, err := tx.UserByID(r.Context(), userID)
		if err != nil {
			return err
		}
		if !u.Verified() {
			if err := tx.MarkEmailVerified(r.Context(), userID, u.Email, s.now().Unix()); err != nil {
				return err
			}
		}
		return tx.DeleteUserSessions(r.Context(), userID, "")
	})
	if errors.Is(err, store.ErrNotFound) {
		s.render(w, r, http.StatusNotFound, "reset.html", view{"Invalid": true})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.wake()
	s.clearSessionCookie(w)
	s.flash(w, "ok", "Das Kennwort wurde geändert. Bitte melden Sie sich an.")
	http.Redirect(w, r, "/anmelden", http.StatusSeeOther)
}

// -------------------------------------------------------------------- Konto

func (s *Server) accountView(r *http.Request, u *store.User) view {
	pending, err := s.store.PendingEmail(r.Context(), u.ID, s.now().Unix())
	if err != nil {
		s.log.Error("Ausstehende Adresse lesen", "err", err)
	}
	if pending == u.Email {
		pending = ""
	}
	return view{"Name": u.Name, "Email": u.Email, "Verified": u.Verified(), "PendingEmail": pending, "ErrorSection": ""}
}

func (s *Server) account(w http.ResponseWriter, r *http.Request, u *store.User) {
	s.render(w, r, http.StatusOK, "account.html", s.accountView(r, u))
}

func (s *Server) accountError(w http.ResponseWriter, r *http.Request, u *store.User, section, msg string) {
	data := s.accountView(r, u)
	data["ErrorSection"], data["Error"] = section, msg
	s.render(w, r, http.StatusUnprocessableEntity, "account.html", data)
}

func (s *Server) checkPassword(u *store.User, password string) bool {
	return len(password) <= maxPasswordBytes &&
		bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)) == nil
}

func (s *Server) accountProfile(w http.ResponseWriter, r *http.Request, u *store.User) {
	name := cleanLine(r.PostFormValue("name"))
	email, okEmail := normalizeEmail(r.PostFormValue("email"))
	switch {
	case validateName(name) != "":
		s.accountError(w, r, u, "profile", validateName(name))
		return
	case !okEmail:
		s.accountError(w, r, u, "profile", "Bitte geben Sie eine gültige E-Mail-Adresse an.")
		return
	case !s.checkPassword(u, r.PostFormValue("current_password")):
		s.accountError(w, r, u, "profile", "Das aktuelle Kennwort ist nicht korrekt.")
		return
	}
	// Eine neue Adresse gilt erst, wenn sie über den zugesandten Link
	// bestätigt wurde. Bis dahin bleibt die bisherige Adresse bestehen.
	changed := email != u.Email
	now := s.now()
	if changed && !s.limiter.allow("verify:"+strconv.FormatInt(u.ID, 10), 5, time.Hour, now) {
		s.tooMany(w, r)
		return
	}
	err := s.store.InTx(r.Context(), func(tx *store.Store) error {
		if err := tx.UpdateUserName(r.Context(), u.ID, name); err != nil {
			return err
		}
		if !changed {
			return nil
		}
		if _, err := tx.UserByEmail(r.Context(), email); err == nil {
			return store.ErrDuplicate
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return s.sendVerification(r.Context(), tx, &store.User{ID: u.ID, Name: name}, email, now)
	})
	if errors.Is(err, store.ErrDuplicate) {
		s.accountError(w, r, u, "profile", "Diese E-Mail-Adresse wird bereits von einem anderen Konto verwendet.")
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if changed {
		s.wake()
		s.flash(w, "ok", "Der Name wurde gespeichert. Wir haben eine E-Mail an "+email+" gesendet; die neue Adresse gilt, sobald Sie sie über den Link darin bestätigen.")
	} else {
		s.flash(w, "ok", "Die Kontodaten wurden gespeichert.")
	}
	http.Redirect(w, r, "/konto", http.StatusSeeOther)
}

func (s *Server) accountPassword(w http.ResponseWriter, r *http.Request, u *store.User) {
	newPassword := r.PostFormValue("new_password")
	if !s.checkPassword(u, r.PostFormValue("current_password")) {
		s.accountError(w, r, u, "password", "Das aktuelle Kennwort ist nicht korrekt.")
		return
	}
	if msg := validatePassword(newPassword); msg != "" {
		s.accountError(w, r, u, "password", msg)
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcryptCost)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	err = s.store.InTx(r.Context(), func(tx *store.Store) error {
		if err := tx.UpdateUserPassword(r.Context(), u.ID, string(hash)); err != nil {
			return err
		}
		// Andere Geräte werden abgemeldet, die aktuelle Sitzung bleibt.
		return tx.DeleteUserSessions(r.Context(), u.ID, currentSession(r))
	})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(w, "ok", "Das Kennwort wurde geändert.")
	http.Redirect(w, r, "/konto", http.StatusSeeOther)
}

func (s *Server) accountDelete(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !s.checkPassword(u, r.PostFormValue("current_password")) {
		s.accountError(w, r, u, "delete", "Das aktuelle Kennwort ist nicht korrekt.")
		return
	}
	if err := s.store.DeleteUser(r.Context(), u.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.clearSessionCookie(w)
	s.flash(w, "ok", "Ihr Konto und alle zugehörigen Aktionen wurden gelöscht.")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
