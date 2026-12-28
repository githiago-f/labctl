package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeService is a service whose "container" can be started and stopped.
type fakeService struct {
	sync.Mutex
	up    bool
	calls []string
	fail  error
	slow  int // looks at /health that still say "Degraded"
}

func (f *fakeService) docker(verb, service string) error {
	f.Lock()
	defer f.Unlock()
	f.calls = append(f.calls, verb+" "+service)
	if f.fail != nil {
		return f.fail
	}
	f.up = verb == "start"
	return nil
}

func (f *fakeService) log() string {
	f.Lock()
	defer f.Unlock()
	return strings.Join(f.calls, ",")
}

func newSleepLab(t *testing.T) (*sleeper, *fakeService, *httptest.Server) {
	t.Helper()
	f := &fakeService{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.Lock()
		on := f.up
		degraded := on && r.URL.Path == "/health" && f.slow > 0
		if degraded {
			f.slow--
		}
		f.Unlock()
		if !on {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if degraded {
			io.WriteString(w, "Degraded")
			return
		}
		if r.URL.Path == "/slow" {
			time.Sleep(150 * time.Millisecond)
		}
		io.WriteString(w, r.Host+"|"+r.Header.Get("X-Forwarded-For")+"|"+r.URL.Path)
	}))
	t.Cleanup(up.Close)
	u, _ := url.Parse(up.URL + "/health")
	s := newSleeper("", u, 50*time.Millisecond, []string{"helper", "media"})
	s.docker, s.limit = f.docker, time.Second
	front := httptest.NewServer(s)
	t.Cleanup(front.Close)
	return s, f, front
}

func fetch(t *testing.T, addr string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, addr, nil)
	req.Host = "media.lab"
	req.Header.Set("X-Forwarded-For", "10.0.0.9")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func TestSleepWakesOnceAndRests(t *testing.T) {
	s, f, front := newSleepLab(t)
	if !s.resting() {
		t.Fatal("it starts asleep")
	}
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			// the visitor's address and host go on as the front proxy sent them
			if code, body := fetch(t, front.URL+"/web"); code != 200 || body != "media.lab|10.0.0.9|/web" {
				t.Errorf("%d %q", code, body)
			}
		})
	}
	wg.Wait()
	if got := f.log(); got != "start helper,start media" {
		t.Fatal(got)
	}
	s.look()
	if !s.isAwake() {
		t.Fatal("too early to sleep")
	}
	time.Sleep(60 * time.Millisecond)
	s.look()
	if got := f.log(); got != "start helper,start media,stop media,stop helper" || !s.resting() {
		t.Fatal(got)
	}
	if code, _ := fetch(t, front.URL+"/web"); code != 200 {
		t.Fatal("it wakes again")
	}
}

func TestSleepNotUnderARequest(t *testing.T) {
	s, f, front := newSleepLab(t)
	fetch(t, front.URL+"/")
	done := make(chan int)
	go func() { code, _ := fetch(t, front.URL+"/slow"); done <- code }()
	time.Sleep(80 * time.Millisecond) // longer than the idle time
	s.look()
	if code := <-done; code != 200 || strings.Contains(f.log(), "stop") {
		t.Fatal(code, f.log())
	}
}

func TestSleepNoticesOthers(t *testing.T) {
	s, f, _ := newSleepLab(t)
	f.docker("start", "media") // `docker compose up`, say
	s.look()
	if !s.isAwake() || strings.Contains(f.log(), "stop") {
		t.Fatal("it gets a whole idle time")
	}
	f.docker("stop", "media")
	s.look()
	if s.isAwake() {
		t.Fatal("it was stopped")
	}
}

func TestSleepFailureIsAProblem(t *testing.T) {
	s, f, front := newSleepLab(t)
	stopped := func() map[string]string {
		return map[string]string{"serviço media": "media parou (Exited (0))", "serviço caddy": "caddy parou (Exited (1))"}
	}
	p := stopped()
	expected(p, []*sleeper{s})
	if len(p) != 1 || p["serviço caddy"] == "" {
		t.Fatal(p)
	}
	f.fail = io.ErrUnexpectedEOF
	if code, _ := fetch(t, front.URL+"/"); code != http.StatusServiceUnavailable {
		t.Fatal(code)
	}
	p = stopped()
	expected(p, []*sleeper{s})
	if len(p) != 2 {
		t.Fatal("a service that cannot start is not resting", p)
	}
}

func TestParseSleepers(t *testing.T) {
	l, err := parseSleepers("127.0.0.1:1 http://127.0.0.1:2/health 15m a b; ")
	if err != nil || len(l) != 1 || l[0].name() != "b" || l[0].idle != 15*time.Minute {
		t.Fatal(l, err)
	}
	for _, bad := range []string{"x", "a:1 b 15m c", "a:1 http://b/ soon c", "a:1 http://b/ 5m"} {
		if _, err := parseSleepers(bad); err == nil {
			t.Error(bad)
		}
	}
	if l, err := parseSleepers(""); err != nil || len(l) != 0 {
		t.Fatal(l, err)
	}
}

func TestSleepWaitsWhileDegraded(t *testing.T) {
	_, f, front := newSleepLab(t)
	f.slow = 2
	if code, body := fetch(t, front.URL+"/web"); code != 200 || f.slow != 0 {
		t.Fatal(code, body, f.slow)
	}
}

func TestContainerName(t *testing.T) {
	if a, b := containerName("jellyfin"), containerName("/cadkit-robo"); a != "homelab-jellyfin-1" || b != "cadkit-robo" {
		t.Fatal(a, b)
	}
}
