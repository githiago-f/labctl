package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeGopush keeps topics and what was published, checking signatures as the real one does.
func fakeGopush(t *testing.T) (*notifier, func() []string) {
	owners := map[string]string{}
	got := make(chan [2]string, 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var in map[string]string
		json.Unmarshal(raw, &in)
		parts := strings.Split(r.URL.Path, "/") // "", api, topics, id, what
		owner := in["owner_public_key"]
		if len(parts) > 3 {
			owner = owners[parts[3]]
		}
		pub, _ := base64.StdEncoding.DecodeString(owner)
		sig, _ := base64.StdEncoding.DecodeString(r.Header.Get("X-Signature"))
		msg := strings.Join([]string{"POST", r.URL.Path, r.Header.Get("X-Signature-Timestamp"), r.Header.Get("X-Signature-Nonce"), string(raw)}, "\n")
		if len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, []byte(msg), sig) {
			w.WriteHeader(403)
			return
		}
		switch {
		case len(parts) == 3:
			owners[in["id"]] = owner
			io.WriteString(w, `{"id":"x","device_id":"DEV"}`)
		case r.Header.Get("X-Device-ID") != "DEV":
			w.WriteHeader(401)
		case parts[4] == "invites":
			io.WriteString(w, `{"access_code":"CODE"}`)
		default:
			got <- [2]string{parts[3], in["ciphertext"]}
			w.WriteHeader(202)
		}
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, ".env"), []byte("LAB_IP=192.168.0.9\n"), 0o600)
	n := newNotifier(config{homelab: dir})
	n.server = func() string { return srv.URL }
	n.wait = time.Millisecond
	return n, func() []string {
		var out []string
		for {
			select {
			case m := <-got:
				k, err := n.keys(m[0])
				if err != nil {
					t.Fatal(err)
				}
				key, _ := base64.RawURLEncoding.DecodeString(k.GroupKey)
				raw, _ := base64.RawURLEncoding.DecodeString(m[1])
				block, _ := aes.NewCipher(key)
				gcm, _ := cipher.NewGCM(block)
				plain, err := gcm.Open(nil, raw[:12], raw[12:], nil)
				if err != nil {
					t.Fatal(err)
				}
				out = append(out, m[0]+" "+string(plain))
			case <-time.After(300 * time.Millisecond):
				return out
			}
		}
	}
}

func TestNotify(t *testing.T) {
	n, got := fakeGopush(t)
	if err := n.send(topicTV, message{Title: "TV", Body: "a\nb", Thread: "canais"}); err != nil {
		t.Fatal(err)
	}
	n.failedLogin("192.168.0.50")
	n.failedLogin("192.168.0.50")
	if s := got(); len(s) != 2 || s[0] != `lab-tv {"title":"TV","body":"a\nb","thread":"canais"}` || !strings.Contains(s[1], "192.168.0.50") {
		t.Fatalf("%q", s)
	}
	if fi, err := os.Stat(filepath.Join(n.dir, "topics", "lab-tv.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	link, err := n.invite(topicHealth)
	if err != nil {
		t.Fatal(err)
	}
	frag, ok := strings.CutPrefix(link, "https://192.168.0.9/#join=")
	b, err := base64.RawURLEncoding.DecodeString(frag)
	if !ok || err != nil || !strings.Contains(string(b), `"access_code":"CODE"`) || !strings.Contains(string(b), `"topic_id":"lab-saude"`) {
		t.Fatalf("%s %s", link, b)
	}
	if err := newNotifier(config{homelab: t.TempDir()}).send(topicTV, message{}); !errors.Is(err, errNoGopush) {
		t.Fatalf("a lab without gopush: %v", err)
	}
}

func TestHealth(t *testing.T) {
	h := newHealth(healthState{})
	look := func(now map[string]string, began, ended int) {
		t.Helper()
		b, e := h.look(now)
		if len(b) != began || len(e) != ended {
			t.Fatalf("began %v, ended %v", b, e)
		}
		h.done(now, b, e, time.Now())
	}
	down := map[string]string{"serviço caddy": "caddy parou"}
	ok := map[string]string{}
	look(down, 0, 0)
	look(down, 0, 0)
	look(ok, 0, 0) // a service being updated
	look(down, 0, 0)
	look(down, 0, 0)
	if b, _ := h.look(down); len(b) != 1 { // not told: gopush did not answer
		t.Fatal(b)
	}
	look(down, 1, 0)
	look(down, 0, 0)
	h = newHealth(h.healthState) // labctl restarted
	look(ok, 0, 0)
	look(ok, 0, 0)
	look(ok, 0, 1)
	look(ok, 0, 0)
}

func TestHealthReading(t *testing.T) {
	p := serviceProblems("caddy\trunning\tUp 17 hours\njellyfin\trunning\tUp 2 hours (unhealthy)\ngopush\texited\tExited (1) 3 minutes ago\n" +
		"labctl\trestarting\tRestarting (1) 5 seconds ago\nadguardhome\trunning\tUp 4 seconds\ngluetun\trunning\tUp About a minute (healthy)\n")
	if len(p) != 4 || p["serviço jellyfin"] == "" || !strings.Contains(p["serviço gopush"], "parou") || p["serviço labctl"] == "" || p["serviço adguardhome"] == "" {
		t.Fatal(p)
	}
	if f := memoryFree("MemTotal: 1000 kB\nMemFree: 10 kB\nMemAvailable:  60 kB\n"); f != 6 {
		t.Fatal(f)
	}
}
