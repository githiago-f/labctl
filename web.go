package main

import (
	"embed"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

//go:embed templates/*.html
var templateFS embed.FS

type app struct {
	cfg      config
	sessions *sessions
	tpl      *template.Template
}

func newApp(cfg config) *app {
	tpl := template.Must(template.New("").Funcs(template.FuncMap{
		"safeHTML": func(s string) template.HTML { return template.HTML(s) }, // only for qrencode SVG
		"dict": func(kv ...any) map[string]any {
			m := map[string]any{}
			for i := 0; i+1 < len(kv); i += 2 {
				m[kv[i].(string)] = kv[i+1]
			}
			return m
		},
	}).ParseFS(templateFS, "templates/*.html"))
	return &app{cfg: cfg, sessions: newSessions(), tpl: tpl}
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login", a.loginPage)
	mux.HandleFunc("POST /login", a.login)
	mux.HandleFunc("POST /logout", a.logout)
	mux.HandleFunc("GET /auth/check", a.authCheck)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })

	mux.Handle("GET /{$}", a.private(a.dashboard))
	mux.Handle("POST /services/restart", a.private(a.restartService))
	mux.Handle("GET /services/logs", a.private(a.serviceLogs))
	mux.Handle("GET /wireguard", a.private(a.wireguard))
	mux.Handle("POST /wireguard/add", a.private(a.addPeer))
	mux.Handle("POST /wireguard/remove", a.private(a.removePeer))
	mux.Handle("GET /wireguard/show", a.private(a.showPeer))
	mux.Handle("GET /wireguard/download", a.private(a.downloadPeer))
	mux.Handle("GET /tasks", a.private(a.tasks))
	mux.Handle("GET /settings", a.private(a.settings))
	mux.Handle("POST /settings", a.private(a.saveSettings))
	mux.Handle("POST /settings/apply", a.private(a.applySettings))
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

// sameOrigin rejects cross-site form posts (CSRF): the browser's Origin must be the lab
// (a lab name, or exactly https://<LAB_IP>:<ipPort>).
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

func (a *app) private(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.loggedIn(r) {
			http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
			return
		}
		if r.Method == http.MethodPost && !a.sameOrigin(r) {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		h(w, r)
	})
}

func (a *app) loginPage(w http.ResponseWriter, r *http.Request) {
	_, err := passwordGeneration(a.cfg.hashFile())
	a.render(w, "login.html", map[string]any{
		"Next":       r.URL.Query().Get("next"),
		"NoPassword": err != nil,
		"Failed":     r.URL.Query().Get("failed") != "",
	})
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

// authCheck is Caddy's forward_auth target for other lab sites (AdGuard): 200 lets the
// request through, otherwise the browser is sent to the admin login and back.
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

// ---------------------------------------------------------------- pages

func (a *app) render(w http.ResponseWriter, name string, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	data["Domain"] = a.cfg.labDomain
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := a.tpl.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("render %s: %v", name, err)
	}
}

func (a *app) dashboard(w http.ResponseWriter, r *http.Request) {
	svcs, err := a.cfg.services()
	peers, wgUp := a.cfg.peers()
	data := map[string]any{"Services": svcs, "Peers": peers, "WGUp": wgUp, "Flash": r.URL.Query().Get("flash")}
	if err != nil {
		data["Error"] = err.Error()
	}
	a.render(w, "dashboard.html", data)
}

func (a *app) restartService(w http.ResponseWriter, r *http.Request) {
	name := r.FormValue("service")
	if !a.cfg.knownService(name) {
		http.Error(w, "unknown service", http.StatusBadRequest)
		return
	}
	if out, err := a.cfg.restart(name); err != nil {
		a.render(w, "output.html", map[string]any{"Title": "Restart " + name + " failed", "Output": out + err.Error()})
		return
	}
	http.Redirect(w, r, "/?flash="+url.QueryEscape(name+" restarted"), http.StatusSeeOther)
}

func (a *app) serviceLogs(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("service")
	if !a.cfg.knownService(name) {
		http.Error(w, "unknown service", http.StatusBadRequest)
		return
	}
	out, err := a.cfg.logs(name)
	if err != nil {
		out += err.Error()
	}
	a.render(w, "output.html", map[string]any{"Title": "Logs: " + name + " (last 200 lines)", "Output": out})
}

func (a *app) wireguard(w http.ResponseWriter, r *http.Request) {
	peers, up := a.cfg.peers()
	a.render(w, "wireguard.html", map[string]any{"Peers": peers, "WGUp": up, "Flash": r.URL.Query().Get("flash")})
}

func (a *app) addPeer(w http.ResponseWriter, r *http.Request) {
	name := r.FormValue("name")
	if !peerName.MatchString(name) {
		http.Error(w, "name: letters, digits, - and _ (max 32)", http.StatusBadRequest)
		return
	}
	if out, err := a.cfg.wgPeer(name); err != nil {
		a.render(w, "output.html", map[string]any{"Title": "Adding " + name + " failed", "Output": out})
		return
	}
	http.Redirect(w, r, "/wireguard/show?name="+url.QueryEscape(name), http.StatusSeeOther)
}

func (a *app) removePeer(w http.ResponseWriter, r *http.Request) {
	name := r.FormValue("name")
	if !peerName.MatchString(name) {
		http.Error(w, "bad name", http.StatusBadRequest)
		return
	}
	if out, err := a.cfg.wgPeer("--remove", name); err != nil {
		a.render(w, "output.html", map[string]any{"Title": "Removing " + name + " failed", "Output": out})
		return
	}
	http.Redirect(w, r, "/wireguard?flash="+url.QueryEscape(name+" removed"), http.StatusSeeOther)
}

func (a *app) showPeer(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if !peerName.MatchString(name) {
		http.Error(w, "bad name", http.StatusBadRequest)
		return
	}
	conf, err := a.cfg.clientConf(name)
	if err != nil {
		http.Error(w, "no client config for "+name, http.StatusNotFound)
		return
	}
	qr, err := qrSVG(conf)
	if err != nil {
		qr = ""
	}
	a.render(w, "peer.html", map[string]any{"Name": name, "Conf": conf, "QR": qr})
}

func (a *app) downloadPeer(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if !peerName.MatchString(name) {
		http.Error(w, "bad name", http.StatusBadRequest)
		return
	}
	conf, err := a.cfg.clientConf(name)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.conf"`)
	w.Write([]byte(conf))
}

// secret values are never sent to the browser; an empty field keeps them
func secretKey(k string) bool {
	return strings.Contains(k, "KEY") || strings.Contains(k, "PASSWORD") || strings.Contains(k, "TOKEN")
}

// fixed by setup; changing them from the page would break the install
var readOnlyKeys = map[string]bool{"HOMELAB_DIR": true}

type setting struct {
	Key, Value      string
	Secret, Set, RO bool
}

func (a *app) settings(w http.ResponseWriter, r *http.Request) {
	vals, lines, err := readEnv(filepath.Join(a.cfg.homelab, ".env"))
	if err != nil {
		a.render(w, "output.html", map[string]any{"Title": "Cannot read .env", "Output": err.Error()})
		return
	}
	var list []setting
	for _, l := range lines {
		if k, _, ok := envLine(l); ok {
			s := setting{Key: k, Secret: secretKey(k), Set: vals[k] != "", RO: readOnlyKeys[k]}
			if !s.Secret {
				s.Value = vals[k]
			}
			list = append(list, s)
		}
	}
	a.render(w, "settings.html", map[string]any{"Settings": list, "Flash": r.URL.Query().Get("flash")})
}

func (a *app) saveSettings(w http.ResponseWriter, r *http.Request) {
	path := filepath.Join(a.cfg.homelab, ".env")
	vals, _, err := readEnv(path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	updates := map[string]string{}
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if readOnlyKeys[k] {
			continue
		}
		v, present := r.PostForm["env_"+k]
		if !present {
			continue
		}
		nv := strings.TrimSpace(v[0])
		if k == "ADGUARD_ALLOWED_CLIENTS" { // setup sources .env with bash: no spaces
			nv = strings.Join(strings.Fields(strings.ReplaceAll(nv, ",", " ")), ",")
		}
		if secretKey(k) {
			if r.PostForm.Get("clear_"+k) != "" {
				updates[k] = ""
			} else if nv != "" {
				updates[k] = nv
			}
			continue
		}
		if nv != vals[k] {
			updates[k] = nv
		}
	}
	if err := writeEnv(path, updates); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/settings?flash="+url.QueryEscape("saved — press Apply to restart what changed"), http.StatusSeeOther)
}

func (a *app) applySettings(w http.ResponseWriter, r *http.Request) {
	out, err := a.cfg.apply()
	title := "Applied"
	if err != nil {
		title = "Apply failed"
		out += "\n" + err.Error()
	}
	a.render(w, "output.html", map[string]any{"Title": title, "Output": out})
}
