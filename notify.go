package main

// Notifications to the lab's gopush (end-to-end encrypted: it stores only ciphertext), one
// topic per subject. labctl creates the topics the first time it has something to say; its
// keys are in $HOMELAB_DIR/notify/topics, in the gopush CLI's format. `labctl invite` prints
// the links that let a device read them.

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	topicTV     = "lab-tv"    // what the TV monitor changed
	topicHealth = "lab-saude" // containers, disk, memory, internet, reboots
	topicAdmin  = "lab-admin" // what was changed on this page, and failed logins
)

var topics = []string{topicTV, topicHealth, topicAdmin}

var errNoGopush = errors.New("gopush is not installed in this lab")

type notifier struct {
	homelab string
	dir     string
	server  func() string // "" without gopush
	web     *http.Client
	wait    time.Duration // between attempts
	mu      sync.Mutex    // one topic creation at a time

	loginMu   sync.Mutex
	lastLogin time.Time // of the last failed login that was told
}

// topicKeys is the gopush CLI's file.
type topicKeys struct {
	PrivateKey   string `json:"private_key"`
	PublicKey    string `json:"public_key"`
	DeviceID     string `json:"device_id"`
	GroupKey     string `json:"group_key"`
	LastSequence int64  `json:"last_sequence"`
}

func newNotifier(c config) *notifier {
	return &notifier{
		homelab: c.homelab,
		dir:     filepath.Join(c.homelab, "notify"),
		web:     &http.Client{Timeout: 15 * time.Second},
		wait:    20 * time.Second,
		server: func() string {
			if _, err := os.Stat(filepath.Join(c.homelab, "gopush", "Dockerfile")); err != nil {
				return ""
			}
			vals, _, _ := readEnv(filepath.Join(c.homelab, ".env"))
			port := vals["GOPUSH_PORT"]
			if port == "" {
				port = "8088"
			}
			return "http://127.0.0.1:" + port
		},
	}
}

// call is one signed request (gopush's README, "API signing").
func (n *notifier) call(k topicKeys, path string, body, out any) error {
	server := n.server()
	if server == "" {
		return errNoGopush
	}
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			return err
		}
	}
	priv, err := base64.StdEncoding.DecodeString(k.PrivateKey)
	if err != nil || len(priv) != ed25519.PrivateKeySize {
		return errors.New("bad private key")
	}
	path = "/api" + path
	req, err := http.NewRequest(http.MethodPost, server+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	ts, nonce := strconv.FormatInt(time.Now().Unix(), 10), base64.RawURLEncoding.EncodeToString(random(18))
	sig := ed25519.Sign(priv, []byte(strings.Join([]string{"POST", path, ts, nonce, string(raw)}, "\n")))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Signature", base64.StdEncoding.EncodeToString(sig))
	req.Header.Set("X-Signature-Timestamp", ts)
	req.Header.Set("X-Signature-Nonce", nonce)
	if k.DeviceID != "" {
		req.Header.Set("X-Device-ID", k.DeviceID)
	}
	res, err := n.web.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("gopush: %s: %s", res.Status, strings.TrimSpace(string(b)))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

func random(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

// keys are this box's keys of a topic, which is created the first time.
func (n *notifier) keys(topic string) (topicKeys, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	var k topicKeys
	path := filepath.Join(n.dir, "topics", topic+".json")
	err := readJSON(path, &k)
	if !errors.Is(err, os.ErrNotExist) {
		return k, err
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return k, err
	}
	k = topicKeys{PrivateKey: base64.StdEncoding.EncodeToString(priv), PublicKey: base64.StdEncoding.EncodeToString(pub),
		GroupKey: base64.RawURLEncoding.EncodeToString(random(32))}
	var created struct {
		DeviceID string `json:"device_id"`
	}
	if err := n.call(k, "/topics", map[string]string{"id": topic, "owner_public_key": k.PublicKey}, &created); err != nil {
		return k, fmt.Errorf("topic %s: %w", topic, err)
	}
	k.DeviceID = created.DeviceID
	return k, n.save(filepath.Join("topics", topic+".json"), k)
}

// save writes a file of the notify folder in one step, readable by root only.
func (n *notifier) save(name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(n.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// message is what the phone shows. Messages of a topic with the same thread are one
// notification there, updated in place; Alert makes a sound even then (gopush's README, "Messages").
type message struct {
	Title  string `json:"title"`
	Body   string `json:"body"`
	Thread string `json:"thread,omitempty"`
	Alert  bool   `json:"alert,omitempty"`
}

func (n *notifier) send(topic string, m message) error {
	k, err := n.keys(topic)
	if err != nil {
		return err
	}
	key, err := base64.RawURLEncoding.DecodeString(k.GroupKey)
	if err != nil {
		return err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	text, err := json.Marshal(m)
	if err != nil {
		return err
	}
	nonce := random(gcm.NonceSize())
	return n.call(k, "/topics/"+topic+"/notifications",
		map[string]string{"ciphertext": base64.RawURLEncoding.EncodeToString(gcm.Seal(nonce, nonce, text, nil))}, nil)
}

// tell sends in the background: nothing on the page waits for a notification or fails with it.
func (n *notifier) tell(topic string, m message) {
	go func() {
		var err error
		for range 3 {
			if err = n.send(topic, m); err == nil || errors.Is(err, errNoGopush) {
				return
			}
			time.Sleep(n.wait)
		}
		log.Printf("notify %s: %v", topic, err)
	}()
}

// failedLogin tells at most once every 10 minutes, so that guessing does not flood the phone.
func (n *notifier) failedLogin(from string) {
	n.loginMu.Lock()
	defer n.loginMu.Unlock()
	if time.Since(n.lastLogin) < 10*time.Minute {
		return
	}
	n.lastLogin = time.Now()
	n.tell(topicAdmin, message{Title: "Senha errada no painel", Body: "Tentativa de entrar vinda de " + clip(from, 60), Thread: "login", Alert: true})
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// invite is a link that adds one device to a topic: single use, 15 minutes. The code and the
// topic's key are in its #fragment, which browsers do not send to any server.
func (n *notifier) invite(topic string) (string, error) {
	k, err := n.keys(topic)
	if err != nil {
		return "", err
	}
	var out struct {
		AccessCode string `json:"access_code"`
	}
	if err := n.call(k, "/topics/"+topic+"/invites", nil, &out); err != nil {
		return "", err
	}
	vals, _, err := readEnv(filepath.Join(n.homelab, ".env"))
	if err != nil {
		return "", err
	}
	host := vals["LAB_IP"]
	if p := vals["CADDY_HTTPS_PORT"]; p != "" && p != "443" {
		host += ":" + p
	}
	b, err := json.Marshal(map[string]string{"topic_id": topic, "access_code": out.AccessCode, "group_key": k.GroupKey})
	return "https://" + host + "/#join=" + base64.RawURLEncoding.EncodeToString(b), err
}

// invites prints one link per topic for each device.
func invites(cfg config, devices []string) error {
	n := newNotifier(cfg)
	if len(devices) == 0 {
		devices = []string{"aparelho"}
	}
	for _, d := range devices {
		fmt.Printf("\n%s\n", d)
		for _, t := range topics {
			link, err := n.invite(t)
			if err != nil {
				return err
			}
			fmt.Printf("  %s: %s\n", t, link)
		}
	}
	fmt.Println("\nEach link works once, for 15 minutes.")
	return nil
}
