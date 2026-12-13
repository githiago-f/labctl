package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// run executes a command with a timeout and returns combined output.
func run(timeout time.Duration, env []string, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// ---------------------------------------------------------------- docker compose

type service struct {
	Name   string
	State  string
	Status string
	Health string
}

func (c config) compose(args ...string) []string {
	return append([]string{"compose", "--project-directory", c.homelab}, args...)
}

// parseComposePS reads `docker compose ps --format json`: one JSON object per line
// (newer compose) or a single JSON array (older).
func parseComposePS(out string) []service {
	type row struct{ Service, State, Status, Health string }
	var rows []row
	trimmed := strings.TrimSpace(out)
	if strings.HasPrefix(trimmed, "[") {
		_ = json.Unmarshal([]byte(trimmed), &rows)
	} else {
		sc := bufio.NewScanner(strings.NewReader(trimmed))
		for sc.Scan() {
			var r row
			if json.Unmarshal(sc.Bytes(), &r) == nil && r.Service != "" {
				rows = append(rows, r)
			}
		}
	}
	svcs := make([]service, 0, len(rows))
	for _, r := range rows {
		svcs = append(svcs, service{Name: r.Service, State: r.State, Status: r.Status, Health: r.Health})
	}
	sort.Slice(svcs, func(i, j int) bool { return svcs[i].Name < svcs[j].Name })
	return svcs
}

func (c config) services() ([]service, error) {
	out, err := run(20*time.Second, nil, "docker", c.compose("ps", "--all", "--format", "json")...)
	if err != nil {
		return nil, fmt.Errorf("docker compose ps: %v: %s", err, out)
	}
	return parseComposePS(out), nil
}

func (c config) knownService(name string) bool {
	svcs, err := c.services()
	if err != nil {
		return false
	}
	for _, s := range svcs {
		if s.Name == name {
			return true
		}
	}
	return false
}

func (c config) restart(name string) (string, error) {
	return run(2*time.Minute, nil, "docker", c.compose("restart", name)...)
}

func (c config) logs(name string) (string, error) {
	return run(20*time.Second, nil, "docker", c.compose("logs", "--tail", "200", "--no-color", name)...)
}

// apply re-creates what changed after a settings edit, then re-checks AdGuard.
func (c config) apply() (string, error) {
	vals, _, err := readEnv(filepath.Join(c.homelab, ".env"))
	if err != nil {
		return "", err
	}
	args := c.profiles(vals)
	args = append(args, "up", "-d", "--remove-orphans")
	out, err := run(5*time.Minute, nil, "docker", c.compose(args...)...)
	if err != nil {
		return out, err
	}
	b, err := c.bootstrapAdguard(vals)
	return out + b, err
}

// profiles are the optional services that are on: the Proton VPN when its key is set,
// gopush when setup installed its source, the ztask worker when its binary is there.
func (c config) profiles(vals map[string]string) []string {
	var args []string
	if vals["PROTON_WIREGUARD_PRIVATE_KEY"] != "" {
		args = append(args, "--profile", "vpn")
	}
	if _, err := os.Stat(filepath.Join(c.homelab, "gopush", "Dockerfile")); err == nil {
		args = append(args, "--profile", "gopush")
	}
	if _, err := os.Stat(filepath.Join(c.homelab, "ztask-worker", "bin", "ztask")); err == nil {
		args = append(args, "--profile", "ztask-worker")
	}
	return args
}

func (c config) bootstrapAdguard(vals map[string]string) (string, error) {
	return run(3*time.Minute, []string{"ADGUARD_URL=" + c.adguardURL, "LAB_DOMAIN=" + vals["LAB_DOMAIN"],
		"LAB_IP=" + vals["LAB_IP"], "ADGUARD_ALLOWED_CLIENTS=" + vals["ADGUARD_ALLOWED_CLIENTS"]},
		"bash", filepath.Join(c.homelab, "bootstrap-adguard.sh"))
}

// ---------------------------------------------------------------- LAB_IP

// lanIP is the address this box uses to reach the internet: its LAN address (no packet
// is sent; labctl runs on the host network).
func lanIP() string {
	conn, err := net.Dial("udp4", "1.1.1.1:53")
	if err != nil {
		return ""
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).IP.String()
}

// syncLabIP keeps LAB_IP in .env equal to the box's current LAN address (DHCP may hand out
// another one after a reboot), points AdGuard's lab names at it and re-creates Caddy. LAB_IP_AUTO=off keeps
// a hand-set value. Returns whether it changed something.
func (c config) syncLabIP(detect func() string) (bool, error) {
	path := filepath.Join(c.homelab, ".env")
	vals, _, err := readEnv(path)
	if err != nil {
		return false, err
	}
	if strings.EqualFold(vals["LAB_IP_AUTO"], "off") {
		return false, nil
	}
	ip := detect()
	if ip == "" || ip == vals["LAB_IP"] {
		return false, nil
	}
	if err := writeEnv(path, map[string]string{"LAB_IP": ip}); err != nil {
		return false, err
	}
	log.Printf("LAB_IP changed %q -> %s; updating AdGuard's lab names", vals["LAB_IP"], ip)
	vals["LAB_IP"] = ip
	out, err := c.bootstrapAdguard(vals)
	if err != nil {
		return true, fmt.Errorf("bootstrap-adguard: %v: %s", err, out)
	}
	// Caddy serves gopush at https://LAB_IP: re-create it so it picks up the new address
	// (devices that installed gopush from the old address must open the new one)
	if out, err := run(2*time.Minute, nil, "docker", c.compose("up", "-d", "caddy")...); err != nil {
		log.Printf("LAB_IP changed but caddy was not re-created: %v: %s", err, out)
	}
	return true, nil
}

func (c config) watchLabIP(every time.Duration) {
	for {
		if _, err := c.syncLabIP(lanIP); err != nil {
			log.Printf("LAB_IP sync: %v", err)
		}
		time.Sleep(every)
	}
}

// ---------------------------------------------------------------- .env

// readEnv returns the values and the original lines (comments kept for rewriting).
func readEnv(path string) (map[string]string, []string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	vals := map[string]string{}
	for _, l := range lines {
		if k, v, ok := envLine(l); ok {
			vals[k] = v
		}
	}
	return vals, lines, nil
}

var envKey = regexp.MustCompile(`^([A-Z][A-Z0-9_]*)=(.*)$`)

func envLine(l string) (string, string, bool) {
	m := envKey.FindStringSubmatch(l)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// writeEnv updates the given keys in place, keeping comments and order; values may not
// contain newlines.
func writeEnv(path string, updates map[string]string) error {
	_, lines, err := readEnv(path)
	if err != nil {
		return err
	}
	for k, v := range updates {
		if strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("%s: value must be one line", k)
		}
	}
	seen := map[string]bool{}
	for i, l := range lines {
		if k, _, ok := envLine(l); ok {
			if v, upd := updates[k]; upd {
				lines[i] = k + "=" + v
				seen[k] = true
			}
		}
	}
	for k, v := range updates {
		if !seen[k] {
			lines = append(lines, k+"="+v)
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	// labctl runs as root: keep the file owned by the user, or setup.sh can no longer read it
	if fi, err := os.Stat(path); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			_ = os.Lchown(tmp, int(st.Uid), int(st.Gid))
		}
	}
	return os.Rename(tmp, path)
}

// ---------------------------------------------------------------- WireGuard

type peer struct {
	Name          string
	Address       string
	PublicKey     string
	LastHandshake string
	Transfer      string
}

var peerName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

// parsePeers reads the "# peer: <name>" blocks that wg-peer writes into wg0.conf.
func parsePeers(conf string) []peer {
	var peers []peer
	var cur *peer
	sc := bufio.NewScanner(strings.NewReader(conf))
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		switch {
		case strings.HasPrefix(l, "# peer: "):
			peers = append(peers, peer{Name: strings.TrimPrefix(l, "# peer: ")})
			cur = &peers[len(peers)-1]
		case cur != nil && strings.HasPrefix(l, "PublicKey = "):
			cur.PublicKey = strings.TrimPrefix(l, "PublicKey = ")
		case cur != nil && strings.HasPrefix(l, "AllowedIPs = "):
			cur.Address = strings.TrimPrefix(l, "AllowedIPs = ")
		}
	}
	return peers
}

// mergeDump adds handshake/transfer from `wg show wg0 dump` (tab separated; peer lines:
// pubkey psk endpoint allowed-ips latest-handshake rx tx keepalive).
func mergeDump(peers []peer, dump string, now time.Time) {
	byKey := map[string][]string{}
	for i, l := range strings.Split(strings.TrimSpace(dump), "\n") {
		f := strings.Split(l, "\t")
		if i == 0 || len(f) < 7 {
			continue
		}
		byKey[f[0]] = f
	}
	for i := range peers {
		f, ok := byKey[peers[i].PublicKey]
		if !ok {
			continue
		}
		if ts, _ := strconv.ParseInt(f[4], 10, 64); ts > 0 {
			peers[i].LastHandshake = now.Sub(time.Unix(ts, 0)).Round(time.Second).String() + " ago"
		} else {
			peers[i].LastHandshake = "never"
		}
		rx, _ := strconv.ParseInt(f[5], 10, 64)
		tx, _ := strconv.ParseInt(f[6], 10, 64)
		peers[i].Transfer = fmt.Sprintf("↓ %s ↑ %s", bytesHuman(rx), bytesHuman(tx))
	}
}

func bytesHuman(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func (c config) peers() ([]peer, bool) {
	data, err := os.ReadFile(filepath.Join(c.wgDir, "wg0.conf"))
	if err != nil {
		return nil, false
	}
	peers := parsePeers(string(data))
	dump, err := run(5*time.Second, nil, "wg", "show", "wg0", "dump")
	up := err == nil
	if up {
		mergeDump(peers, dump, time.Now())
	}
	return peers, up
}

func (c config) wgPeer(args ...string) (string, error) {
	return run(30*time.Second, []string{"HOMELAB_DIR=" + c.homelab, "WG_DIR=" + c.wgDir},
		"bash", append([]string{filepath.Join(c.homelab, "wg-peer")}, args...)...)
}

func (c config) clientConf(name string) (string, error) {
	data, err := os.ReadFile(filepath.Join(c.homelab, "wireguard", name+".conf"))
	return string(data), err
}

func qrSVG(text string) (string, error) {
	cmd := exec.Command("qrencode", "-t", "SVG", "-m", "2", "-o", "-")
	cmd.Stdin = strings.NewReader(text)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", err
	}
	s := out.String()
	if i := strings.Index(s, "<svg"); i >= 0 { // drop the XML prolog for inline use
		s = s[i:]
	}
	return s, nil
}
