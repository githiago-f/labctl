package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// tvLab is a lab whose catalogue, guide and streams are all one local HTTPS server.
type tvLab struct {
	*iptv
	srv       *httptest.Server
	dead      map[string]bool // stream names that answer 404
	feedsDown map[string]bool
	streams   string // the catalogue's streams.json
}

func newTVLab(t *testing.T) *tvLab {
	l := &tvLab{dead: map[string]bool{}, feedsDown: map[string]bool{}}
	start := time.Now().Add(-30 * time.Minute)
	l.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.Trim(r.URL.Path, "/")
		name, file, _ := strings.Cut(p, "/")
		switch {
		case p == "streams.json":
			fmt.Fprint(w, strings.ReplaceAll(l.streams, "SRV", l.srv.URL))
		case p == "feeds.json":
			fmt.Fprint(w, `[{"channel":"N.us","id":"East","languages":["eng"]},{"channel":"N.us","id":"Same","languages":["eng"]},
				{"channel":"N.us","id":"Gone","languages":["eng"]},{"channel":"N.us","id":"UA","languages":["eng"]},
				{"channel":"N.us","id":"Turkish","languages":["tur"]},{"channel":"P.us","id":"SD","languages":["por"]}]`)
		case p == "channels.json":
			fmt.Fprint(w, `[{"id":"A.br","name":"Canal A","country":"BR","categories":[]},
				{"id":"N.us","name":"News\nN","country":"US","categories":["news"]},{"id":"P.us","name":"Pluto Filmes","country":"US","categories":["comedy","movies"]},
				{"id":"X.us","name":"X","country":"US","is_nsfw":true},{"id":"C.us","name":"C","closed":"2020-01-01"}]`)
		case name == "guide":
			if l.feedsDown[file] {
				http.NotFound(w, r)
				return
			}
			z := gzip.NewWriter(w)
			fmt.Fprint(z, `<?xml version="1.0"?><!DOCTYPE tv SYSTEM "xmltv.dtd"><tv><channel id="a"><display-name>a</display-name></channel>`)
			for i := range 3 {
				fmt.Fprintf(z, `<programme start="%s" stop="%s" channel="a"><title>%s %d &amp; mais</title><icon src="http://tracker.example/x"/></programme>`,
					start.Add(time.Duration(i)*time.Hour).Format(xmltvTime), start.Add(time.Duration(i+1)*time.Hour).Format(xmltvTime), file, i)
			}
			fmt.Fprint(z, `<programme start="x" stop="y" channel="other"><title>not ours</title></programme></tv>`)
			z.Close()
		case l.dead[name]:
			http.NotFound(w, r)
		case file == "master.m3u8":
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=2\nhigh.m3u8\n")
		case file == "low.m3u8":
			fmt.Fprint(w, "#EXTM3U\n#EXTINF:4,\nold.ts\n#EXTINF:4,\nnew.ts\n")
		case file == "new.ts":
			w.Write(make([]byte, 4000))
		default:
			http.NotFound(w, r)
		}
	}))
	l.srv.StartTLS()
	l.srv.URL = strings.Replace(l.srv.URL, "127.0.0.1", "streams.example.com", 1) // the test certificate's name
	t.Cleanup(l.srv.Close)
	l.iptv = newIPTV(config{homelab: t.TempDir()})
	cl := l.srv.Client()
	cl.Transport.(*http.Transport).DialContext = func(ctx context.Context, n, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, n, l.srv.Listener.Addr().String())
	}
	cl.Transport.(*http.Transport).TLSClientConfig.ServerName = "example.com"
	l.web, l.play = cl, cl
	l.refresh = func() (string, error) { return "", nil }
	os.Mkdir(l.dir, 0o755)
	l.put(t, "regras.json", `{"languages":{"add":["por"],"offer":["eng"]},"block":{"hosts":["restream.example"]},
		"catalog":{"streams":"SRV/streams.json","channels":"SRV/channels.json","feeds":"SRV/feeds.json"},
		"guide":{"url":"SRV/guide/{feed}","channels":{"A.br":["F1","a"],"B.br":["F2","a"]},
		"services":[{"stream":"/plu-([a-z]+)/","url":"SRV/guide/P"}]}}`)
	l.put(t, "oficiais.m3u", "#EXTM3U\n# comment\n"+
		"#EXTINF:-1 tvg-id=\"A.br\" tvg-chno=\"1\" group-title=\"Brasil\",Canal A\nSRV/a/master.m3u8\n"+
		"#EXTINF:-1 tvg-id=\"B.br\" tvg-chno=\"2\" group-title=\"Brasil\",Canal B, o segundo\nSRV/b/master.m3u8\n"+
		"#EXTINF:-1 tvg-id=\"D.br\" tvg-chno=\"3\" group-title=\"Brasil\",Canal D\nSRV/d/master.m3u8\n")
	return l
}

func (l *tvLab) put(t *testing.T, name, s string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(l.dir, name), []byte(strings.ReplaceAll(s, "SRV", l.srv.URL)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (l *tvLab) read(name string) string { b, _ := os.ReadFile(l.path(name)); return string(b) }

func TestTVRefused(t *testing.T) {
	tv := newTVLab(t)
	tv.put(t, "regras.json", `{"block":{"hosts":["pirate.com.br","cfd"],"channels":["^(HBO|ESPN)"],"except":["pluto.example"]}}`)
	r, err := tv.rules()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		id, url string
		ok      bool
	}{
		{"TVBrasil.br", "https://tvbrasil-stream.ebc.com.br/index.m3u8", true},
		{"TV.br", "https://notpirate.com.br/x", true},
		{"TV.br", "https://streaming.PIRATE.com.br/x", false},
		{"TV.br", "https://a1.cfd/x", false},
		{"TV.br", "http://ebc.com.br/x", false},
		{"TV.br", "https://170.83.49.66/x", false},
		{"TV.br", "https://[2001:db8::1]/x", false},
		{"TV.br", "https://localhost/x", false},
		{"TV.br", "https://u@ebc.com.br/x", false},
		{"TV.br", "https://ebc.com.br/x\nhttp://evil", false},
		{"HBO2.us", "https://cdn.example/x", false},
		{"ESPN.br", "https://pluto.example/x", true},
	} {
		if why := r.refused(c.id, c.url); (why == "") != c.ok {
			t.Errorf("refused(%s, %q) = %q", c.id, c.url, why)
		}
	}
}

func TestTVStaysOffTheLAN(t *testing.T) {
	for a, ok := range map[string]bool{"127.0.0.1:443": false, "192.168.0.1:443": false, "10.13.13.1:443": false,
		"169.254.1.1:443": false, "[::1]:443": false, "[fd00::1]:443": false, "200.1.2.3:443": true} {
		if (publicOnly("", a, nil) == nil) != ok {
			t.Errorf("publicOnly(%s), want allowed %v", a, ok)
		}
	}
	tv := newTVLab(t)
	if err := newIPTV(config{}).probe("https://" + tv.srv.Listener.Addr().String() + "/a/master.m3u8"); err == nil || !strings.Contains(err.Error(), "public address") {
		t.Fatalf("a stream on this box was followed: %v", err)
	}
}

func TestTVCheck(t *testing.T) {
	tv := newTVLab(t)
	tv.dead["b"] = true
	tv.streams = `[]`
	res, err := tv.check()
	if err != nil || res.OK != 2 || res.Total != 3 || len(res.Notes) != 1 || !strings.HasPrefix(res.Notes[0], "Canal B, o segundo: fora do ar") {
		t.Fatalf("%+v %v", res, err)
	}
	if m := tv.read("canais.m3u"); strings.Contains(m, "Canal B") || !strings.Contains(m, `tvg-id="A.br" tvg-chno="1" group-title="Brasil",Canal A`) {
		t.Fatalf("playlist:\n%s", m)
	}
	// the catalogue learned a new address of it; the one on a blocked host is not taken
	tv.streams = `[{"channel":"B.br","url":"https://restream.example/b/master.m3u8","quality":"1080p"},
		{"channel":"A.br","feed":"SD","url":"SRV/a2/master.m3u8"}]`
	if res, _ = tv.check(); res.OK != 2 {
		t.Fatalf("a blocked host was accepted: %+v", res)
	}
	tv.dead["a"] = true
	tv.dead["b"] = false
	if res, _ = tv.check(); res.OK != 3 || strings.Join(res.Notes, "|") != "Canal A: endereço novo, do catálogo|Canal B, o segundo: voltou ao ar" {
		t.Fatalf("%+v", res)
	}
	// everything failing at once is the internet, not the channels
	before := tv.read("canais.json")
	tv.dead["a2"], tv.dead["b"] = true, true
	if _, err = tv.check(); err == nil || tv.read("canais.json") != before {
		t.Fatalf("the list changed during an outage (%v)", err)
	}
}

func TestTVImportAndBlock(t *testing.T) {
	tv := newTVLab(t)
	tv.streams = `[{"channel":"A.br","url":"SRV/a9/master.m3u8"},
		{"channel":"N.us","feed":"East","url":"SRV/n720/master.m3u8","quality":"720p"},
		{"channel":"N.us","feed":"East","url":"SRV/n1080/master.m3u8","quality":"1080p"},
		{"channel":"N.us","feed":"UA","url":"SRV/ua/master.m3u8","user_agent":"x"},
		{"channel":"N.us","feed":"Same","url":"SRV/d/master.m3u8"},
		{"channel":"N.us","feed":"Gone","url":"SRV/gone/master.m3u8"},
		{"channel":"N.us","feed":"Turkish","url":"SRV/tr/master.m3u8"},
		{"channel":"P.us","feed":"SD","url":"SRV/plu-a/master.m3u8"},
		{"channel":"X.us","url":"SRV/x/master.m3u8"},{"channel":"C.us","url":"SRV/c/master.m3u8"},
		{"channel":null,"url":"SRV/z/master.m3u8"}]`
	tv.dead["n1080"], tv.dead["gone"] = true, true
	added, offered, err := tv.importCatalog()
	list, _ := tv.catalog()
	if err != nil || added != 1 || offered != 2 || list[0].ID != "N.us@East" || list[0].Quality != "1080p" || len(list[0].Alt) != 1 || list[0].Lang != "eng" || list[0].Group != "Notícias" {
		t.Fatalf("%d %d %v %+v", added, offered, err, list)
	}
	if m := tv.read("canais.m3u"); !strings.Contains(m, `tvg-id="P.us" tvg-chno="100" group-title="Filmes",Pluto Filmes`) {
		t.Fatalf("playlist:\n%s", m)
	}
	// the stream's own address names its channel in the service's guide
	if n, err := tv.updateGuide(); err != nil || n != 3 || !strings.Contains(tv.read("guia.xml"), "<title>P 0") {
		t.Fatalf("guide: %d %v", n, err)
	}
	if _, err := tv.add("A.br"); err == nil {
		t.Fatal("added a channel the import did not offer")
	}
	if _, err := tv.add("N.us@Gone"); err == nil {
		t.Fatal("added a channel that does not play")
	}
	if c, err := tv.add("N.us@East"); err != nil || c.Number != 101 {
		t.Fatalf("%+v %v", c, err)
	}
	if m := tv.read("canais.m3u"); !strings.Contains(m, "News N East\n"+tv.srv.URL+"/n720/") || strings.Count(m, "#EXTINF") != 5 {
		t.Fatalf("playlist:\n%s", m)
	}

	for _, b := range []struct{ kind, value, gone string }{
		{"canal", "N.us@East", "News"}, {"grupo", "Filmes", "Pluto"}, {"host", "Example.com", "Canal A"}} {
		if err := tv.block(b.kind, b.value, true); err != nil || strings.Contains(tv.read("canais.m3u"), b.gone) {
			t.Fatalf("%s still there after blocking %s %s (%v)", b.gone, b.kind, b.value, err)
		}
		if _, _, err := tv.importCatalog(); err != nil || strings.Contains(tv.read("canais.m3u"), b.gone) {
			t.Fatalf("the import brought %s back (%v)", b.gone, err)
		}
		if _, err := tv.check(); err != nil || strings.Contains(tv.read("canais.m3u"), b.gone) {
			t.Fatalf("the check brought %s back (%v)", b.gone, err)
		}
		if err := tv.block(b.kind, b.value, false); err != nil || !strings.Contains(tv.read("canais.m3u"), b.gone) {
			t.Fatalf("unblocking %s %s did not bring %s back (%v)", b.kind, b.value, b.gone, err)
		}
	}
	if tv.block("outro", "x", true) == nil || tv.block("canal", " ", true) == nil {
		t.Fatal("bad block accepted")
	}
}

func TestTVGuide(t *testing.T) {
	tv := newTVLab(t)
	n, err := tv.updateGuide()
	g := tv.read("guia.xml")
	if err != nil || n != 2 || strings.Contains(g, "tracker") || strings.Contains(g, "not ours") {
		t.Fatalf("%d %v\n%s", n, err, g)
	}
	shows, _, err := tv.shows(time.Now())
	if err != nil || len(shows["A.br"]) != 3 || shows["A.br"][0].Title != "F1 0 & mais" || shows["B.br"][0].Title != "F2 0 & mais" {
		t.Fatalf("%v %+v", err, shows)
	}
	if later, _, _ := tv.shows(time.Now().Add(time.Hour)); len(later["A.br"]) != 2 {
		t.Fatal("past shows are listed")
	}
	tv.feedsDown["F2"] = true // its channel keeps the guide it had
	if n, err = tv.updateGuide(); err != nil || n != 2 || !strings.Contains(tv.read("guia.xml"), "F2 0") {
		t.Fatalf("%d %v", n, err)
	}
	tv.feedsDown["F1"] = true
	if _, err = tv.updateGuide(); err == nil {
		t.Fatal("no guide at all must be an error")
	}
}

func TestTVAPI(t *testing.T) {
	tv := newTVLab(t)
	cfg := config{homelab: filepath.Dir(tv.dir), labDomain: "lab.home.arpa"}
	if err := setPassword(cfg.hashFile(), "a-long-enough-password"); err != nil {
		t.Fatal(err)
	}
	a := newApp(cfg)
	a.tv = tv.iptv
	gen, _ := passwordGeneration(cfg.hashFile())
	cookie := &http.Cookie{Name: cookieName, Value: a.sessions.create(gen)}
	h := a.routes()
	call := func(method, path, body, origin string) (int, string) {
		r := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if origin != "anonymous" {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	lab := "https://admin.lab.home.arpa"
	if code, _ := call("GET", "/api/tv", "", "anonymous"); code != 401 {
		t.Fatalf("without login: %d", code)
	}
	if code, _ := call("POST", "/api/tv/block", `{"kind":"canal","value":"D.br"}`, "https://evil.example"); code != 403 {
		t.Fatalf("cross-site: %d", code)
	}
	if code, b := call("POST", "/api/tv/guide", `{}`, lab); code != 200 || !strings.Contains(b, `"channels":2`) {
		t.Fatalf("%d %s", code, b)
	}
	if code, b := call("GET", "/api/tv", "", ""); code != 200 || !strings.Contains(b, `"now":{`) || !strings.Contains(b, `"next":{`) || !strings.Contains(b, `"ok":3`) {
		t.Fatalf("%d %s", code, b)
	}
	if code, b := call("GET", "/api/tv/guide?id="+url.QueryEscape("B.br"), "", ""); code != 200 || strings.Count(b, `"title"`) != 3 {
		t.Fatalf("%d %s", code, b)
	}
	tv.refresh = func() (string, error) { return "boom", errors.New("exit 1") }
	if code, b := call("POST", "/api/tv/block", `{"kind":"canal","value":"D.br"}`, lab); code != 200 || !strings.Contains(b, "Jellyfin não foi avisado") {
		t.Fatalf("%d %s", code, b)
	}
	if _, b := call("GET", "/api/tv", "", ""); !strings.Contains(b, `"blocked":[{"kind":"canal","value":"D.br","name":"Canal D"}]`) || !strings.Contains(b, `"groups":[{"name":"Brasil","count":2}]`) {
		t.Fatal(b)
	}
	tv.put(t, "catalogo.json", `[{"id":"E.us","group":"Filmes","lang":"eng","url":"SRV/e"},{"id":"S.es","group":"Filmes","lang":"spa","url":"SRV/s"}]`)
	if _, b := call("GET", "/api/tv/catalog", "", ""); !strings.Contains(b, `"total":2`) || strings.Count(b, `"count":1`) != 2 {
		t.Fatal(b)
	}
	if _, b := call("GET", "/api/tv/catalog?lang=spa&group=Filmes", "", ""); !strings.Contains(b, "S.es") || strings.Contains(b, "E.us") {
		t.Fatal(b)
	}
	tv.busy.Lock()
	if code, _ := call("POST", "/api/tv/check", `{}`, lab); code != 409 {
		t.Fatalf("two changes at once: %d", code)
	}
	tv.busy.Unlock()
	// a lab without Jellyfin
	a.tv = newIPTV(config{homelab: t.TempDir()})
	if code, b := call("GET", "/api/tv", "", ""); code != 200 || !strings.Contains(b, `"installed":false`) {
		t.Fatalf("%d %s", code, b)
	}
}
