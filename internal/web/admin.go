package web

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/pblumer/wichtelmat/internal/store"
)

// Die Betreiberoberfläche zeigt Konten, Mengen und den Zustand des
// Versands. Sie zeigt bewusst keine Namen oder Adressen von Wichteln, keine
// Wunschzettel, keine Postanschriften und keine Zuordnungen. Jeder Eingriff
// wird protokolliert.

const (
	adminUserLimit = 200
	adminListLimit = 100
)

// adminDone protokolliert einen Eingriff und leitet weiter.
func (s *Server) adminDone(w http.ResponseWriter, r *http.Request, admin *store.User, action, detail, msg, target string) {
	if err := s.store.AddAdminLog(r.Context(), admin.Email, action, detail, s.now().Unix()); err != nil {
		s.log.Error("Betreiberprotokoll schreiben", "err", err)
	}
	s.log.Info("Betreibereingriff", "aktion", action)
	s.flash(w, "ok", msg)
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// adminBack liefert das Ziel der Weiterleitung: die im Formular genannte
// Seite der Betreiberoberfläche oder den Rückfallwert.
func adminBack(r *http.Request, fallback string) string {
	back := r.PostFormValue("back")
	if back == "/admin" || (strings.HasPrefix(back, "/admin/") && !strings.Contains(back, "//")) {
		return back
	}
	return fallback
}

func userLabel(u *store.User) string { return fmt.Sprintf("%s (Konto %d)", u.Email, u.ID) }

// --------------------------------------------------------------- Übersicht

func (s *Server) adminHome(w http.ResponseWriter, r *http.Request, _ *store.User) {
	ctx := r.Context()
	now := s.now()
	stats, err := s.store.Stats(ctx, now)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	days, err := s.store.DailyStats(ctx, now, 14)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	alerts, err := s.store.Alerts(ctx, true, adminListLimit)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	recent, err := s.store.AdminUsers(ctx, now, "", 8)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	closed, err := s.store.Flag(ctx, store.SettingRegistrationClosed)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	paused, err := s.store.Flag(ctx, store.SettingMailPaused)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "admin.html", view{
		"Tab": "home", "Stats": stats, "Days": days, "Alerts": alerts, "Recent": recent,
		"RegistrationClosed": closed, "MailPaused": paused,
		"QuotaUser": s.cfg.QuotaUser, "QuotaTotal": s.cfg.QuotaTotal,
		"AlertSignups": s.cfg.AlertSignupsPerHour, "Version": s.cfg.Version,
		"OpsDays": store.OpsRetentionDays, "VerifyDays": store.VerifyGraceDays,
	})
}

// adminSwitch stellt einen der beiden Notschalter.
func (s *Server) adminSwitch(w http.ResponseWriter, r *http.Request, admin *store.User) {
	on := r.PostFormValue("value") == "1"
	var key, action string
	switch r.PostFormValue("key") {
	case "registration":
		key, action = store.SettingRegistrationClosed, "Registrierung geöffnet"
		if on {
			action = "Registrierung geschlossen"
		}
	case "mail":
		key, action = store.SettingMailPaused, "Versand an Dritte fortgesetzt"
		if on {
			action = "Versand an Dritte gestoppt"
		}
	default:
		s.errorPage(w, r, http.StatusBadRequest, "Unbekannter Schalter.")
		return
	}
	value := "0"
	if on {
		value = "1"
	}
	if err := s.store.SetSetting(r.Context(), key, value); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.wake()
	s.adminDone(w, r, admin, action, "", action+".", adminBack(r, "/admin"))
}

func (s *Server) adminAckAlert(w http.ResponseWriter, r *http.Request, admin *store.User) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	if err := s.store.AckAlert(r.Context(), id, s.now().Unix()); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.adminDone(w, r, admin, "Warnung quittiert", fmt.Sprintf("Warnung %d", id), "Die Warnung wurde quittiert.", adminBack(r, "/admin"))
}

// ------------------------------------------------------------------ Konten

func (s *Server) adminUsers(w http.ResponseWriter, r *http.Request, _ *store.User) {
	search := cleanLine(r.URL.Query().Get("q"))
	if runeLen(search) > 100 {
		search = ""
	}
	users, err := s.store.AdminUsers(r.Context(), s.now(), search, adminUserLimit)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "admin_users.html", view{
		"Tab": "users", "Users": users, "Search": search,
		"Truncated": len(users) == adminUserLimit, "Limit": adminUserLimit,
	})
}

// adminTarget lädt das Konto aus dem Pfad.
func (s *Server) adminTarget(w http.ResponseWriter, r *http.Request) (*store.User, bool) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return nil, false
	}
	u, err := s.store.UserByID(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return nil, false
	}
	if err != nil {
		s.serverError(w, r, err)
		return nil, false
	}
	return u, true
}

func (s *Server) adminUser(w http.ResponseWriter, r *http.Request, admin *store.User) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	ctx := r.Context()
	now := s.now()
	u, err := s.store.AdminUserByID(ctx, now, id)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	events, err := s.store.AdminEventsByUser(ctx, id)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	counts, err := s.store.MailCountsByUser(ctx, id, store.Day(now.AddDate(0, 0, -30)))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	pending, err := s.store.PendingEmail(ctx, id, now.Unix())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if pending == u.Email {
		pending = ""
	}
	s.render(w, r, http.StatusOK, "admin_user.html", view{
		"Tab": "users", "U": u, "Events": events, "Counts": counts, "PendingEmail": pending,
		"Self": u.ID == admin.ID, "TargetIsAdmin": s.ops.IsAdmin(&u.User), "QuotaUser": s.cfg.QuotaUser,
	})
}

func (s *Server) adminUserBlock(w http.ResponseWriter, r *http.Request, admin *store.User) {
	u, ok := s.adminTarget(w, r)
	if !ok {
		return
	}
	target := fmt.Sprintf("/admin/konten/%d", u.ID)
	if u.ID == admin.ID {
		s.flash(w, "err", "Das eigene Konto lässt sich nicht sperren.")
		http.Redirect(w, r, target, http.StatusSeeOther)
		return
	}
	ctx := r.Context()
	err := s.store.InTx(ctx, func(tx *store.Store) error {
		if err := tx.SetBlocked(ctx, u.ID, sql.NullInt64{Int64: s.now().Unix(), Valid: true}); err != nil {
			return err
		}
		return tx.DeleteUserSessions(ctx, u.ID, "")
	})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.adminDone(w, r, admin, "Konto gesperrt", userLabel(u),
		"Das Konto wurde gesperrt und abgemeldet. Seine Nachrichten an Dritte warten im Postausgang.", target)
}

func (s *Server) adminUserUnblock(w http.ResponseWriter, r *http.Request, admin *store.User) {
	u, ok := s.adminTarget(w, r)
	if !ok {
		return
	}
	if err := s.store.SetBlocked(r.Context(), u.ID, sql.NullInt64{}); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.wake()
	s.adminDone(w, r, admin, "Konto entsperrt", userLabel(u),
		"Die Sperre wurde aufgehoben. Wartende Nachrichten des Kontos werden wieder versendet.",
		fmt.Sprintf("/admin/konten/%d", u.ID))
}

func (s *Server) adminUserDelete(w http.ResponseWriter, r *http.Request, admin *store.User) {
	u, ok := s.adminTarget(w, r)
	if !ok {
		return
	}
	if u.ID == admin.ID {
		s.flash(w, "err", "Das eigene Konto löschen Sie unter «Konto».")
		http.Redirect(w, r, fmt.Sprintf("/admin/konten/%d", u.ID), http.StatusSeeOther)
		return
	}
	if err := s.store.DeleteUser(r.Context(), u.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.adminDone(w, r, admin, "Konto gelöscht", userLabel(u),
		"Das Konto "+u.Email+" wurde mit allen Aktionen gelöscht.", "/admin/konten")
}

// adminUserMails gibt angehaltene Nachrichten eines Kontos frei oder
// verwirft Nachrichten.
func (s *Server) adminUserMails(w http.ResponseWriter, r *http.Request, admin *store.User) {
	u, ok := s.adminTarget(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	var n int64
	var err error
	var action, msg string
	switch r.PostFormValue("action") {
	case "release":
		n, err = s.store.ReleaseHeld(ctx, u.ID)
		action, msg = "Angehaltene Nachrichten freigegeben", "Freigegeben: %s."
	case "discard":
		n, err = s.store.DiscardHeld(ctx, u.ID)
		action, msg = "Angehaltene Nachrichten verworfen", "Verworfen: %s."
	case "discard-all":
		n, err = s.store.DiscardUserMails(ctx, u.ID)
		action, msg = "Unversendete Nachrichten verworfen", "Verworfen: %s."
	default:
		s.errorPage(w, r, http.StatusBadRequest, "Unbekannte Aktion.")
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.wake()
	what := count(n, "Nachricht", "Nachrichten")
	s.adminDone(w, r, admin, action, userLabel(u)+": "+what,
		fmt.Sprintf(msg, what), adminBack(r, fmt.Sprintf("/admin/konten/%d", u.ID)))
}

func (s *Server) adminEventDelete(w http.ResponseWriter, r *http.Request, admin *store.User) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	ctx := r.Context()
	e, err := s.store.EventByID(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if err := s.store.DeleteEvent(ctx, id); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.adminDone(w, r, admin, "Aktion gelöscht", fmt.Sprintf("«%s» (Aktion %d, Konto %d)", e.Title, e.ID, e.UserID),
		"Die Aktion «"+e.Title+"» wurde gelöscht.", fmt.Sprintf("/admin/konten/%d", e.UserID))
}

// ----------------------------------------------------------------- Versand

func (s *Server) adminMail(w http.ResponseWriter, r *http.Request, _ *store.User) {
	ctx := r.Context()
	now := s.now()
	stats, err := s.store.Stats(ctx, now)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	held, err := s.store.HeldGroups(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	failed, err := s.store.FailedMails(ctx, adminListLimit)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	reports, err := s.store.AbuseReports(ctx, adminListLimit)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	paused, err := s.store.Flag(ctx, store.SettingMailPaused)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "admin_mail.html", view{
		"Tab": "mail", "Stats": stats, "Held": held, "Failed": failed, "Reports": reports,
		"MailPaused": paused, "QuotaUser": s.cfg.QuotaUser, "QuotaTotal": s.cfg.QuotaTotal,
	})
}

// adminHeldAll gibt alle angehaltenen Nachrichten frei oder verwirft sie.
func (s *Server) adminHeldAll(w http.ResponseWriter, r *http.Request, admin *store.User) {
	var n int64
	var err error
	var action, msg string
	switch r.PostFormValue("action") {
	case "release":
		n, err = s.store.ReleaseHeld(r.Context(), 0)
		action, msg = "Alle angehaltenen Nachrichten freigegeben", "Freigegeben: %s."
	case "discard":
		n, err = s.store.DiscardHeld(r.Context(), 0)
		action, msg = "Alle angehaltenen Nachrichten verworfen", "Verworfen: %s."
	default:
		s.errorPage(w, r, http.StatusBadRequest, "Unbekannte Aktion.")
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.wake()
	what := count(n, "Nachricht", "Nachrichten")
	s.adminDone(w, r, admin, action, what, fmt.Sprintf(msg, what), "/admin/versand")
}

// adminUnsuppress entfernt eine Adresse aus der Sperrliste. Die Liste
// selbst lässt sich nicht einsehen; sie enthält nur Hashwerte.
func (s *Server) adminUnsuppress(w http.ResponseWriter, r *http.Request, admin *store.User) {
	email, ok := normalizeEmail(r.PostFormValue("email"))
	if !ok {
		s.flash(w, "err", "Bitte geben Sie eine gültige E-Mail-Adresse an.")
		http.Redirect(w, r, "/admin/versand#sperrliste", http.StatusSeeOther)
		return
	}
	removed, err := s.store.Unsuppress(r.Context(), email)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if !removed {
		s.flash(w, "err", "Diese Adresse steht nicht auf der Sperrliste.")
		http.Redirect(w, r, "/admin/versand#sperrliste", http.StatusSeeOther)
		return
	}
	// Die Adresse wird nicht protokolliert, nur ihre Domain.
	domain := email[strings.LastIndexByte(email, '@')+1:]
	s.adminDone(w, r, admin, "Adresse von der Sperrliste entfernt", "Domain "+domain,
		"Die Adresse wurde von der Sperrliste entfernt und kann wieder eingeladen werden.", "/admin/versand#sperrliste")
}

// --------------------------------------------------------------- Protokoll

func (s *Server) adminLog(w http.ResponseWriter, r *http.Request, _ *store.User) {
	entries, err := s.store.AdminLog(r.Context(), adminUserLimit)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	alerts, err := s.store.Alerts(r.Context(), false, adminUserLimit)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "admin_log.html", view{
		"Tab": "log", "Entries": entries, "Alerts": alerts, "OpsDays": store.OpsRetentionDays,
	})
}
