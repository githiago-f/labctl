package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	cookieName = "lab_session"
	sessionTTL = 12 * time.Hour
)

var errNoPassword = errors.New("no admin password set")

// setPassword stores the bcrypt hash atomically (0600). Writing it changes the file's
// modification time, which invalidates every existing session.
func setPassword(path, pw string) error {
	h, err := bcrypt.GenerateFromPassword([]byte(pw), 12)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(h, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// passwordGeneration identifies the current password: sessions created under another
// generation are no longer valid.
func passwordGeneration(path string) (int64, error) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, errNoPassword
	}
	return st.ModTime().UnixNano(), nil
}

func checkPassword(path, pw string) bool {
	h, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(strings.TrimSpace(string(h))), []byte(pw)) == nil
}

type session struct {
	expires    time.Time
	generation int64
}

type sessions struct {
	mu   sync.Mutex
	byID map[string]session
}

func newSessions() *sessions { return &sessions{byID: map[string]session{}} }

func (s *sessions) create(generation int64) string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	id := hex.EncodeToString(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, v := range s.byID { // drop expired ones while we are here
		if now.After(v.expires) {
			delete(s.byID, k)
		}
	}
	s.byID[id] = session{expires: now.Add(sessionTTL), generation: generation}
	return id
}

func (s *sessions) valid(id string, generation int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.byID[id]
	if !ok {
		return false
	}
	if time.Now().After(v.expires) || v.generation != generation {
		delete(s.byID, id)
		return false
	}
	return true
}

func (s *sessions) drop(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byID, id)
}

// hostOnly strips a :port.
func hostOnly(h string) string {
	if i := strings.LastIndex(h, ":"); i > 0 && !strings.Contains(h[i:], "]") {
		return h[:i]
	}
	return h
}

// inLab reports whether host is the lab domain or one of its subdomains.
func inLab(host, domain string) bool {
	host = strings.ToLower(hostOnly(host))
	domain = strings.ToLower(domain)
	return host == domain || strings.HasSuffix(host, "."+domain)
}

// safeNext only allows redirects back to https pages of the lab (no open redirect).
func safeNext(next, domain string) string {
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "https" || !inLab(u.Host, domain) {
		return "/"
	}
	return u.String()
}
