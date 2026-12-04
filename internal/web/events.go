package web

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/pblumer/wichtelmat/internal/draw"
	"github.com/pblumer/wichtelmat/internal/store"
)

const minParticipants = 3

const suppressedMsg = "Die Inhaberin oder der Inhaber dieser E-Mail-Adresse möchte keine Einladungen erhalten. Die Adresse kann nicht eingeladen werden."

// resendInterval ist der Mindestabstand zwischen zwei Mails an denselben
// Wichtel, die manuell oder über die Selbstanmeldung ausgelöst werden.
const resendInterval = 2 * time.Minute

func readFileLimited(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, max))
}

// ownEvent lädt die Aktion aus dem Pfad und prüft, dass sie dem Konto
// gehört. Fremde Aktionen werden wie nicht existierende behandelt.
func (s *Server) ownEvent(w http.ResponseWriter, r *http.Request, u *store.User) (*store.Event, bool) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return nil, false
	}
	e, err := s.store.EventByID(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && e.UserID != u.ID) {
		s.notFound(w, r)
		return nil, false
	}
	if err != nil {
		s.serverError(w, r, err)
		return nil, false
	}
	return e, true
}

func eventPath(id int64, anchor string) string {
	p := "/aktionen/" + strconv.FormatInt(id, 10)
	if anchor != "" {
		p += "#" + anchor
	}
	return p
}

// finish beendet eine schreibende Aktion: Fehlermeldungen für die Person
// werden als Hinweis angezeigt, alles andere ist ein interner Fehler.
func (s *Server) finish(w http.ResponseWriter, r *http.Request, err error, okMsg, target string) {
	var ue userError
	switch {
	case err == nil:
		if okMsg != "" {
			s.flash(w, "ok", okMsg)
		}
	case errors.As(err, &ue):
		s.flash(w, "err", string(ue))
	case errors.Is(err, store.ErrNotFound):
		s.notFound(w, r)
		return
	default:
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// ------------------------------------------------------- Liste und Anlegen

func (s *Server) eventList(w http.ResponseWriter, r *http.Request, u *store.User) {
	events, err := s.store.EventsByUser(r.Context(), u.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "events.html", view{"Events": events})
}

func (s *Server) eventNewForm(w http.ResponseWriter, r *http.Request, u *store.User) {
	s.render(w, r, http.StatusOK, "event_form.html", view{
		"Mode": "new", "Form": eventForm{OrganizerName: u.Name},
		"Errors": map[string]string{}, "Today": s.today(),
	})
}

func (s *Server) eventNewSubmit(w http.ResponseWriter, r *http.Request, u *store.User) {
	form, errs := parseEventForm(r, s.today())
	if len(errs) == 0 {
		n, err := s.store.CountEventsByUser(r.Context(), u.ID)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		if n >= maxEventsPerUser {
			errs["form"] = fmt.Sprintf("Pro Konto sind höchstens %d Aktionen möglich. Bitte löschen Sie eine ältere Aktion.", maxEventsPerUser)
		}
	}
	if len(errs) > 0 {
		s.render(w, r, http.StatusUnprocessableEntity, "event_form.html", view{
			"Mode": "new", "Form": form, "Errors": errs, "Today": s.today(),
		})
		return
	}
	var id int64
	err := s.store.InTx(r.Context(), func(tx *store.Store) error {
		var err error
		id, err = s.createEvent(r, tx, u, form)
		return err
	})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(w, "ok", "Die Aktion wurde angelegt. Laden Sie nun die Wichtel ein.")
	http.Redirect(w, r, eventPath(id, ""), http.StatusSeeOther)
}

func formFromEvent(e *store.Event) eventForm {
	return eventForm{
		Title: e.Title, OrganizerName: e.OrganizerName, Budget: e.Budget, Date: e.Date,
		Invitation: e.Invitation, Wishlist: e.Wishlist, Shipping: e.Shipping, Notify: e.Notify,
	}
}

func (s *Server) eventEditForm(w http.ResponseWriter, r *http.Request, u *store.User) {
	e, ok := s.ownEvent(w, r, u)
	if !ok {
		return
	}
	if e.Drawn() {
		s.finish(w, r, userError("Die Aktion ist ausgelost und kann nicht mehr geändert werden."), "", eventPath(e.ID, ""))
		return
	}
	s.render(w, r, http.StatusOK, "event_form.html", view{
		"Mode": "edit", "Event": e, "Form": formFromEvent(e), "Errors": map[string]string{},
	})
}

func (s *Server) eventEditSubmit(w http.ResponseWriter, r *http.Request, u *store.User) {
	e, ok := s.ownEvent(w, r, u)
	if !ok {
		return
	}
	form, errs := parseEventForm(r, "")
	if len(errs) > 0 {
		s.render(w, r, http.StatusUnprocessableEntity, "event_form.html", view{
			"Mode": "edit", "Event": e, "Form": form, "Errors": errs,
		})
		return
	}
	err := s.store.InTx(r.Context(), func(tx *store.Store) error {
		cur, err := tx.EventByID(r.Context(), e.ID)
		if err != nil {
			return err
		}
		if cur.Drawn() {
			return userError("Die Aktion ist ausgelost und kann nicht mehr geändert werden.")
		}
		cur.Title, cur.OrganizerName, cur.Budget, cur.Date = form.Title, form.OrganizerName, form.Budget, form.Date
		cur.Invitation, cur.Wishlist, cur.Shipping, cur.Notify = form.Invitation, form.Wishlist, form.Shipping, form.Notify
		if err := tx.UpdateEvent(r.Context(), cur, s.now().Unix()); err != nil {
			return err
		}
		return tx.RenameOrganizer(r.Context(), cur.ID, form.OrganizerName)
	})
	s.finish(w, r, err, "Die Aktionsdaten wurden gespeichert.", eventPath(e.ID, ""))
}

func (s *Server) eventDelete(w http.ResponseWriter, r *http.Request, u *store.User) {
	e, ok := s.ownEvent(w, r, u)
	if !ok {
		return
	}
	err := s.store.DeleteEvent(r.Context(), e.ID)
	s.finish(w, r, err, "Die Aktion «"+e.Title+"» wurde gelöscht.", "/aktionen")
}

func (s *Server) eventRenewLink(w http.ResponseWriter, r *http.Request, u *store.User) {
	e, ok := s.ownEvent(w, r, u)
	if !ok {
		return
	}
	err := s.store.SetSignupToken(r.Context(), e.ID, newToken(), s.now().Unix())
	s.finish(w, r, err, "Der Link zur Selbstanmeldung wurde erneuert. Der bisherige Link ist ungültig.", eventPath(e.ID, "selbstanmeldung"))
}

// ---------------------------------------------------------------- Übersicht

type participantRow struct {
	store.Participant
	Mail store.MailState
}

type exclusionRow struct {
	A, B         int64
	NameA, NameB string
}

// drawCheck fasst die Voraussetzungen der Auslosung zusammen.
type drawCheck struct {
	Accepted       int
	Open           int
	EnoughPeople   bool
	MissingAddress []string
	Feasible       bool
	Ready          bool
}

func checkDraw(e *store.Event, parts []store.Participant, excl []store.Exclusion) drawCheck {
	var c drawCheck
	var accepted []store.Participant
	for _, p := range parts {
		switch p.Status {
		case store.StatusAccepted:
			accepted = append(accepted, p)
			if e.Shipping && p.Address == "" {
				c.MissingAddress = append(c.MissingAddress, p.Name)
			}
		case store.StatusInvited:
			c.Open++
		}
	}
	c.Accepted = len(accepted)
	c.EnoughPeople = c.Accepted >= minParticipants
	c.Feasible = c.EnoughPeople && draw.Feasible(len(accepted), forbiddenFunc(accepted, excl))
	c.Ready = c.EnoughPeople && len(c.MissingAddress) == 0 && c.Feasible
	return c
}

// forbiddenFunc übersetzt Ausnahmen in eine Funktion über Listenpositionen.
func forbiddenFunc(parts []store.Participant, excl []store.Exclusion) func(i, j int) bool {
	index := make(map[int64]int, len(parts))
	for i, p := range parts {
		index[p.ID] = i
	}
	blocked := map[[2]int]bool{}
	for _, x := range excl {
		i, okA := index[x.A]
		j, okB := index[x.B]
		if okA && okB {
			blocked[[2]int{i, j}] = true
			blocked[[2]int{j, i}] = true
		}
	}
	return func(i, j int) bool { return blocked[[2]int{i, j}] }
}

// deleteAfter liefert den Zeitpunkt der automatischen Löschung.
func deleteAfter(e *store.Event) time.Time {
	const day = 24 * time.Hour
	if !e.Drawn() {
		return time.Unix(e.LastActivityAt, 0).Add(store.RetentionInactiveDays * day)
	}
	base := time.Unix(e.DrawnAt.Int64, 0)
	if d, err := time.Parse("2006-01-02", e.Date); err == nil && d.After(base) {
		base = d
	}
	return base.Add(store.RetentionAfterDrawDays * day)
}

func (s *Server) eventShow(w http.ResponseWriter, r *http.Request, u *store.User) {
	e, ok := s.ownEvent(w, r, u)
	if !ok {
		return
	}
	ctx := r.Context()
	parts, err := s.store.ParticipantsByEvent(ctx, e.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	excl, err := s.store.ExclusionsByEvent(ctx, e.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	mails, err := s.store.MailStatesByEvent(ctx, e.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}

	names := map[int64]string{}
	rows := make([]participantRow, 0, len(parts))
	var candidates []store.Participant // für Ausnahmen wählbar
	selfURL := ""
	for _, p := range parts {
		names[p.ID] = p.Name
		rows = append(rows, participantRow{Participant: p, Mail: mails[p.ID]})
		if p.Status != store.StatusDeclined {
			candidates = append(candidates, p)
		}
		// Nur der eigene Zugangslink wird angezeigt. Die Links der anderen
		// Wichtel bleiben dem Oberwichtel verborgen, weil sie nach der
		// Auslosung das Ergebnis zeigen.
		if p.IsOrganizer {
			selfURL = "/w/" + p.Token
		}
	}
	exRows := make([]exclusionRow, 0, len(excl))
	for _, x := range excl {
		exRows = append(exRows, exclusionRow{A: x.A, B: x.B, NameA: names[x.A], NameB: names[x.B]})
	}

	s.render(w, r, http.StatusOK, "event.html", view{
		"Event":        e,
		"Participants": rows,
		"Candidates":   candidates,
		"Exclusions":   exRows,
		"Check":        checkDraw(e, parts, excl),
		"SignupURL":    s.signupURL(e),
		"SelfURL":      selfURL,
		"DeleteAfter":  deleteAfter(e).Format("02.01.2006"),
		"MaxPeople":    maxParticipants,
		"MinPeople":    minParticipants,
		"QuotaUser":    s.cfg.QuotaUser,
	})
}

// ------------------------------------------------------------------ Wichtel

func (s *Server) participantAdd(w http.ResponseWriter, r *http.Request, u *store.User) {
	e, ok := s.ownEvent(w, r, u)
	if !ok {
		return
	}
	name := cleanLine(r.PostFormValue("name"))
	email, okEmail := normalizeEmail(r.PostFormValue("email"))
	target := eventPath(e.ID, "wichtel")
	if msg := validateName(name); msg != "" {
		s.finish(w, r, userError(msg), "", target)
		return
	}
	if !okEmail {
		s.finish(w, r, userError("Bitte geben Sie eine gültige E-Mail-Adresse an."), "", target)
		return
	}
	now := s.now().Unix()
	err := s.store.InTx(r.Context(), func(tx *store.Store) error {
		cur, err := tx.EventByID(r.Context(), e.ID)
		if err != nil {
			return err
		}
		if cur.Drawn() {
			return userError("Die Aktion ist ausgelost. Es können keine Wichtel mehr eingeladen werden.")
		}
		if blocked, err := tx.IsSuppressed(r.Context(), email); err != nil {
			return err
		} else if blocked {
			return userError(suppressedMsg)
		}
		n, err := tx.CountParticipants(r.Context(), e.ID)
		if err != nil {
			return err
		}
		if n >= maxParticipants {
			return userError(fmt.Sprintf("Pro Aktion sind höchstens %d Wichtel möglich.", maxParticipants))
		}
		p := &store.Participant{EventID: e.ID, Name: name, Email: email, Token: newToken(),
			Status: store.StatusInvited, InvitedAt: now}
		p.ID, err = tx.AddParticipant(r.Context(), p)
		if errors.Is(err, store.ErrDuplicate) {
			return userError("Diese E-Mail-Adresse ist in der Aktion bereits erfasst.")
		}
		if err != nil {
			return err
		}
		if err := tx.Enqueue(r.Context(), s.invitationMail(cur, p), now); err != nil {
			return err
		}
		return tx.TouchEvent(r.Context(), e.ID, now)
	})
	if err == nil {
		s.wake()
	}
	s.finish(w, r, err, name+" wurde eingeladen.", target)
}

// ownParticipant lädt einen Wichtel der Aktion innerhalb der Transaktion.
func ownParticipant(r *http.Request, tx *store.Store, eventID int64) (*store.Participant, error) {
	pid, ok := pathID(r, "pid")
	if !ok {
		return nil, store.ErrNotFound
	}
	p, err := tx.ParticipantByID(r.Context(), pid)
	if err != nil {
		return nil, err
	}
	if p.EventID != eventID {
		return nil, store.ErrNotFound
	}
	return p, nil
}

func (s *Server) participantRemove(w http.ResponseWriter, r *http.Request, u *store.User) {
	e, ok := s.ownEvent(w, r, u)
	if !ok {
		return
	}
	name := ""
	err := s.store.InTx(r.Context(), func(tx *store.Store) error {
		cur, err := tx.EventByID(r.Context(), e.ID)
		if err != nil {
			return err
		}
		p, err := ownParticipant(r, tx, e.ID)
		if err != nil {
			return err
		}
		switch {
		case cur.Drawn():
			return userError("Die Aktion ist ausgelost. Wichtel können nicht mehr entfernt werden.")
		case p.IsOrganizer:
			return userError("Der Oberwichtel kann nicht entfernt werden. Sie können Ihre eigene Teilnahme über «Meine Teilnahme» absagen.")
		}
		name = p.Name
		if err := tx.DeleteParticipant(r.Context(), p.ID); err != nil {
			return err
		}
		return tx.TouchEvent(r.Context(), e.ID, s.now().Unix())
	})
	s.finish(w, r, err, name+" wurde entfernt.", eventPath(e.ID, "wichtel"))
}

// participantResend versendet die Einladung bzw. nach der Auslosung das
// Ergebnis erneut. Die Nachricht geht immer an die hinterlegte Adresse.
func (s *Server) participantResend(w http.ResponseWriter, r *http.Request, u *store.User) {
	e, ok := s.ownEvent(w, r, u)
	if !ok {
		return
	}
	now := s.now()
	msg := ""
	err := s.store.InTx(r.Context(), func(tx *store.Store) error {
		cur, err := tx.EventByID(r.Context(), e.ID)
		if err != nil {
			return err
		}
		p, err := ownParticipant(r, tx, e.ID)
		if err != nil {
			return err
		}
		if !cur.Drawn() {
			if blocked, err := tx.IsSuppressed(r.Context(), p.Email); err != nil {
				return err
			} else if blocked {
				return userError(suppressedMsg)
			}
		}
		if now.Sub(time.Unix(p.InvitedAt, 0)) < resendInterval {
			return userError("An " + p.Name + " wurde eben erst eine Nachricht gesendet. Bitte warten Sie zwei Minuten.")
		}
		var m store.Mail
		if cur.Drawn() {
			if !p.RecipientID.Valid {
				return userError(p.Name + " hat an der Auslosung nicht teilgenommen.")
			}
			recipient, err := tx.ParticipantByID(r.Context(), p.RecipientID.Int64)
			if err != nil {
				return err
			}
			m = s.resultMail(cur, p, recipient)
			msg = "Das Ergebnis wurde erneut an " + p.Name + " gesendet."
		} else {
			m = s.invitationMail(cur, p)
			msg = "Die Einladung wurde erneut an " + p.Name + " gesendet."
		}
		if err := tx.ClearMails(r.Context(), p.ID); err != nil {
			return err
		}
		if err := tx.Enqueue(r.Context(), m, now.Unix()); err != nil {
			return err
		}
		return tx.SetInvitedAt(r.Context(), p.ID, now.Unix())
	})
	if err == nil {
		s.wake()
	}
	s.finish(w, r, err, msg, eventPath(e.ID, "wichtel"))
}

// ---------------------------------------------------------------- Ausnahmen

func (s *Server) exclusionAdd(w http.ResponseWriter, r *http.Request, u *store.User) {
	e, ok := s.ownEvent(w, r, u)
	if !ok {
		return
	}
	a, errA := strconv.ParseInt(r.PostFormValue("a"), 10, 64)
	b, errB := strconv.ParseInt(r.PostFormValue("b"), 10, 64)
	target := eventPath(e.ID, "ausnahmen")
	if errA != nil || errB != nil {
		s.finish(w, r, userError("Bitte wählen Sie zwei Wichtel aus."), "", target)
		return
	}
	if a == b {
		s.finish(w, r, userError("Bitte wählen Sie zwei verschiedene Wichtel aus."), "", target)
		return
	}
	err := s.store.InTx(r.Context(), func(tx *store.Store) error {
		cur, err := tx.EventByID(r.Context(), e.ID)
		if err != nil {
			return err
		}
		if cur.Drawn() {
			return userError("Die Aktion ist ausgelost. Ausnahmen können nicht mehr geändert werden.")
		}
		for _, id := range []int64{a, b} {
			p, err := tx.ParticipantByID(r.Context(), id)
			if errors.Is(err, store.ErrNotFound) || (err == nil && p.EventID != e.ID) {
				return userError("Bitte wählen Sie zwei Wichtel dieser Aktion aus.")
			}
			if err != nil {
				return err
			}
		}
		err = tx.AddExclusion(r.Context(), e.ID, a, b)
		if errors.Is(err, store.ErrDuplicate) {
			return userError("Diese Ausnahme besteht bereits.")
		}
		if err != nil {
			return err
		}
		return tx.TouchEvent(r.Context(), e.ID, s.now().Unix())
	})
	s.finish(w, r, err, "Die Ausnahme wurde gespeichert.", target)
}

func (s *Server) exclusionRemove(w http.ResponseWriter, r *http.Request, u *store.User) {
	e, ok := s.ownEvent(w, r, u)
	if !ok {
		return
	}
	a, errA := strconv.ParseInt(r.PostFormValue("a"), 10, 64)
	b, errB := strconv.ParseInt(r.PostFormValue("b"), 10, 64)
	if errA != nil || errB != nil {
		s.notFound(w, r)
		return
	}
	err := s.store.InTx(r.Context(), func(tx *store.Store) error {
		cur, err := tx.EventByID(r.Context(), e.ID)
		if err != nil {
			return err
		}
		if cur.Drawn() {
			return userError("Die Aktion ist ausgelost. Ausnahmen können nicht mehr geändert werden.")
		}
		return tx.DeleteExclusion(r.Context(), e.ID, a, b)
	})
	s.finish(w, r, err, "Die Ausnahme wurde entfernt.", eventPath(e.ID, "ausnahmen"))
}

// --------------------------------------------------------------- Auslosung

// eventDraw lost aus. Zuordnung, Statuswechsel und Ergebnis-Mails werden in
// einer einzigen Transaktion gespeichert: Entweder ist die Aktion vollständig
// ausgelost und alle Mails sind eingereiht, oder es ist nichts geschehen.
func (s *Server) eventDraw(w http.ResponseWriter, r *http.Request, u *store.User) {
	e, ok := s.ownEvent(w, r, u)
	if !ok {
		return
	}
	ctx := r.Context()
	now := s.now().Unix()
	count := 0
	err := s.store.InTx(ctx, func(tx *store.Store) error {
		cur, err := tx.EventByID(ctx, e.ID)
		if err != nil {
			return err
		}
		if cur.Drawn() {
			return userError("Die Aktion wurde bereits ausgelost.")
		}
		parts, err := tx.ParticipantsByEvent(ctx, e.ID)
		if err != nil {
			return err
		}
		excl, err := tx.ExclusionsByEvent(ctx, e.ID)
		if err != nil {
			return err
		}
		check := checkDraw(cur, parts, excl)
		switch {
		case !check.EnoughPeople:
			return userError(fmt.Sprintf("Für die Auslosung braucht es mindestens %d bestätigte Wichtel.", minParticipants))
		case len(check.MissingAddress) > 0:
			return userError("Es fehlen noch Postanschriften bestätigter Wichtel.")
		}

		var accepted []store.Participant
		for _, p := range parts {
			if p.Status == store.StatusAccepted {
				accepted = append(accepted, p)
			}
		}
		assignment, err := draw.Assign(len(accepted), forbiddenFunc(accepted, excl), s.intn)
		if errors.Is(err, draw.ErrImpossible) {
			return userError("Mit den gesetzten Ausnahmen ist keine Auslosung möglich. Bitte entfernen Sie Ausnahmen.")
		}
		if err != nil {
			return err
		}
		for i, j := range assignment {
			giver, recipient := &accepted[i], &accepted[j]
			if err := tx.SetRecipient(ctx, giver.ID, recipient.ID); err != nil {
				return err
			}
			if err := tx.ClearMails(ctx, giver.ID); err != nil {
				return err
			}
			if err := tx.Enqueue(ctx, s.resultMail(cur, giver, recipient), now); err != nil {
				return err
			}
			if err := tx.SetInvitedAt(ctx, giver.ID, now); err != nil {
				return err
			}
		}
		count = len(accepted)
		return tx.MarkDrawn(ctx, e.ID, now)
	})
	if err == nil {
		s.wake()
	}
	s.finish(w, r, err,
		fmt.Sprintf("Die Auslosung ist erfolgt. %d Wichtel erhalten ihr Ergebnis per E-Mail.", count),
		eventPath(e.ID, ""))
}
