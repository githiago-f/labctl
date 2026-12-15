package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPasswordRotationLogsOut(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admin.hash")
	if _, err := passwordGeneration(path); err == nil {
		t.Fatal("no file must mean no password")
	}
	if err := setPassword(path, "first-password-long"); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(path)
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("hash file mode %v, want 600", st.Mode().Perm())
	}
	if !checkPassword(path, "first-password-long") || checkPassword(path, "wrong") {
		t.Fatal("password check")
	}
	gen1, _ := passwordGeneration(path)
	s := newSessions()
	id := s.create(gen1)
	if !s.valid(id, gen1) {
		t.Fatal("fresh session must be valid")
	}
	time.Sleep(10 * time.Millisecond)
	if err := setPassword(path, "second-password-long"); err != nil {
		t.Fatal(err)
	}
	gen2, _ := passwordGeneration(path)
	if s.valid(id, gen2) {
		t.Fatal("rotating the password must invalidate old sessions")
	}
}

func TestSafeNext(t *testing.T) {
	d := "lab.home.arpa"
	for in, want := range map[string]string{
		"https://adguard.lab.home.arpa/x?y=1":  "https://adguard.lab.home.arpa/x?y=1",
		"https://adguard.lab.home.arpa:18443/": "https://adguard.lab.home.arpa:18443/",
		"https://evil.example/":                "/",
		"https://lab.home.arpa.evil.example/":  "/",
		"http://adguard.lab.home.arpa/":        "/",
		"javascript:alert(1)":                  "/",
	} {
		if got := safeNext(in, d); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWriteEnvKeepsComments(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	os.WriteFile(path, []byte("# comment\nLAB_DOMAIN=lab.home.arpa\n\n# key\nPROTON_WIREGUARD_PRIVATE_KEY=\n"), 0o600)
	if err := writeEnv(path, map[string]string{"PROTON_WIREGUARD_PRIVATE_KEY": "abc", "NEW_KEY": "x"}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	want := "# comment\nLAB_DOMAIN=lab.home.arpa\n\n# key\nPROTON_WIREGUARD_PRIVATE_KEY=abc\nNEW_KEY=x\n"
	if string(data) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", data, want)
	}
	if err := writeEnv(path, map[string]string{"LAB_DOMAIN": "a\nEVIL=1"}); err == nil {
		t.Fatal("multi-line value must be refused")
	}
}

func TestPeers(t *testing.T) {
	conf := "[Interface]\nAddress = 10.13.13.1/24\nPrivateKey = x\n\n# peer: phone\n[Peer]\nPublicKey = PUB1\nPresharedKey = p\nAllowedIPs = 10.13.13.2/32\n\n# peer: laptop\n[Peer]\nPublicKey = PUB2\nAllowedIPs = 10.13.13.3/32\n"
	peers := parsePeers(conf)
	if len(peers) != 2 || peers[0].Name != "phone" || peers[1].Address != "10.13.13.3/32" {
		t.Fatalf("%+v", peers)
	}
	now := time.Unix(1_000_000, 0)
	dump := "priv\tpub\t51820\toff\nPUB1\tpsk\t1.2.3.4:5\t10.13.13.2/32\t999940\t2048\t1048576\t25\nPUB2\t(none)\t(none)\t10.13.13.3/32\t0\t0\t0\t25\n"
	mergeDump(peers, dump, now)
	if peers[0].LastHandshake != "1m0s ago" || !strings.Contains(peers[0].Transfer, "1.0 MiB") || peers[1].LastHandshake != "never" {
		t.Fatalf("%+v", peers)
	}
}

// ---------------------------------------------------------------- HTTP

func testApp(t *testing.T) (*app, string) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, ".env"), []byte("LAB_DOMAIN=lab.home.arpa\nPROTON_WIREGUARD_PRIVATE_KEY=supersecret\nHOMELAB_DIR="+dir+"\n"), 0o600)
	cfg := config{listen: "x", homelab: dir, wgDir: dir, labDomain: "lab.home.arpa"}
	if err := setPassword(cfg.hashFile(), "correct-horse-battery"); err != nil {
		t.Fatal(err)
	}
	return newApp(cfg), dir
}

func post(h http.Handler, path string, form url.Values, origin string, cookie *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Host = "admin.lab.home.arpa" // the page the form is posted to (Caddy keeps the Host)
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func postJSON(h http.Handler, path, body, origin string, cookie *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Host = "admin.lab.home.arpa"
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func get(h http.Handler, path string, cookie *http.Cookie, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestLoginFlow(t *testing.T) {
	a, _ := testApp(t)
	h := a.routes()
	origin := "https://admin.lab.home.arpa"

	if w := get(h, "/api/settings", nil, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous API call must be refused, got %d", w.Code)
	}
	if w := post(h, "/login", url.Values{"password": {"correct-horse-battery"}}, "https://evil.example", nil); w.Code != http.StatusForbidden {
		t.Fatalf("cross-site login must be refused, got %d", w.Code)
	}
	if w := post(h, "/login", url.Values{"password": {"wrong"}}, origin, nil); len(w.Result().Cookies()) != 0 {
		t.Fatal("wrong password must not set a cookie")
	}
	w := post(h, "/login", url.Values{"password": {"correct-horse-battery"}, "next": {"https://adguard.lab.home.arpa/"}}, origin, nil)
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].Domain != "lab.home.arpa" {
		t.Fatalf("session cookie: %+v", cookies)
	}
	if loc := w.Header().Get("Location"); loc != "https://adguard.lab.home.arpa/" {
		t.Fatalf("redirect after login: %q", loc)
	}
	c := cookies[0]

	// settings: the secret value must never reach the browser
	w = get(h, "/api/settings", c, nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), "supersecret") || !strings.Contains(w.Body.String(), `"key":"PROTON_WIREGUARD_PRIVATE_KEY","value":"","secret":true,"set":true`) {
		t.Fatalf("settings: code %d, body %s", w.Code, w.Body)
	}
	// a POST from another site with a valid cookie is refused (CSRF)
	if w := postJSON(h, "/api/settings", `{"values":{"LAB_DOMAIN":"x"}}`, "https://evil.example", c); w.Code != http.StatusForbidden {
		t.Fatalf("CSRF post must be refused, got %d", w.Code)
	}
	// HOMELAB_DIR is read-only; keys that are not in .env cannot be added
	for _, body := range []string{`{"values":{"HOMELAB_DIR":"/tmp/evil"}}`, `{"values":{"EVIL":"1"}}`} {
		if w := postJSON(h, "/api/settings", body, origin, c); w.Code != http.StatusBadRequest {
			t.Fatalf("%s must be refused, got %d", body, w.Code)
		}
	}
	// an empty secret keeps the value; clear empties it
	if w := postJSON(h, "/api/settings", `{"values":{"LAB_DOMAIN":"lab.home.arpa","PROTON_WIREGUARD_PRIVATE_KEY":""}}`, origin, c); w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	vals, _, _ := readEnv(filepath.Join(a.cfg.homelab, ".env"))
	if vals["PROTON_WIREGUARD_PRIVATE_KEY"] != "supersecret" || vals["HOMELAB_DIR"] != a.cfg.homelab {
		t.Fatalf("settings save changed protected values: %v", vals)
	}
	postJSON(h, "/api/settings", `{"values":{},"clear":["PROTON_WIREGUARD_PRIVATE_KEY","LAB_DOMAIN"]}`, origin, c)
	vals, _, _ = readEnv(filepath.Join(a.cfg.homelab, ".env"))
	if vals["PROTON_WIREGUARD_PRIVATE_KEY"] != "" || vals["LAB_DOMAIN"] != "lab.home.arpa" {
		t.Fatalf("clear: only secrets can be cleared: %v", vals)
	}

	// forward_auth: logged in passes, anonymous goes to the admin login and back
	if w := get(h, "/auth/check", c, nil); w.Code != 200 {
		t.Fatalf("auth check with session: %d", w.Code)
	}
	w = get(h, "/auth/check", nil, map[string]string{"X-Forwarded-Host": "adguard.lab.home.arpa:18443", "X-Forwarded-Uri": "/#settings"})
	loc := w.Header().Get("Location")
	if w.Code != http.StatusFound || !strings.HasPrefix(loc, "https://admin.lab.home.arpa:18443/login?next=") {
		t.Fatalf("auth check anonymous: %d %s", w.Code, loc)
	}

	// rotating the password logs the session out
	time.Sleep(10 * time.Millisecond)
	setPassword(a.cfg.hashFile(), "a-brand-new-password")
	if w := get(h, "/api/settings", c, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("old session must be logged out after rotation, got %d", w.Code)
	}
}

func TestSyncLabIP(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed (golang:alpine build stage)")
	}
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	os.WriteFile(envPath, []byte("# lab\nLAB_DOMAIN=lab.test\nLAB_IP=192.168.1.10\nLAB_IP_AUTO=on\n"), 0o600)
	// stands in for bootstrap-adguard.sh: records the LAB_IP it was given
	os.WriteFile(filepath.Join(dir, "bootstrap-adguard.sh"), []byte("echo \"$LAB_IP\" > \"$(dirname \"$0\")/applied\"\n"), 0o755)
	c := config{homelab: dir, adguardURL: "http://127.0.0.1:1"}

	if changed, err := c.syncLabIP(func() string { return "192.168.1.10" }); changed || err != nil {
		t.Fatalf("same address: changed=%v err=%v", changed, err)
	}
	if changed, err := c.syncLabIP(func() string { return "" }); changed || err != nil {
		t.Fatalf("no network: changed=%v err=%v", changed, err)
	}
	if changed, err := c.syncLabIP(func() string { return "192.168.1.42" }); !changed || err != nil {
		t.Fatalf("new lease: changed=%v err=%v", changed, err)
	}
	vals, lines, _ := readEnv(envPath)
	if vals["LAB_IP"] != "192.168.1.42" || lines[0] != "# lab" {
		t.Fatalf(".env not updated in place: %v", lines)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "applied")); strings.TrimSpace(string(b)) != "192.168.1.42" {
		t.Fatalf("AdGuard rewrites not re-applied: %q", b)
	}

	writeEnv(envPath, map[string]string{"LAB_IP_AUTO": "off"})
	if changed, _ := c.syncLabIP(func() string { return "10.0.0.9" }); changed {
		t.Fatal("LAB_IP_AUTO=off still rewrote LAB_IP")
	}
}

func TestTaskBoard(t *testing.T) {
	a, dir := testApp(t)
	h := a.routes()
	write := func(store, name, body string) {
		p := filepath.Join(dir, "ztask", store, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(body), 0o644)
	}
	write("desktop", "tasks/T-1.json", `{"id":"T-1","title":"Open <script>x</script>","status":"in_progress","project":"setup","updated":"2026-12-11T10:00:00Z"}`)
	write("desktop", "tasks/T-2.json", `{"id":"T-2","title":"Finished thing","status":"done","project":"setup","updated":"2026-12-11T11:00:00Z"}`)
	write("work", "tasks/T-1.json", `{"id":"T-1","title":"Work task","status":"blocked","project":"api","updated":"2026-12-10T10:00:00Z"}`)
	write("desktop", "log.jsonl", `{"ts":"2026-12-11T10:01:00Z","task":"T-1","kind":"note","msg":"[07:01:00 2026-12-11] Decisão: usar AAAA-MM-DD"}`+"\n"+
		`{"ts":"2026-12-11T10:02:00Z","task":"T-1","kind":"plan","msg":"write the template"}`+"\n")
	os.MkdirAll(filepath.Join(dir, "ztask", "desktop.git"), 0o755) // bare repos are not stores

	if w := get(h, "/api/tasks", nil, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("board must need the login, got %d", w.Code)
	}
	w := post(h, "/login", url.Values{"password": {"correct-horse-battery"}}, "https://admin.lab.home.arpa", nil)
	c := w.Result().Cookies()[0]

	var got struct {
		Tasks  []ztaskTask
		Stores []string
	}
	if err := json.Unmarshal(get(h, "/api/tasks", c, nil).Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Tasks) != 3 || strings.Join(got.Stores, ",") != "desktop,work" {
		t.Fatalf("%+v", got)
	}
	// open first (in_progress before blocked), finished last; decisions and plan attached
	if got.Tasks[0].Store != "desktop" || got.Tasks[1].Title != "Work task" || !got.Tasks[2].IsClosed {
		t.Fatalf("order: %+v", got.Tasks)
	}
	if len(got.Tasks[0].Decisions) != 1 || got.Tasks[0].Plan != "write the template" {
		t.Fatalf("log not merged: %+v", got.Tasks[0])
	}
}

func TestLoginOnBareLabIP(t *testing.T) {
	a, dir := testApp(t)
	os.WriteFile(filepath.Join(dir, ".env"), []byte("LAB_DOMAIN=lab.home.arpa\nLAB_IP=192.168.0.124\nHOMELAB_DIR="+dir+"\n"), 0o600)
	a.cfg.ipPort = "8443"
	h := a.routes()
	pw := url.Values{"password": {"correct-horse-battery"}, "next": {"/tasks"}}
	at := func(host, origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/login", strings.NewReader(pw.Encode()))
		r.Host = host
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	w := at("192.168.0.124:8443", "https://192.168.0.124:8443")
	cookies := w.Result().Cookies()
	if w.Code != http.StatusSeeOther || len(cookies) != 1 || cookies[0].Domain != "" || !cookies[0].Secure || !cookies[0].HttpOnly {
		t.Fatalf("login on the IP: %d %+v", w.Code, cookies)
	}
	if loc := w.Header().Get("Location"); loc != "/tasks" {
		t.Fatalf("redirect %q", loc)
	}
	for _, origin := range []string{"https://192.168.0.124", "https://192.168.0.124:9999", "http://192.168.0.124:8443", "https://192.168.0.99:8443", "https://evil.example"} {
		if w := at("192.168.0.124:8443", origin); w.Code != http.StatusForbidden {
			t.Fatalf("origin %s must be refused, got %d", origin, w.Code)
		}
	}
	// lab names keep the domain-wide cookie (it also opens AdGuard)
	if c := at("admin.lab.home.arpa", "https://admin.lab.home.arpa").Result().Cookies(); len(c) != 1 || c[0].Domain != "lab.home.arpa" {
		t.Fatalf("lab-name cookie: %+v", c)
	}
}
