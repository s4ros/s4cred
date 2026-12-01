package httpapi

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"errors"
	"html/template"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/s4ros/s4cred/internal/blob"
	"github.com/s4ros/s4cred/internal/store"
)

//go:embed admin.html
var adminTemplateSource string

var adminTemplates = template.Must(template.New("admin").Funcs(template.FuncMap{
	"statArgs": statArgs,
}).Parse(adminTemplateSource))

// AdminConfig holds the operator login. Empty fields leave the admin routes disabled.
type AdminConfig struct {
	Username string
	Password string
}

type adminCopy struct {
	Title, Lead, Username, Password, SignIn, Error string
	DashboardTitle, DashboardLead                  string
	Today, Seven, Thirty, Month                    string
	Hour, Day, Week, Open, WithPassword            string
	Active, ActiveNotes, ActiveBytes               string
	Daily, UTCNote, Logout                         string
}

var adminEnglish = adminCopy{
	Title: "Admin", Lead: "Counts of created secrets. Note contents stay out of this page.",
	Username: "Username", Password: "Password", SignIn: "Sign in",
	Error:          "The username or password is incorrect.",
	DashboardTitle: "Created secrets", DashboardLead: "How many secrets were created, and of which kind.",
	Today: "Today", Seven: "Last 7 days", Thirty: "Last 30 days", Month: "This month",
	Hour: "1 hour", Day: "24 hours", Week: "7 days", Open: "No password", WithPassword: "Password",
	Active: "Active now", ActiveNotes: "Notes", ActiveBytes: "Ciphertext bytes",
	Daily: "Daily totals", UTCNote: "Days are UTC. This page stores counts only.", Logout: "Log out",
}

var adminPolish = adminCopy{
	Title: "Panel operatora", Lead: "Liczby utworzonych sekretów. Treść notatek nie pojawia się na tej stronie.",
	Username: "Login", Password: "Hasło", SignIn: "Zaloguj",
	Error:          "Login lub hasło jest nieprawidłowe.",
	DashboardTitle: "Utworzone sekrety", DashboardLead: "Ile sekretów powstało i jakiego były rodzaju.",
	Today: "Dzisiaj", Seven: "Ostatnie 7 dni", Thirty: "Ostatnie 30 dni", Month: "Bieżący miesiąc",
	Hour: "1 godzina", Day: "24 godziny", Week: "7 dni", Open: "Bez hasła", WithPassword: "Z hasłem",
	Active: "Aktywne teraz", ActiveNotes: "Notatki", ActiveBytes: "Bajty szyfrogramu",
	Daily: "Sumy dzienne", UTCNote: "Dni są liczone w UTC. Ta strona pokazuje tylko liczby.", Logout: "Wyloguj",
}

type adminView struct {
	Lang  string
	Text  adminCopy
	Error bool
	Stats store.CreationStats
	Scale int64
}

type statView struct {
	Label, Hour, DayLabel, Week, Open, WithPassword string
	Counts                                          store.CreationCounts
}

func statArgs(text adminCopy, label string, counts store.CreationCounts) statView {
	return statView{
		Label: label, Hour: text.Hour, DayLabel: text.Day, Week: text.Week,
		Open: text.Open, WithPassword: text.WithPassword, Counts: counts,
	}
}

func newServer(s *store.Store, blobs *blob.Dir, origin string, assets fs.FS, admin AdminConfig) *Server {
	return &Server{
		store:        s,
		blobs:        blobs,
		origin:       origin,
		assets:       assets,
		adminUser:    admin.Username,
		adminPass:    admin.Password,
		secureCookie: strings.HasPrefix(origin, "https://"),
		sessions:     map[string]struct{}{},
		failures:     map[string][]time.Time{},
		adminTmpl:    adminTemplates,
	}
}

func (s *Server) originAllowed(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	return len(origins) == 1 && origins[0] == s.origin
}

func (s *Server) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Server) handleAdmin(w http.ResponseWriter, r *http.Request) {
	if s.adminUser == "" || s.adminPass == "" {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	// Note pages stay no-referrer so a short code cannot leak. Admin pages contain no
	// secrets. same-origin lets a browser form send this origin; no-referrer makes Chrome
	// submit Origin: null and the login check would reject every real browser.
	w.Header().Set("Referrer-Policy", "same-origin")
	switch {
	case r.URL.Path == "/admin/login" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		s.adminLoginPage(w, r, false)
	case r.URL.Path == "/admin/login" && r.Method == http.MethodPost:
		s.adminLogin(w, r)
	case r.URL.Path == "/admin" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		s.adminDashboard(w, r)
	case r.URL.Path == "/admin/logout" && r.Method == http.MethodPost:
		s.adminLogout(w, r)
	default:
		writeError(w, http.StatusNotFound, "not_found")
	}
}

func (s *Server) adminLoginPage(w http.ResponseWriter, r *http.Request, failed bool) {
	view := s.adminView(w, r)
	view.Error = failed
	if !failed && s.authenticated(r) {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
		return
	}
	status := http.StatusOK
	if failed {
		status = http.StatusUnauthorized
	}
	s.writeAdmin(w, r, status, "login", view)
}

func (s *Server) adminLogin(w http.ResponseWriter, r *http.Request) {
	if !s.originAllowed(r) {
		writeError(w, http.StatusForbidden, "origin_forbidden")
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/x-www-form-urlencoded" {
		writeError(w, http.StatusBadRequest, "invalid_note")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "too_large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_note")
		return
	}
	matched := credentialsMatch(r.PostForm.Get("username"), r.PostForm.Get("password"), s.adminUser, s.adminPass)
	if s.rejectLogin(clientIP(r), matched) {
		s.adminLoginPage(w, r, true)
		return
	}
	token, err := newSessionToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error")
		return
	}
	s.sessionMu.Lock()
	s.sessions[token] = struct{}{}
	s.sessionMu.Unlock()
	http.SetCookie(w, s.sessionCookie(token, 0))
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) adminLogout(w http.ResponseWriter, r *http.Request) {
	if !s.originAllowed(r) {
		writeError(w, http.StatusForbidden, "origin_forbidden")
		return
	}
	if cookie, err := r.Cookie("s4cred_admin"); err == nil {
		s.sessionMu.Lock()
		delete(s.sessions, cookie.Value)
		s.sessionMu.Unlock()
	}
	http.SetCookie(w, s.sessionCookie("", -1))
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
}

func (s *Server) adminDashboard(w http.ResponseWriter, r *http.Request) {
	view := s.adminView(w, r)
	if !s.authenticated(r) {
		http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
		return
	}
	stats, err := s.store.CreationStats(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error")
		return
	}
	view.Stats = stats
	view.Scale = 1
	for _, day := range stats.Days {
		if day.Total > view.Scale {
			view.Scale = day.Total
		}
	}
	s.writeAdmin(w, r, http.StatusOK, "dashboard", view)
}

func (s *Server) adminView(w http.ResponseWriter, r *http.Request) adminView {
	lang := s.adminLang(w, r)
	text := adminEnglish
	if lang == "pl" {
		text = adminPolish
	}
	return adminView{Lang: lang, Text: text}
}

func (s *Server) adminLang(w http.ResponseWriter, r *http.Request) string {
	if query := r.URL.Query().Get("lang"); query == "pl" || query == "en" {
		http.SetCookie(w, &http.Cookie{
			Name:     "s4cred_admin_lang",
			Value:    query,
			Path:     "/admin",
			MaxAge:   365 * 24 * 3600,
			HttpOnly: true,
			Secure:   s.secureCookie,
			SameSite: http.SameSiteStrictMode,
		})
		return query
	}
	if cookie, err := r.Cookie("s4cred_admin_lang"); err == nil && (cookie.Value == "pl" || cookie.Value == "en") {
		return cookie.Value
	}
	return matchAccept(r.Header.Get("Accept-Language"))
}

func matchAccept(header string) string {
	for _, part := range strings.Split(header, ",") {
		tag := strings.TrimSpace(part)
		if i := strings.IndexByte(tag, ';'); i >= 0 {
			tag = tag[:i]
		}
		tag = strings.ToLower(strings.TrimSpace(tag))
		if strings.HasPrefix(tag, "pl") {
			return "pl"
		}
		if strings.HasPrefix(tag, "en") {
			return "en"
		}
	}
	return "en"
}

func (s *Server) writeAdmin(w http.ResponseWriter, r *http.Request, status int, name string, data any) {
	var buf bytes.Buffer
	if err := s.adminTmpl.ExecuteTemplate(&buf, name, data); err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Method == http.MethodHead {
		w.WriteHeader(status)
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) authenticated(r *http.Request) bool {
	cookie, err := r.Cookie("s4cred_admin")
	if err != nil || cookie.Value == "" {
		return false
	}
	s.sessionMu.Lock()
	_, ok := s.sessions[cookie.Value]
	s.sessionMu.Unlock()
	return ok
}

func (s *Server) sessionCookie(value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     "s4cred_admin",
		Value:    value,
		Path:     "/admin",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   s.secureCookie,
		SameSite: http.SameSiteStrictMode,
	}
}

func credentialsMatch(user, pass, wantUser, wantPass string) bool {
	userOK := digestEqual(user, wantUser)
	passOK := digestEqual(pass, wantPass)
	return userOK&passOK == 1
}

func digestEqual(got, want string) int {
	sumGot := sha256.Sum256([]byte(got))
	sumWant := sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(sumGot[:], sumWant[:])
}

func (s *Server) rejectLogin(ip string, credentialsOK bool) bool {
	s.failureMu.Lock()
	defer s.failureMu.Unlock()
	cutoff := s.clock().Add(-15 * time.Minute)
	kept := s.failures[ip][:0]
	for _, ts := range s.failures[ip] {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	denied := len(kept) >= 5 || !credentialsOK
	if !credentialsOK && len(kept) < 5 {
		kept = append(kept, s.clock())
	}
	if len(kept) == 0 {
		delete(s.failures, ip)
	} else {
		s.failures[ip] = kept
	}
	return denied
}

func newSessionToken() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || host == "" {
		if r.RemoteAddr == "" {
			return "-"
		}
		return r.RemoteAddr
	}
	return host
}
