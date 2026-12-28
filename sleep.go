package main

// The sleeper: a small proxy in front of services that are seldom used. It starts their
// containers when somebody asks for a page and stops them after a while without requests.
// It lives inside `labctl serve`, which is always on, so sleeping costs no extra container.
//
// SLEEP lists them, separated by ";", each with: the loopback address it answers on, the page
// that says the service is ready, the idle time, and the homelab services, in starting order
// ("/name" is a container of another project, by its name):
//
//	127.0.0.1:8092 http://127.0.0.1:8098/health 15m tv-clean jellyfin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

const wakeLimit = 90 * time.Second

type sleeper struct {
	listen   string
	ready    string // URL that answers 200 once the service works
	idle     time.Duration
	services []string // in starting order; stopped in reverse
	docker   func(verb, service string) error
	limit    time.Duration // most time to wake
	proxy    *httputil.ReverseProxy

	// op serialises starting and stopping. A request counts itself in active before it looks
	// at the state, and sleep checks active in the same step that marks it asleep, so nothing
	// is stopped under a request.
	op sync.Mutex

	mu     sync.Mutex
	awake  bool
	failed bool // the last start did not work
	active int
	last   time.Time // end of the last request
}

func parseSleepers(spec string) ([]*sleeper, error) {
	var res []*sleeper
	for part := range strings.SplitSeq(spec, ";") {
		f := strings.Fields(part)
		if len(f) == 0 {
			continue
		}
		if len(f) < 4 {
			return nil, fmt.Errorf("SLEEP: %q: want address, ready URL, idle time and services", part)
		}
		u, err := url.Parse(f[1])
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("SLEEP: bad URL %q", f[1])
		}
		idle, err := time.ParseDuration(f[2])
		if err != nil || idle <= 0 {
			return nil, fmt.Errorf("SLEEP: bad idle time %q", f[2])
		}
		res = append(res, newSleeper(f[0], u, idle, f[3:]))
	}
	return res, nil
}

func newSleeper(listen string, ready *url.URL, idle time.Duration, services []string) *sleeper {
	s := &sleeper{listen: listen, ready: ready.String(), idle: idle, services: services, docker: dockerService, limit: wakeLimit, last: time.Now()}
	target := &url.URL{Scheme: ready.Scheme, Host: ready.Host}
	s.proxy = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.Out.Host = r.In.Host
			// Only this machine's proxies reach the loopback address: what they say about
			// the visitor goes on unchanged, as if this proxy were not here.
			for _, h := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if v, ok := r.In.Header[h]; ok {
					r.Out.Header[h] = v
				}
			}
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() != nil {
				return // the visitor went away
			}
			log.Printf("sleep: %s: %v", s.name(), err)
			s.set(false) // it may have stopped: the next request starts it
			s.unavailable(w)
		},
	}
	return s
}

func containerName(service string) string {
	if name, ok := strings.CutPrefix(service, "/"); ok {
		return name
	}
	return "homelab-" + service + "-1"
}

// dockerService starts or stops a service's container without re-creating it.
func dockerService(verb, service string) error {
	args := []string{verb, containerName(service)}
	if verb == "stop" {
		args = []string{verb, "-t", "30", args[1]}
	}
	if out, err := run(time.Minute, nil, "docker", args...); err != nil {
		return fmt.Errorf("docker %s %s: %w: %s", verb, service, err, strings.TrimSpace(out))
	}
	return nil
}

func (s *sleeper) name() string { return s.services[len(s.services)-1] }

func (s *sleeper) unavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	http.Error(w, s.name()+" não conseguiu ligar; tente de novo em instantes", http.StatusServiceUnavailable)
}

func (s *sleeper) set(awake bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if awake {
		s.failed = false
		if !s.awake {
			s.last = time.Now() // started by something else: it gets a whole idle time
		}
	}
	s.awake = awake
}

func (s *sleeper) isAwake() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.awake
}

// resting says that being stopped is what is expected of the service.
func (s *sleeper) resting() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.awake && !s.failed
}

// ServeHTTP wakes the service and passes the request on. WebSockets stay inside this call, so
// an open one counts as use.
func (s *sleeper) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.active++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.active--
		s.last = time.Now()
		s.mu.Unlock()
	}()
	if err := s.wake(); err != nil {
		s.unavailable(w)
		return
	}
	s.proxy.ServeHTTP(w, r)
}

func (s *sleeper) answers(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.ready, nil)
	if err != nil {
		return false
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	// A .NET health page (Jellyfin's) answers 200 "Degraded" while the service still starts.
	body, err := io.ReadAll(io.LimitReader(res.Body, 64))
	return err == nil && res.StatusCode == http.StatusOK && !strings.HasPrefix(string(body), "Degraded")
}

// wake returns once the service answers. It does not depend on the request that asked: others
// wait for the same start.
func (s *sleeper) wake() error {
	if s.isAwake() {
		return nil
	}
	s.op.Lock()
	defer s.op.Unlock()
	if s.isAwake() {
		return nil
	}
	start := time.Now()
	err := s.start()
	if err != nil {
		log.Printf("sleep: %s did not wake: %v", s.name(), err)
		s.mu.Lock()
		s.failed = true
		s.mu.Unlock()
		return err
	}
	s.set(true)
	log.Printf("sleep: %s awake in %v", s.name(), time.Since(start).Round(10*time.Millisecond))
	return nil
}

func (s *sleeper) start() error {
	for _, c := range s.services {
		if err := s.docker("start", c); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.limit)
	defer cancel()
	for !s.answers(ctx) {
		select {
		case <-ctx.Done():
			return errors.New("it started but does not answer")
		case <-time.After(200 * time.Millisecond):
		}
	}
	return nil
}

// rest stops the service if nobody is using it and the last use was long enough ago.
func (s *sleeper) rest() {
	s.op.Lock()
	defer s.op.Unlock()
	s.mu.Lock()
	idle := s.awake && s.active == 0 && time.Since(s.last) >= s.idle
	if idle {
		s.awake = false // a request counted after this waits for op, then wakes it
	}
	s.mu.Unlock()
	if !idle {
		return
	}
	for _, c := range slices.Backward(s.services) {
		if err := s.docker("stop", c); err != nil {
			log.Printf("sleep: %v", err)
		}
	}
	log.Printf("sleep: %s asleep", s.name())
}

// look notices what was started or stopped by something else, then rests if it is time.
func (s *sleeper) look() {
	if s.op.TryLock() { // not in the middle of starting
		s.set(s.answers(context.Background()))
		s.op.Unlock()
	}
	s.rest()
}

func (s *sleeper) serve(every time.Duration) {
	go func() {
		for ; ; time.Sleep(every) {
			s.look()
		}
	}()
	srv := &http.Server{Addr: s.listen, Handler: s, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	log.Printf("sleep: %s on %s, stops after %v idle", s.name(), s.listen, s.idle)
	for ; ; time.Sleep(5 * time.Second) { // a taken port must not bring the admin page down
		log.Printf("sleep: %s: %v", s.name(), srv.ListenAndServe())
	}
}

// expected drops from the problems the services that are only asleep.
func expected(problems map[string]string, sleepers []*sleeper) {
	for _, s := range sleepers {
		if !s.resting() {
			continue
		}
		for _, c := range s.services {
			if strings.Contains(problems["serviço "+c], " parou (") {
				delete(problems, "serviço "+c)
			}
		}
	}
}
