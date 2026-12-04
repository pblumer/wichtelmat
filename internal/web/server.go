// Package web enthält die HTTP-Oberfläche.
package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/pblumer/wichtelmat/internal/draw"
	"github.com/pblumer/wichtelmat/internal/ops"
	"github.com/pblumer/wichtelmat/internal/store"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// Config sind die Einstellungen der Oberfläche.
type Config struct {
	AppName     string
	BaseURL     string // öffentliche Adresse ohne abschliessenden Schrägstrich
	ImprintFile string // optionale Textdatei mit dem Impressum
	TrustProxy  bool   // Client-Adresse aus X-Forwarded-For lesen

	// AdminEmails sind die Adressen mit Betreiberrechten. Sie gelten nur
	// für Konten, deren Adresse bestätigt ist. Leer: keine Betreiberseiten.
	AdminEmails []string
	// AlertSignupsPerHour: Ab so vielen Registrierungen pro Stunde wird der
	// Betreiber gewarnt. 0 schaltet die Warnung ab.
	AlertSignupsPerHour int
	// QuotaUser und QuotaTotal dienen nur der Anzeige; durchgesetzt werden
	// die Kontingente vom Mailversand.
	QuotaUser  int
	QuotaTotal int
	Version    string // Stand des Programms, für die Betreiberübersicht
}

// Server bündelt Abhängigkeiten der HTTP-Handler.
type Server struct {
	cfg     Config
	store   *store.Store
	wake    func() // stösst den Mailversand an
	ops     *ops.Notifier
	log     *slog.Logger
	pages   map[string]*template.Template
	limiter *limiter
	secure  bool
	now     func() time.Time
	intn    draw.Intn
	// dummyHash gleicht die Antwortzeit der Anmeldung für unbekannte
	// Adressen an jene für bekannte an.
	dummyHash []byte
}

const (
	bcryptCost      = 12
	sessionLifetime = 30 * 24 * time.Hour
	resetLifetime   = time.Hour
	verifyLifetime  = 48 * time.Hour
	maxBodyBytes    = 64 << 10
)

// New erstellt den Server. wake darf nil sein.
func New(cfg Config, st *store.Store, wake func(), log *slog.Logger) (*Server, error) {
	if wake == nil {
		wake = func() {}
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	s := &Server{
		cfg:     cfg,
		store:   st,
		wake:    wake,
		ops:     &ops.Notifier{AppName: cfg.AppName, BaseURL: cfg.BaseURL, AdminEmails: cfg.AdminEmails},
		log:     log,
		pages:   map[string]*template.Template{},
		limiter: newLimiter(),
		secure:  strings.HasPrefix(cfg.BaseURL, "https://"),
		now:     time.Now,
		intn:    draw.CryptoIntn,
	}
	hash, err := bcrypt.GenerateFromPassword([]byte("platzhalter-ohne-konto"), bcryptCost)
	if err != nil {
		return nil, err
	}
	s.dummyHash = hash

	funcs := template.FuncMap{
		"fmtDate":    fmtDate,
		"fmtTime":    func(ts int64) string { return time.Unix(ts, 0).Format("02.01.2006, 15:04 Uhr") },
		"fmtDay":     func(ts int64) string { return time.Unix(ts, 0).Format("02.01.2006") },
		"alertTitle": ops.AlertTitle,
		"kindLabel":  kindLabel,
		"holdLabel":  holdLabel,
		"count":      count[int],
	}
	entries, err := fs.Glob(templateFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	for _, path := range entries {
		name := strings.TrimPrefix(path, "templates/")
		if name == "layout.html" {
			continue
		}
		t, err := template.New(name).Funcs(funcs).ParseFS(templateFS, "templates/layout.html", path)
		if err != nil {
			return nil, err
		}
		s.pages[name] = t
	}
	return s, nil
}

// Handler liefert den vollständigen HTTP-Handler inklusive Schutzschichten.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /{$}", s.home)
	mux.HandleFunc("GET /hilfe", s.staticPage("help.html"))
	mux.HandleFunc("GET /datenschutz", s.staticPage("privacy.html"))
	mux.HandleFunc("GET /impressum", s.imprint)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })

	mux.HandleFunc("GET /start", s.startForm)
	mux.HandleFunc("POST /start", s.startSubmit)
	mux.HandleFunc("GET /anmelden", s.loginForm)
	mux.HandleFunc("POST /anmelden", s.loginSubmit)
	mux.HandleFunc("POST /abmelden", s.logout)
	mux.HandleFunc("GET /kennwort/vergessen", s.forgotForm)
	mux.HandleFunc("POST /kennwort/vergessen", s.forgotSubmit)
	mux.HandleFunc("GET /kennwort/neu/{token}", s.resetForm)
	mux.HandleFunc("POST /kennwort/neu/{token}", s.resetSubmit)

	mux.HandleFunc("GET /bestaetigen/{token}", s.verifyForm)
	mux.HandleFunc("POST /bestaetigen/{token}", s.verifySubmit)
	mux.HandleFunc("POST /konto/bestaetigung", s.requireUser(s.verifyResend))

	mux.HandleFunc("GET /konto", s.requireUser(s.account))
	mux.HandleFunc("POST /konto/profil", s.requireUser(s.accountProfile))
	mux.HandleFunc("POST /konto/kennwort", s.requireUser(s.accountPassword))
	mux.HandleFunc("POST /konto/loeschen", s.requireUser(s.accountDelete))

	mux.HandleFunc("GET /aktionen", s.requireUser(s.eventList))
	mux.HandleFunc("GET /aktionen/neu", s.requireUser(s.eventNewForm))
	mux.HandleFunc("POST /aktionen/neu", s.requireUser(s.eventNewSubmit))
	mux.HandleFunc("GET /aktionen/{id}", s.requireUser(s.eventShow))
	mux.HandleFunc("GET /aktionen/{id}/bearbeiten", s.requireUser(s.eventEditForm))
	mux.HandleFunc("POST /aktionen/{id}/bearbeiten", s.requireUser(s.eventEditSubmit))
	mux.HandleFunc("POST /aktionen/{id}/loeschen", s.requireUser(s.eventDelete))
	mux.HandleFunc("POST /aktionen/{id}/link-erneuern", s.requireUser(s.eventRenewLink))
	mux.HandleFunc("POST /aktionen/{id}/wichtel", s.requireUser(s.participantAdd))
	mux.HandleFunc("POST /aktionen/{id}/wichtel/{pid}/entfernen", s.requireUser(s.participantRemove))
	mux.HandleFunc("POST /aktionen/{id}/wichtel/{pid}/senden", s.requireUser(s.participantResend))
	mux.HandleFunc("POST /aktionen/{id}/ausnahmen", s.requireUser(s.exclusionAdd))
	mux.HandleFunc("POST /aktionen/{id}/ausnahmen/entfernen", s.requireUser(s.exclusionRemove))
	mux.HandleFunc("POST /aktionen/{id}/auslosen", s.requireUser(s.eventDraw))

	mux.HandleFunc("GET /w/{token}", s.participantShow)
	mux.HandleFunc("POST /w/{token}", s.participantSubmit)
	mux.HandleFunc("GET /mitmachen/{token}", s.signupForm)
	mux.HandleFunc("POST /mitmachen/{token}", s.signupSubmit)
	mux.HandleFunc("GET /melden/{token}", s.reportForm)
	mux.HandleFunc("POST /melden/{token}", s.reportSubmit)

	mux.HandleFunc("GET /admin", s.requireAdmin(s.adminHome))
	mux.HandleFunc("POST /admin/schalter", s.requireAdmin(s.adminSwitch))
	mux.HandleFunc("POST /admin/warnungen/{id}/quittieren", s.requireAdmin(s.adminAckAlert))
	mux.HandleFunc("GET /admin/konten", s.requireAdmin(s.adminUsers))
	mux.HandleFunc("GET /admin/konten/{id}", s.requireAdmin(s.adminUser))
	mux.HandleFunc("POST /admin/konten/{id}/sperren", s.requireAdmin(s.adminUserBlock))
	mux.HandleFunc("POST /admin/konten/{id}/entsperren", s.requireAdmin(s.adminUserUnblock))
	mux.HandleFunc("POST /admin/konten/{id}/loeschen", s.requireAdmin(s.adminUserDelete))
	mux.HandleFunc("POST /admin/konten/{id}/mails", s.requireAdmin(s.adminUserMails))
	mux.HandleFunc("POST /admin/aktionen/{id}/loeschen", s.requireAdmin(s.adminEventDelete))
	mux.HandleFunc("GET /admin/versand", s.requireAdmin(s.adminMail))
	mux.HandleFunc("POST /admin/versand/angehalten", s.requireAdmin(s.adminHeldAll))
	mux.HandleFunc("POST /admin/sperrliste/entfernen", s.requireAdmin(s.adminUnsuppress))
	mux.HandleFunc("GET /admin/protokoll", s.requireAdmin(s.adminLog))

	static, _ := fs.Sub(staticFS, "static")
	fileServer := http.StripPrefix("/static/", http.FileServerFS(static))
	mux.HandleFunc("GET /static/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
		fileServer.ServeHTTP(w, r)
	})

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.errorPage(w, r, http.StatusNotFound, "Diese Seite existiert nicht.")
	})

	// Schutz vor Cross-Site-Request-Forgery: Schreibende Anfragen fremder
	// Herkunft werden anhand von Sec-Fetch-Site bzw. Origin abgelehnt.
	var h http.Handler = http.NewCrossOriginProtection().Handler(routeRecorder(mux))
	h = s.withUser(h)
	h = s.securityHeaders(h)
	h = s.logging(h)
	return h
}

// ------------------------------------------------------------- Middleware

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// routeRecorder merkt sich das Routenmuster, das der Router gewählt hat.
// Innere Schichten arbeiten mit einer Kopie der Anfrage; ohne diesen
// Vermerk sähe das Protokoll das Muster nicht.
func routeRecorder(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Der Router vergleicht dekodierte Pfade: "/%61dmin" träfe "/admin".
		// Ein vorgeschalteter Proxy, der /admin zusätzlich schützt, vergleicht
		// je nach Version den kodierten Pfad und liesse eine solche Anfrage
		// ungeprüft durch. Betreiberseiten gibt es deshalb nur unter ihrer
		// kanonischen Schreibweise.
		if r.URL.RawPath != "" && strings.HasPrefix(r.URL.Path, "/admin") {
			http.NotFound(w, r)
			return
		}
		if route, ok := r.Context().Value(ctxRoute).(*string); ok {
			_, *route = mux.Handler(r)
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *Server) logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		route := ""
		r = r.WithContext(context.WithValue(r.Context(), ctxRoute, &route))
		defer func() {
			if rec := recover(); rec != nil {
				s.log.Error("Panik im Handler", "err", rec, "route", route)
				if sw.status == http.StatusOK {
					http.Error(sw, "Interner Fehler", http.StatusInternalServerError)
				}
			}
			// Protokolliert wird das Routenmuster statt des Pfads, damit
			// persönliche Zugangslinks nicht im Protokoll landen.
			if route == "" {
				route = r.Method + " (unbekannt)"
			}
			if route != "GET /healthz" && route != "GET /static/" {
				s.log.Info("Anfrage", "route", route, "status", sw.status,
					"dauer_ms", time.Since(start).Milliseconds())
			}
		}()
		next.ServeHTTP(sw, r)
	})
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy",
			"default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self' data:; "+
				"form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		// same-origin: Zugangslinks gelangen nie als Referrer an Dritte.
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		if s.secure {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		if r.Method == http.MethodPost {
			r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}

type ctxKey int

const (
	ctxUser ctxKey = iota
	ctxSession
	ctxRoute
)

func (s *Server) sessionCookieName() string {
	if s.secure {
		return "__Host-wm_session"
	}
	return "wm_session"
}

// withUser löst das Sitzungs-Cookie auf und legt das Konto im Kontext ab.
func (s *Server) withUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie(s.sessionCookieName()); err == nil && c.Value != "" {
			hash := hashToken(c.Value)
			u, err := s.store.UserBySession(r.Context(), hash, s.now().Unix())
			if err == nil {
				ctx := context.WithValue(r.Context(), ctxUser, u)
				ctx = context.WithValue(ctx, ctxSession, hash)
				r = r.WithContext(ctx)
			} else if !errors.Is(err, store.ErrNotFound) {
				s.log.Error("Sitzung lesen", "err", err)
			}
		}
		next.ServeHTTP(w, r)
	})
}

func currentUser(r *http.Request) *store.User {
	u, _ := r.Context().Value(ctxUser).(*store.User)
	return u
}

func currentSession(r *http.Request) string {
	h, _ := r.Context().Value(ctxSession).(string)
	return h
}

func (s *Server) requireUser(h func(http.ResponseWriter, *http.Request, *store.User)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u := currentUser(r)
		if u == nil {
			s.flash(w, "err", "Bitte melden Sie sich an.")
			http.Redirect(w, r, "/anmelden", http.StatusSeeOther)
			return
		}
		h(w, r, u)
	}
}

// requireAdmin lässt nur Konten mit Betreiberrechten zu. Alle anderen
// erhalten dieselbe Antwort wie für eine nicht existierende Seite.
func (s *Server) requireAdmin(h func(http.ResponseWriter, *http.Request, *store.User)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u := currentUser(r)
		if !s.ops.IsAdmin(u) {
			s.errorPage(w, r, http.StatusNotFound, "Diese Seite existiert nicht.")
			return
		}
		h(w, r, u)
	}
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request, userID int64) error {
	token := newToken()
	now := s.now()
	if err := s.store.CreateSession(r.Context(), hashToken(token), userID, now.Add(sessionLifetime).Unix()); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name: s.sessionCookieName(), Value: token, Path: "/",
		MaxAge: int(sessionLifetime.Seconds()), HttpOnly: true, Secure: s.secure,
		SameSite: http.SameSiteLaxMode,
	})
	return nil
}

func (s *Server) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: s.sessionCookieName(), Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode,
	})
}

// ------------------------------------------------------------- Darstellung

const flashCookie = "wm_flash"

// flash hinterlegt eine Meldung für die nächste Seite. kind: "ok" oder "err".
func (s *Server) flash(w http.ResponseWriter, kind, msg string) {
	http.SetCookie(w, &http.Cookie{
		Name: flashCookie, Value: kind + "." + base64.RawURLEncoding.EncodeToString([]byte(msg)),
		Path: "/", MaxAge: 60, HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode,
	})
}

type flashMsg struct{ Kind, Text string }

func (s *Server) takeFlash(w http.ResponseWriter, r *http.Request) *flashMsg {
	c, err := r.Cookie(flashCookie)
	if err != nil {
		return nil
	}
	http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode})
	kind, enc, ok := strings.Cut(c.Value, ".")
	if !ok || (kind != "ok" && kind != "err") {
		return nil
	}
	text, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return nil
	}
	return &flashMsg{Kind: kind, Text: string(text)}
}

type view map[string]any

func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, page string, data view) {
	t, ok := s.pages[page]
	if !ok {
		s.log.Error("Vorlage fehlt", "page", page)
		http.Error(w, "Interner Fehler", http.StatusInternalServerError)
		return
	}
	if data == nil {
		data = view{}
	}
	u := currentUser(r)
	data["AppName"] = s.cfg.AppName
	data["User"] = u
	data["IsAdmin"] = s.ops.IsAdmin(u)
	// Auf der Bestätigungsseite selbst wäre der Hinweis irreführend.
	data["Unverified"] = u != nil && !u.Verified() && page != "verify.html"
	data["Flash"] = s.takeFlash(w, r)
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout", data); err != nil {
		s.log.Error("Vorlage ausführen", "page", page, "err", err)
		http.Error(w, "Interner Fehler", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	w.Write(buf.Bytes())
}

func (s *Server) errorPage(w http.ResponseWriter, r *http.Request, status int, msg string) {
	s.render(w, r, status, "error.html", view{"Status": status, "Message": msg})
}

func (s *Server) serverError(w http.ResponseWriter, r *http.Request, err error) {
	s.log.Error("Interner Fehler", "route", r.Pattern, "err", err)
	s.errorPage(w, r, http.StatusInternalServerError,
		"Die Anfrage konnte nicht verarbeitet werden. Bitte versuchen Sie es später erneut.")
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	s.errorPage(w, r, http.StatusNotFound, "Diese Seite existiert nicht oder nicht mehr.")
}

func (s *Server) tooMany(w http.ResponseWriter, r *http.Request) {
	s.errorPage(w, r, http.StatusTooManyRequests,
		"Zu viele Anfragen in kurzer Zeit. Bitte warten Sie einige Minuten und versuchen Sie es erneut.")
}

func (s *Server) staticPage(page string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.render(w, r, http.StatusOK, page, view{
			"AfterDrawDays": store.RetentionAfterDrawDays,
			"InactiveDays":  store.RetentionInactiveDays,
			"OpsDays":       store.OpsRetentionDays,
			"VerifyDays":    store.VerifyGraceDays,
			"QuotaUser":     s.cfg.QuotaUser,
		})
	}
}

func fmtDate(iso string) string {
	t, err := time.Parse("2006-01-02", iso)
	if err != nil {
		return iso
	}
	return t.Format("02.01.2006")
}

// ---------------------------------------------------------------- Helfer

// userError ist eine Meldung, die der Person angezeigt werden darf.
type userError string

func (e userError) Error() string { return string(e) }

func newToken() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("web: Zufallsquelle nicht verfügbar: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func pathID(r *http.Request, name string) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	return id, err == nil && id > 0
}

func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustProxy {
		// Der letzte Eintrag stammt vom eigenen Reverse-Proxy und ist
		// damit nicht vom Client fälschbar.
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			return strings.TrimSpace(parts[len(parts)-1])
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// limiter begrenzt Aktionen je Schlüssel in einem gleitenden Zeitfenster.
// Der Zustand liegt im Arbeitsspeicher und gilt pro Prozess.
type limiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

func newLimiter() *limiter { return &limiter{hits: map[string][]time.Time{}} }

func (l *limiter) allow(key string, max int, window time.Duration, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.hits) > 50000 {
		// Speicher begrenzen; im Zweifel werden Zähler verworfen.
		l.hits = map[string][]time.Time{}
	}
	cutoff := now.Add(-window)
	kept := l.hits[key][:0]
	for _, t := range l.hits[key] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= max {
		l.hits[key] = kept
		return false
	}
	l.hits[key] = append(kept, now)
	return true
}
