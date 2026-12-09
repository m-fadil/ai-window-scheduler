// Package web serves the operator UI and JSON-free HTML endpoints. Pages are
// plain server-rendered forms; htmx only polls status fragments.
package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"awsched/internal/engine"
	"awsched/internal/provider"
	"awsched/internal/schedule"
	"awsched/internal/store"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

const (
	cookieName   = "awsched_session"
	sessionTTL   = 12 * time.Hour
	maxFormBytes = 512 * 1024
)

type Server struct {
	E     *engine.Engine
	St    *store.Store
	Ctx   context.Context // lifetime of background manual runs
	token []byte
	key   []byte
	tpl   *template.Template

	failMu   sync.Mutex
	failures []time.Time
}

// New builds the server. token is the admin secret; key signs session cookies.
func New(ctx context.Context, e *engine.Engine, token string, key []byte) (*Server, error) {
	if len(token) < 16 {
		return nil, errors.New("admin token must be at least 16 characters")
	}
	s := &Server{E: e, St: e.Store, Ctx: ctx, token: []byte(token), key: key}
	funcs := template.FuncMap{
		"when":  s.when,
		"badge": badgeClass,
		"join":  strings.Join,
	}
	t, err := template.New("").Funcs(funcs).ParseFS(templateFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	s.tpl = t
	return s, nil
}

// Handler returns the full HTTP handler tree.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("POST /login", s.loginSubmit)
	mux.HandleFunc("POST /logout", s.logout)

	auth := func(path string, h http.HandlerFunc) { mux.Handle(path, s.requireAuth(h)) }
	auth("GET /{$}", s.dashboard)
	auth("GET /fragments/accounts", s.accountsFragment)
	auth("GET /accounts/new", s.newAccountPage)
	auth("POST /accounts", s.createAccount)
	auth("GET /accounts/{id}", s.accountPage)
	auth("POST /accounts/{id}/update", s.updateAccount)
	auth("POST /accounts/{id}/toggle", s.toggleAccount)
	auth("POST /accounts/{id}/delete", s.deleteAccount)
	auth("POST /accounts/{id}/run", s.runAccount)
	auth("POST /accounts/{id}/check", s.checkAccount)
	auth("POST /accounts/{id}/auth", s.pasteAuth)
	auth("GET /accounts/{id}/login", s.loginPanel)
	auth("POST /accounts/{id}/login/start", s.loginStart)
	auth("POST /accounts/{id}/login/send", s.loginSend)
	auth("POST /accounts/{id}/login/cancel", s.loginCancel)
	auth("GET /settings", s.settingsPage)
	auth("POST /settings", s.settingsSave)
	return s.headers(mux)
}

// ---- middleware ----

func (s *Server) headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		// Not "no-referrer": that makes browsers send "Origin: null" on
		// same-origin form posts, which the CSRF check below must refuse.
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if !sameOrigin(r) {
				http.Error(w, "cross-origin request refused", http.StatusForbidden)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
		}
		next.ServeHTTP(w, r)
	})
}

// sameOrigin is a CSRF guard on top of the SameSite=Strict session cookie.
func sameOrigin(r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" {
		u, err := url.Parse(o)
		return err == nil && u.Host == r.Host
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" {
		return site == "same-origin" || site == "none"
	}
	return true
}

func (s *Server) sign(exp int64) string {
	msg := strconv.FormatInt(exp, 10)
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(msg))
	return msg + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Server) validSession(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	expStr, _, ok := strings.Cut(c.Value, ".")
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if !ok || err != nil || time.Now().Unix() > exp {
		return false
	}
	return hmac.Equal([]byte(c.Value), []byte(s.sign(exp)))
}

func (s *Server) requireAuth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.validSession(r) {
			next(w, r)
			return
		}
		if r.Header.Get("HX-Request") != "" {
			w.Header().Set("HX-Redirect", "/login")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	})
}

// tooManyFailures allows 10 failed logins per minute across all clients.
func (s *Server) tooManyFailures() bool {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	cutoff := time.Now().Add(-time.Minute)
	kept := s.failures[:0]
	for _, t := range s.failures {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	s.failures = kept
	return len(kept) >= 10
}

func (s *Server) noteFailure() {
	s.failMu.Lock()
	s.failures = append(s.failures, time.Now())
	s.failMu.Unlock()
}

// ---- rendering ----

type page struct {
	Title    string
	Msg      string
	Err      string
	Data     any
	LoggedIn bool
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, name, title string, data any) {
	q := r.URL.Query()
	p := page{Title: title, Msg: q.Get("msg"), Err: q.Get("err"), Data: data, LoggedIn: name != "login"}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tpl.ExecuteTemplate(w, name, p); err != nil {
		http.Error(w, "render error", http.StatusInternalServerError)
	}
}

func (s *Server) fragment(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tpl.ExecuteTemplate(w, name, data); err != nil {
		http.Error(w, "render error", http.StatusInternalServerError)
	}
}

func redirect(w http.ResponseWriter, r *http.Request, path, msg, errMsg string) {
	q := url.Values{}
	if msg != "" {
		q.Set("msg", msg)
	}
	if errMsg != "" {
		q.Set("err", errMsg)
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

func (s *Server) when(v string) string {
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return "—"
	}
	return t.In(s.E.Config().Loc).Format("02 Jan 15:04:05")
}

func badgeClass(b string) string {
	switch b {
	case "connected":
		return "ok"
	case "running", "unverified":
		return "info"
	case "disabled":
		return "muted"
	}
	return "bad"
}

// ---- views ----

type AccountView struct {
	store.Account
	State       store.State
	Badge       string
	Problem     string
	CanLogin    bool
	PasteHelp   string
	PasteFile   string
	Credentials string // short, never the secret itself
}

var pasteHelp = map[string]string{
	"codex":  "Paste the contents of auth.json from a dedicated Codex login.",
	"claude": "Paste the contents of .credentials.json from a dedicated Claude login.",
	"omp":    "Paste NAME=value lines, for example COMMAND_CODE_API_KEY=... (any *_API_KEY, *_TOKEN, *_KEY or *_PAT).",
}

func (s *Server) view(a store.Account, st store.State) AccountView {
	spec, _ := provider.Get(a.Provider)
	c := s.E.Config()
	now := s.E.Now()
	v := AccountView{Account: a, State: st, CanLogin: spec != nil && spec.LoginCmd != nil, PasteHelp: pasteHelp[a.Provider]}
	if spec != nil {
		v.PasteFile = baseName(spec.AuthPath("x"))
		v.Credentials = "present"
		if p := spec.AuthProblem(s.E.AccountDir(a.ID)); p != "" {
			v.Credentials = p
		}
	}
	v.Problem = engine.AccountProblem(a, st, c, s.E.DataDir, now)
	switch {
	case !a.Enabled:
		v.Badge = "disabled"
	case v.Credentials != "present":
		v.Badge = "needs login"
	case st.Running():
		v.Badge = "running"
	case v.Problem != "":
		v.Badge = "failing"
	case st.LastSuccessSlot == "" && st.LastRunAt == "":
		v.Badge = "unverified"
	default:
		v.Badge = "connected"
	}
	return v
}

func baseName(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

type dashboardData struct {
	Accounts []AccountView
	Next     string
	Times    string
	TZ       string
	Warning  string
}

func (s *Server) dashboardData() (dashboardData, error) {
	accounts, err := s.St.ListAccounts()
	if err != nil {
		return dashboardData{}, err
	}
	states, err := s.St.ListStates()
	if err != nil {
		return dashboardData{}, err
	}
	byID := map[string]store.State{}
	for _, st := range states {
		byID[st.AccountID] = st
	}
	c := s.E.Config()
	d := dashboardData{Times: schedule.Label(c.Clock), TZ: c.Loc.String()}
	if next := schedule.Next(s.E.Now(), c.Loc, c.Clock); !next.IsZero() {
		d.Next = next.Format("02 Jan 15:04")
	}
	enabled := 0
	for _, a := range accounts {
		if a.Enabled {
			enabled++
		}
		d.Accounts = append(d.Accounts, s.view(a, byID[a.ID]))
	}
	// Worst case every batch of Concurrency accounts takes a full timeout.
	batches := (enabled + c.Concurrency - 1) / c.Concurrency
	if batches > 1 && batches*c.Timeout > c.CatchUp {
		d.Warning = fmt.Sprintf("%d accounts with concurrency %d: in the worst case the last batch starts after the %ds catch-up window. Raise concurrency.", enabled, c.Concurrency, c.CatchUp)
	}
	return d, nil
}

// ---- auth handlers ----

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	problems, _, err := engine.Health(s.St, s.E.DataDir, s.E.Config(), s.E.Now())
	if err != nil || len(problems) > 0 {
		http.Error(w, "unhealthy", http.StatusServiceUnavailable)
		return
	}
	fmt.Fprint(w, "ok")
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "login", "Sign in", nil)
}

func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	if s.tooManyFailures() {
		redirect(w, r, "/login", "", "Too many attempts; wait a minute.")
		return
	}
	got := []byte(r.FormValue("token"))
	if subtle.ConstantTimeCompare(got, s.token) != 1 {
		s.noteFailure()
		time.Sleep(time.Second)
		redirect(w, r, "/login", "", "Wrong token.")
		return
	}
	exp := time.Now().Add(sessionTTL)
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: s.sign(exp.Unix()), Path: "/", Expires: exp,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// NewKey returns random bytes for cookie signing.
func NewKey() []byte {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

// ---- dashboard and accounts ----

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	d, err := s.dashboardData()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, "dashboard", "Accounts", d)
}

func (s *Server) accountsFragment(w http.ResponseWriter, r *http.Request) {
	d, err := s.dashboardData()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.fragment(w, "accounts_table", d)
}

type newAccountData struct {
	Providers []string
	Defaults  map[string]string
	Effort    string
}

func (s *Server) newAccountPage(w http.ResponseWriter, r *http.Request) {
	d := newAccountData{Providers: provider.Names(), Defaults: map[string]string{}, Effort: s.E.Config().Effort}
	for _, n := range d.Providers {
		spec, _ := provider.Get(n)
		d.Defaults[n] = spec.DefaultModel
	}
	s.render(w, r, "account_new", "New account", d)
}

func (s *Server) createAccount(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.FormValue("id"))
	spec, ok := provider.Get(r.FormValue("provider"))
	if !ok {
		redirect(w, r, "/accounts/new", "", "Unknown provider.")
		return
	}
	model := strings.TrimSpace(r.FormValue("model"))
	if model == "" {
		model = spec.DefaultModel
	}
	effort := strings.TrimSpace(r.FormValue("effort"))
	if effort == "" {
		effort = s.E.Config().Effort
	}
	a := store.Account{ID: id, Provider: spec.Name, Model: model, Effort: effort,
		Prompt: strings.TrimSpace(r.FormValue("prompt")), Enabled: true}
	if err := s.St.CreateAccount(a); err != nil {
		redirect(w, r, "/accounts/new", "", err.Error())
		return
	}
	if err := provider.PrepareDir(spec, s.E.AccountDir(id)); err != nil {
		redirect(w, r, "/accounts/"+id, "", "Account created but its directory failed: "+err.Error())
		return
	}
	redirect(w, r, "/accounts/"+id, "Account created. Add credentials below.", "")
}

type accountData struct {
	AccountView
	Runs    []store.Run
	Next    string
	Login   loginData
	Native  string
	Efforts []string
}

func (s *Server) account(w http.ResponseWriter, r *http.Request) (store.Account, store.State, bool) {
	id := r.PathValue("id")
	a, err := s.St.GetAccount(id)
	if err != nil {
		http.NotFound(w, r)
		return a, store.State{}, false
	}
	st, err := s.St.GetState(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return a, st, false
	}
	return a, st, true
}

func (s *Server) accountPage(w http.ResponseWriter, r *http.Request) {
	a, st, ok := s.account(w, r)
	if !ok {
		return
	}
	runs, _ := s.St.ListRuns(a.ID, 30)
	c := s.E.Config()
	d := accountData{AccountView: s.view(a, st), Runs: runs, Login: s.loginData(a.ID)}
	if next := schedule.Next(s.E.Now(), c.Loc, c.Clock); !next.IsZero() {
		d.Next = next.Format("02 Jan 15:04")
	}
	s.render(w, r, "account", a.ID, d)
}

func (s *Server) updateAccount(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.account(w, r)
	if !ok {
		return
	}
	a.Model = strings.TrimSpace(r.FormValue("model"))
	a.Effort = strings.TrimSpace(r.FormValue("effort"))
	a.Prompt = strings.TrimSpace(r.FormValue("prompt"))
	if a.Model == "" || a.Effort == "" {
		redirect(w, r, "/accounts/"+a.ID, "", "Model and effort are required.")
		return
	}
	if err := s.St.UpdateAccount(a); err != nil {
		redirect(w, r, "/accounts/"+a.ID, "", err.Error())
		return
	}
	redirect(w, r, "/accounts/"+a.ID, "Saved.", "")
}

func (s *Server) toggleAccount(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.account(w, r)
	if !ok {
		return
	}
	a.Enabled = !a.Enabled
	if err := s.St.UpdateAccount(a); err != nil {
		redirect(w, r, "/accounts/"+a.ID, "", err.Error())
		return
	}
	s.E.Wake()
	redirect(w, r, "/accounts/"+a.ID, map[bool]string{true: "Enabled.", false: "Disabled."}[a.Enabled], "")
}

func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.account(w, r)
	if !ok {
		return
	}
	s.E.Logins.Cancel(a.ID)
	if err := s.St.DeleteAccount(a.ID); err != nil {
		redirect(w, r, "/accounts/"+a.ID, "", err.Error())
		return
	}
	msg := "Account removed; credential files kept on disk."
	if r.FormValue("remove_files") == "on" {
		if err := s.E.RemoveAccountFiles(a.ID); err != nil {
			msg = "Account removed; deleting its files failed: " + err.Error()
		} else {
			msg = "Account and credential files removed."
		}
	}
	redirect(w, r, "/", msg, "")
}

func (s *Server) runAccount(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.account(w, r)
	if !ok {
		return
	}
	// A manual run takes a real request; it can outlive this HTTP request.
	go s.E.Step(s.Ctx, a.ID, true)
	redirect(w, r, "/accounts/"+a.ID, "Request started; it uses quota. Results appear in history.", "")
}

func (s *Server) checkAccount(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.account(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if _, err := s.E.CheckNative(ctx, a.ID); err != nil {
		redirect(w, r, "/accounts/"+a.ID, "", err.Error())
		return
	}
	redirect(w, r, "/accounts/"+a.ID, "Status checked (no quota used).", "")
}

func (s *Server) pasteAuth(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.account(w, r)
	if !ok {
		return
	}
	spec, _ := provider.Get(a.Provider)
	content := strings.TrimSpace(r.FormValue("content"))
	if err := provider.WriteAuth(spec, s.E.AccountDir(a.ID), []byte(content+"\n")); err != nil {
		redirect(w, r, "/accounts/"+a.ID, "", "Credentials rejected: "+err.Error())
		return
	}
	s.E.Wake()
	redirect(w, r, "/accounts/"+a.ID, "Credentials saved.", "")
}

// ---- login flow ----

var urlPattern = regexp.MustCompile(`https://[^\s"'<>]+`)

type loginData struct {
	ID       string
	Found    bool
	Active   bool
	Output   string
	Exit     string
	URL      string
	CanLogin bool
}

func (s *Server) loginData(id string) loginData {
	d := loginData{ID: id}
	a, err := s.St.GetAccount(id)
	if err == nil {
		spec, _ := provider.Get(a.Provider)
		d.CanLogin = spec != nil && spec.LoginCmd != nil
	}
	d.Output, d.Active, d.Exit, d.Found = s.E.Logins.Status(id)
	if m := urlPattern.FindString(d.Output); m != "" {
		d.URL = m
	}
	return d
}

func (s *Server) loginPanel(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.account(w, r)
	if !ok {
		return
	}
	s.fragment(w, "login_panel", s.loginData(a.ID))
}

func (s *Server) loginStart(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.account(w, r)
	if !ok {
		return
	}
	spec, _ := provider.Get(a.Provider)
	if spec.LoginCmd == nil {
		redirect(w, r, "/accounts/"+a.ID, "", "This provider cannot log in from here; paste credentials instead.")
		return
	}
	dir := s.E.AccountDir(a.ID)
	if err := provider.PrepareDir(spec, dir); err != nil {
		redirect(w, r, "/accounts/"+a.ID, "", err.Error())
		return
	}
	if err := s.E.Logins.Start(a.ID, spec.LoginCmd, provider.Environ(spec, dir), provider.Home(dir)); err != nil {
		redirect(w, r, "/accounts/"+a.ID, "", "Cannot start login: "+err.Error())
		return
	}
	redirect(w, r, "/accounts/"+a.ID, "Login started: open the link below and finish in your browser.", "")
}

func (s *Server) loginSend(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.account(w, r)
	if !ok {
		return
	}
	line := strings.TrimSpace(r.FormValue("line"))
	if err := s.E.Logins.Send(a.ID, line); err != nil {
		redirect(w, r, "/accounts/"+a.ID, "", err.Error())
		return
	}
	redirect(w, r, "/accounts/"+a.ID, "Sent.", "")
}

func (s *Server) loginCancel(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.account(w, r)
	if !ok {
		return
	}
	s.E.Logins.Cancel(a.ID)
	redirect(w, r, "/accounts/"+a.ID, "Login cancelled.", "")
}

// ---- settings ----

func (s *Server) settingsPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "settings", "Settings", s.E.Config().Settings)
}

func (s *Server) settingsSave(w http.ResponseWriter, r *http.Request) {
	var badNumber string
	atoi := func(name string) int {
		n, err := strconv.Atoi(strings.TrimSpace(r.FormValue(name)))
		if err != nil && badNumber == "" {
			badNumber = name
		}
		return n
	}
	next := store.Settings{
		Times:       strings.TrimSpace(r.FormValue("times")),
		TZ:          strings.TrimSpace(r.FormValue("tz")),
		CatchUp:     atoi("catch_up"),
		Timeout:     atoi("timeout"),
		Concurrency: atoi("concurrency"),
		Jitter:      atoi("jitter"),
		Prompt:      strings.TrimSpace(r.FormValue("prompt")),
		Effort:      strings.TrimSpace(r.FormValue("effort")),
		Webhook:     strings.TrimSpace(r.FormValue("webhook")),
	}
	if badNumber != "" {
		redirect(w, r, "/settings", "", badNumber+" must be a whole number.")
		return
	}
	if next.Webhook != "" {
		if u, err := url.Parse(next.Webhook); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			redirect(w, r, "/settings", "", "Webhook must be an http(s) URL.")
			return
		}
	}
	if err := s.E.SetConfig(next); err != nil {
		redirect(w, r, "/settings", "", err.Error())
		return
	}
	redirect(w, r, "/settings", "Saved. Changing times or timezone restarts slot tracking from now.", "")
}
