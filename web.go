package main

// labctl's HTTP side: the login (the only page it still draws), /auth/check for Caddy and
// control-pane, and a JSON API that control-pane's tabs call (panel/tabs/*.json). The API is
// not published by Caddy: control-pane calls it on loopback with the visitor's session cookie
// and Origin, so every check below still applies.

import (
	"embed"
	"encoding/json"
	"errors"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed templates/*.html
var templateFS embed.FS

type app struct {
	cfg      config
	sessions *sessions
	tv       *iptv
	notify   *notifier
	orders   sync.Mutex // one change to a store's inbox at a time
	tpl      *template.Template
}

func newApp(cfg config) *app {
	tpl := template.Must(template.New("").ParseFS(templateFS, "templates/*.html"))
	a := &app{cfg: cfg, sessions: newSessions(), tv: newIPTV(cfg), notify: newNotifier(cfg), tpl: tpl}
	a.tv.tell = func(m message) { a.notify.tell(topicTV, m) }
	return a
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login", a.loginPage)
	mux.HandleFunc("POST /login", a.login)
	mux.HandleFunc("POST /logout", a.logout)
	mux.HandleFunc("GET /auth/check", a.authCheck)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })

	mux.Handle("GET /api/wireguard", a.api(a.apiPeers))
	mux.Handle("GET /api/wireguard/config", a.api(a.apiPeerConfig))
	mux.Handle("POST /api/wireguard/add", a.api(a.apiAddPeer))
	mux.Handle("POST /api/wireguard/remove", a.api(a.apiRemovePeer))
	mux.Handle("GET /api/settings", a.api(a.apiSettings))
	mux.Handle("POST /api/settings", a.api(a.apiSaveSettings))
	mux.Handle("POST /api/settings/apply", a.api(a.apiApply))
	mux.Handle("GET /api/tasks", a.api(a.apiTasks))
	mux.Handle("POST /api/tasks", a.api(a.apiTaskOrder))
	mux.Handle("POST /api/tasks/order", a.api(a.apiTaskPlaces))
	a.tvRoutes(mux)
	return securityHeaders(mux)
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; img-src 'self' data:")
		h.ServeHTTP(w, r)
	})
}

// ---------------------------------------------------------------- auth

func (a *app) loggedIn(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	gen, err := passwordGeneration(a.cfg.hashFile())
	if err != nil {
		return false
	}
	return a.sessions.valid(c.Value, gen)
}

// sameOrigin rejects cross-site posts (CSRF): the browser's Origin must be the lab (a lab
// name, or exactly https://<LAB_IP>:<ipPort>).
func (a *app) sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return false
	}
	u, err := url.Parse(o)
	return err == nil && u.Scheme == "https" && (inLab(u.Host, a.cfg.labDomain) || a.cfg.ipHost(u.Host))
}

// cookieDomain: on lab names the session covers every lab site (adguard.<domain> too);
// on the bare IP address it is a host-only cookie.
func (a *app) cookieDomain(r *http.Request) string {
	if inLab(r.Host, a.cfg.labDomain) {
		return a.cfg.labDomain
	}
	return ""
}

func (a *app) api(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.loggedIn(r) {
			fail(w, http.StatusUnauthorized, errors.New("not logged in"))
			return
		}
		if r.Method == http.MethodPost && !a.sameOrigin(r) {
			fail(w, http.StatusForbidden, errors.New("cross-site request refused"))
			return
		}
		h(w, r)
	})
}

func (a *app) loginPage(w http.ResponseWriter, r *http.Request) {
	_, err := passwordGeneration(a.cfg.hashFile())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := a.tpl.ExecuteTemplate(w, "login.html", map[string]any{
		"Domain": a.cfg.labDomain, "Next": r.URL.Query().Get("next"),
		"NoPassword": err != nil, "Failed": r.URL.Query().Get("failed") != "",
	}); err != nil {
		log.Printf("login page: %v", err)
	}
}

func (a *app) login(w http.ResponseWriter, r *http.Request) {
	next := r.FormValue("next")
	if !a.sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	gen, err := passwordGeneration(a.cfg.hashFile())
	if err != nil || !checkPassword(a.cfg.hashFile(), r.FormValue("password")) {
		time.Sleep(time.Second) // slow down guessing
		log.Printf("login failed from %s", r.Header.Get("X-Forwarded-For"))
		if r.FormValue("password") != "" {
			a.notify.failedLogin(r.Header.Get("X-Forwarded-For"))
		}
		http.Redirect(w, r, "/login?failed=1&next="+url.QueryEscape(next), http.StatusSeeOther)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: a.sessions.create(gen), Path: "/",
		Domain: a.cookieDomain(r), // lab names: also sent to adguard.<domain>
		MaxAge: int(sessionTTL.Seconds()), Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	if strings.HasPrefix(next, "/") && !strings.HasPrefix(next, "//") {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, safeNext(next, a.cfg.labDomain), http.StatusSeeOther)
}

func (a *app) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		a.sessions.drop(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", Domain: a.cookieDomain(r), MaxAge: -1, Secure: true, HttpOnly: true})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// authCheck is Caddy's forward_auth target for other lab sites (AdGuard), and control-pane's
// session check: 200 lets the request through, otherwise the browser is sent to the login.
func (a *app) authCheck(w http.ResponseWriter, r *http.Request) {
	if a.loggedIn(r) {
		w.WriteHeader(http.StatusOK)
		return
	}
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}
	port := ""
	if i := strings.LastIndex(host, ":"); i > 0 {
		port = host[i:]
	}
	back := "https://" + host + r.Header.Get("X-Forwarded-Uri")
	login := "https://admin." + a.cfg.labDomain + port + "/login?next=" + url.QueryEscape(safeNext(back, a.cfg.labDomain))
	http.Redirect(w, r, login, http.StatusFound)
}

// ---------------------------------------------------------------- JSON

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("reply: %v", err)
	}
}

func fail(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(v); err != nil {
		fail(w, http.StatusBadRequest, errors.New("bad request"))
		return false
	}
	return true
}

// ---------------------------------------------------------------- WireGuard

func (a *app) apiPeers(w http.ResponseWriter, _ *http.Request) {
	peers, up := a.cfg.peers()
	if peers == nil {
		peers = []peer{}
	}
	reply(w, map[string]any{"up": up, "peers": peers})
}

// peerConfig is what the page shows for a device: its config file and a QR code of it.
func (a *app) peerConfig(name string) (map[string]any, error) {
	conf, err := a.cfg.clientConf(name)
	if err != nil {
		return nil, errors.New("no client config for " + name)
	}
	qr, _ := qrSVG(conf)
	return map[string]any{"name": name, "conf": conf, "qr": qr}, nil
}

func (a *app) apiPeerConfig(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if !peerName.MatchString(name) {
		fail(w, http.StatusBadRequest, errors.New("bad name"))
		return
	}
	c, err := a.peerConfig(name)
	if err != nil {
		fail(w, http.StatusNotFound, err)
		return
	}
	reply(w, c)
}

func (a *app) apiAddPeer(w http.ResponseWriter, r *http.Request) {
	var in struct{ Name string }
	if !decode(w, r, &in) {
		return
	}
	if !peerName.MatchString(in.Name) {
		fail(w, http.StatusBadRequest, errors.New("name: letters, digits, - and _ (max 32)"))
		return
	}
	if out, err := a.cfg.wgPeer(in.Name); err != nil {
		fail(w, http.StatusConflict, errors.New(strings.TrimSpace(out+" "+err.Error())))
		return
	}
	a.notify.tell(topicAdmin, message{Title: "Aparelho novo no WireGuard", Body: in.Name + " agora pode entrar na rede do lab.", Thread: "wireguard/" + in.Name})
	c, err := a.peerConfig(in.Name)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	reply(w, c)
}

func (a *app) apiRemovePeer(w http.ResponseWriter, r *http.Request) {
	var in struct{ Name string }
	if !decode(w, r, &in) {
		return
	}
	if !peerName.MatchString(in.Name) {
		fail(w, http.StatusBadRequest, errors.New("bad name"))
		return
	}
	if out, err := a.cfg.wgPeer("--remove", in.Name); err != nil {
		fail(w, http.StatusConflict, errors.New(strings.TrimSpace(out+" "+err.Error())))
		return
	}
	a.notify.tell(topicAdmin, message{Title: "Aparelho removido do WireGuard", Body: in.Name + " não entra mais na rede do lab.", Thread: "wireguard/" + in.Name})
	reply(w, map[string]string{"removed": in.Name})
}

// ---------------------------------------------------------------- settings (.env)

// secret values are never sent to the browser; an empty field keeps them
func secretKey(k string) bool {
	return strings.Contains(k, "KEY") || strings.Contains(k, "PASSWORD") || strings.Contains(k, "TOKEN")
}

// fixed by setup; changing them from the page would break the install
var readOnlyKeys = map[string]bool{"HOMELAB_DIR": true}

type setting struct {
	Key      string `json:"key"`
	Value    string `json:"value"`
	Secret   bool   `json:"secret"`
	Set      bool   `json:"set"`
	ReadOnly bool   `json:"readonly"`
}

func (a *app) apiSettings(w http.ResponseWriter, _ *http.Request) {
	vals, lines, err := readEnv(filepath.Join(a.cfg.homelab, ".env"))
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	list := []setting{}
	for _, l := range lines {
		if k, _, ok := envLine(l); ok {
			s := setting{Key: k, Secret: secretKey(k), Set: vals[k] != "", ReadOnly: readOnlyKeys[k]}
			if !s.Secret {
				s.Value = vals[k]
			}
			list = append(list, s)
		}
	}
	reply(w, list)
}

// apiSaveSettings: {"values": {"KEY": "value"}, "clear": ["SECRET_KEY"]}. Only keys that are
// already in .env can be set; an empty secret keeps its value.
func (a *app) apiSaveSettings(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Values map[string]string
		Clear  []string
	}
	if !decode(w, r, &in) {
		return
	}
	path := filepath.Join(a.cfg.homelab, ".env")
	vals, _, err := readEnv(path)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	updates := map[string]string{}
	keys := make([]string, 0, len(in.Values))
	for k := range in.Values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, known := vals[k]; !known || readOnlyKeys[k] {
			fail(w, http.StatusBadRequest, errors.New(k+" cannot be set here"))
			return
		}
		nv := strings.TrimSpace(in.Values[k])
		if k == "ADGUARD_ALLOWED_CLIENTS" { // setup sources .env with bash: no spaces
			nv = strings.Join(strings.Fields(strings.ReplaceAll(nv, ",", " ")), ",")
		}
		if secretKey(k) && nv == "" {
			continue
		}
		if nv != vals[k] {
			updates[k] = nv
		}
	}
	for _, k := range in.Clear {
		if _, known := vals[k]; known && secretKey(k) {
			updates[k] = ""
		}
	}
	if err := writeEnv(path, updates); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	changed := make([]string, 0, len(updates))
	for k := range updates {
		changed = append(changed, k)
	}
	sort.Strings(changed)
	if len(changed) > 0 { // names only: values may be secret
		a.notify.tell(topicAdmin, message{Title: "Configuração alterada", Body: strings.Join(changed, ", "), Thread: "config"})
	}
	reply(w, map[string]any{"changed": changed, "count": len(changed)})
}

func (a *app) apiApply(w http.ResponseWriter, _ *http.Request) {
	out, err := a.cfg.apply()
	if err != nil {
		a.notify.tell(topicAdmin, message{Title: "Falha ao aplicar a configuração", Body: clip(strings.TrimSpace(err.Error()), 300), Thread: "config", Alert: true})
		fail(w, http.StatusConflict, errors.New(strings.TrimSpace(out+"\n"+err.Error())))
		return
	}
	a.notify.tell(topicAdmin, message{Title: "Configuração aplicada", Body: "Os serviços que mudaram foram recriados.", Thread: "config"})
	reply(w, map[string]string{"output": out})
}
