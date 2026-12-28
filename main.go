// labctl: the home lab's admin page. It listens on loopback only; Caddy publishes it to the
// LAN (private ranges and WireGuard only) and also uses it to protect AdGuard (forward_auth),
// so one login covers both. The password is a bcrypt hash in $HOMELAB_DIR/admin.hash, set
// with `labctl passwd` (stdin) — normally by `lab-rotate` from the desktop, through Proton
// Pass. Changing it logs every session out. It also keeps LAB_IP in .env equal to the
// box's LAN address (checked every minute), so a new DHCP lease after a reboot fixes itself.
//
//	labctl serve     run the web UI (default)
//	labctl tv-clean  serve Pluto TV's channels without the jumps of their ad breaks (tvclean.go)
//	labctl tv-import bring the catalogue's channels, as the tv tab's button does
//	labctl invite    links that let a device read the lab's notifications (notify.go)
//	labctl passwd    read a new password from stdin and store its hash
package main

import (
	"bufio"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type config struct {
	listen      string // loopback address the UI listens on
	homelab     string // ~/homelab on the host, mounted at the same path
	wgDir       string // /etc/wireguard
	labDomain   string // lab.home.arpa
	adguardURL  string // http://127.0.0.1:3000
	jellyfinURL string // through the sleeper, which wakes it; empty: always on
	ipPort      string // Caddy also serves this page at https://<LAB_IP>:<ipPort>
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func loadConfig() config {
	return config{
		listen:      env("LISTEN", "127.0.0.1:8090"),
		homelab:     env("HOMELAB_DIR", "/homelab"),
		wgDir:       env("WG_DIR", "/etc/wireguard"),
		labDomain:   env("LAB_DOMAIN", "lab.home.arpa"),
		adguardURL:  env("ADGUARD_URL", "http://127.0.0.1:3000"),
		jellyfinURL: env("JELLYFIN_URL", ""),
		ipPort:      env("ADMIN_IP_PORT", "8443"),
	}
}

func (c config) hashFile() string { return filepath.Join(c.homelab, "admin.hash") }

// ipHost reports whether host is the page's address on the bare LAN IP
// (https://<LAB_IP>:<ipPort>, for devices that do not use the lab's DNS). LAB_IP is read
// from .env each time, since it is kept up to date while labctl runs.
func (c config) ipHost(host string) bool {
	vals, _, err := readEnv(filepath.Join(c.homelab, ".env"))
	if err != nil || vals["LAB_IP"] == "" || c.ipPort == "" {
		return false
	}
	return strings.EqualFold(host, vals["LAB_IP"]+":"+c.ipPort)
}

func main() {
	cfg := loadConfig()
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "serve":
		serve(cfg)
	case "tv-clean":
		serveClean(env("LISTEN", ":8097"))
	case "tv-import":
		out, err := newIPTV(cfg).importAll()
		if err != nil {
			fmt.Fprintln(os.Stderr, "labctl tv-import:", err)
			os.Exit(1)
		}
		fmt.Printf("%d channels added, %d offered %s\n", out["added"], out["offered"], out["note"])
	case "invite":
		if err := invites(cfg, os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "labctl invite:", err)
			os.Exit(1)
		}
	case "passwd":
		if err := passwd(cfg); err != nil {
			fmt.Fprintln(os.Stderr, "labctl passwd:", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, "usage: labctl [serve|passwd|tv-clean|tv-import|invite [device...]]")
		os.Exit(2)
	}
}

func passwd(cfg config) error {
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return fmt.Errorf("no password on stdin")
	}
	pw := strings.TrimRight(line, "\r\n")
	if len(pw) < 16 {
		return fmt.Errorf("password must be at least 16 characters")
	}
	if err := setPassword(cfg.hashFile(), pw); err != nil {
		return err
	}
	fmt.Println("admin password updated; all sessions logged out")
	if err := newNotifier(cfg).send(topicAdmin, message{Title: "Senha do painel trocada", Body: "Todas as sessões foram encerradas.", Thread: "senha", Alert: true}); err != nil && !errors.Is(err, errNoGopush) {
		fmt.Fprintln(os.Stderr, "not notified:", err)
	}
	return nil
}

func serve(cfg config) {
	app := newApp(cfg)
	sleepers, err := parseSleepers(env("SLEEP", ""))
	if err != nil {
		log.Fatal(err)
	}
	for _, s := range sleepers {
		go s.serve(15 * time.Second)
	}
	go cfg.watchLabIP(time.Minute, app.notify)
	go app.watchHealth(time.Minute, sleepers)
	go app.tv.syncList()
	go app.tv.watchGuide(12 * time.Hour)
	go app.tv.watchChannels(6 * time.Hour)
	srv := &http.Server{
		Addr:              cfg.listen,
		Handler:           app.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("labctl listening on %s (homelab %s, domain %s)", cfg.listen, cfg.homelab, cfg.labDomain)
	log.Fatal(srv.ListenAndServe())
}
