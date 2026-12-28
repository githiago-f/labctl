package main

// The TV monitor: every few hours it plays each channel the way Jellyfin does, with the ffmpeg
// inside Jellyfin's container, and wants image and sound. A playlist that answers is not enough:
// plenty of streams have a good playlist and nothing a TV can show.

import (
	"cmp"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	tvStrikes  = 2  // tests in a row a channel has to fail, hours apart, to leave the TVs by itself
	tvHistory  = 28 // tests kept per channel: a week
	tvChanges  = 60 // changes kept for the page
	tvParallel = 3  // streams played at once: the house is using the same internet
)

// tvProgress is the test that is running now.
type tvProgress struct {
	sync.Mutex
	running     bool
	done, total int
}

// tvMonitor is monitor.json.
type tvMonitor struct {
	Finished time.Time  `json:"finished,omitzero"`
	OK       int        `json:"ok"`
	Total    int        `json:"total"`
	Error    string     `json:"error,omitempty"` // why the last round changed nothing
	Changes  []tvChange `json:"changes"`         // newest first
}

type tvChange struct {
	Time time.Time `json:"time"`
	Name string    `json:"name"`
	What string    `json:"what"`
	OK   bool      `json:"ok"`
}

// ---------------------------------------------------------------- playing one stream

var (
	ffmpegSizes = regexp.MustCompile(`video:(\d+)[kK]i?B audio:(\d+)[kK]i?B`)
	ffmpegHTTP  = regexp.MustCompile(`Server returned (\d{3}|[45]XX)|HTTP error (\d{3})`)
	playing     = make(chan struct{}, tvParallel)
)

// inJellyfin runs a program in Jellyfin's container. Asking for a page first wakes it when it
// is asleep (sleep.go), and counts as use, so it does not fall asleep in the middle of a round.
func (c config) inJellyfin(limit time.Duration, args ...string) (string, error) {
	if c.jellyfinURL != "" {
		client := &http.Client{Timeout: wakeLimit + 10*time.Second}
		res, err := client.Get(c.jellyfinURL + "/health")
		if err != nil {
			return "", err
		}
		res.Body.Close()
	}
	return run(limit, nil, "docker", c.compose(append([]string{"exec", "-T", "jellyfin"}, args...)...)...)
}

func (c config) jellyfinReady() error {
	if out, err := c.inJellyfin(30*time.Second, "/usr/lib/jellyfin-ffmpeg/ffmpeg", "-version"); err != nil {
		return fmt.Errorf("o Jellyfin não está rodando: %s", strings.TrimSpace(out+" "+err.Error()))
	}
	return nil
}

// jellyfinPlays copies 6 seconds of a stream into MPEG-TS, as Jellyfin does for a TV, choosing
// the same image and sound. ffmpeg can ignore a polite stop, hence the -k.
func (c config) jellyfinPlays(addr string) error {
	playing <- struct{}{}
	defer func() { <-playing }()
	out, err := c.inJellyfin(70*time.Second, "timeout", "-k", "2", "45", "/usr/lib/jellyfin-ffmpeg/ffmpeg",
		"-nostdin", "-hide_banner", "-v", "info", "-nostats", "-analyzeduration", "3000000",
		"-user_agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Safari/537.36",
		"-fflags", "+genpts", "-f", "hls", "-i", addr, "-sn", "-dn", "-t", "6", "-c", "copy", "-f", "mpegts", "-y", "/dev/null")
	return played(out, err)
}

// played reads ffmpeg's report.
func played(out string, err error) error {
	if m := ffmpegSizes.FindStringSubmatch(out); m != nil {
		switch {
		case m[1] == "0" && m[2] == "0":
			return errors.New("sem imagem nem som")
		case m[1] == "0":
			return errors.New("sem imagem")
		case m[2] == "0":
			return errors.New("sem som")
		}
		return nil // what came is good, even if ffmpeg grumbled at the end
	}
	if m := ffmpegHTTP.FindStringSubmatch(out); m != nil {
		return errors.New("HTTP " + cmp.Or(m[1], m[2]))
	}
	if err == nil {
		return errors.New("sem imagem nem som")
	}
	if s := err.Error(); strings.Contains(s, "124") || strings.Contains(s, "137") || strings.Contains(s, "killed") {
		return errors.New("trava: 6 s de vídeo não chegaram em 45 s")
	}
	return errors.New("o Jellyfin não consegue abrir")
}

// test: the light probe first (it also keeps playlists off the LAN), then the real thing.
func (t *iptv) test(addr string) error {
	if err := t.probe(addr); err != nil {
		return err
	}
	return t.decode(addr)
}

// ---------------------------------------------------------------- channels

func (c tvChannel) uptime() int {
	if c.History == "" {
		return 100
	}
	return 100 * strings.Count(c.History, "+") / len(c.History)
}

func (c tvChannel) state() string {
	switch {
	case !c.OK:
		return "down"
	case c.Fails > 0:
		return "unstable"
	}
	return "ok"
}

func (c *tvChannel) record(err error, now time.Time) {
	mark := "+"
	c.Error, c.Checked = "", now
	if err == nil {
		c.Fails = 0
	} else {
		mark, c.Error = "-", err.Error()
		c.Fails++
	}
	c.History += mark
	c.History = c.History[max(0, len(c.History)-tvHistory):]
}

// ---------------------------------------------------------------- a round

func (t *iptv) monitor() (m tvMonitor, err error) {
	m.Changes = []tvChange{}
	if err = readJSON(t.path("monitor.json"), &m); errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return m, err
}

// monitorView is the monitor for the page.
func (t *iptv) monitorView() map[string]any {
	m, err := t.monitor()
	if err != nil {
		m.Error = err.Error()
	}
	t.mon.Lock()
	defer t.mon.Unlock()
	v := map[string]any{"running": t.mon.running, "done": t.mon.done, "testing": t.mon.total,
		"ok": m.OK, "total": m.Total, "error": m.Error, "changes": m.Changes}
	if !m.Finished.IsZero() {
		v["finished"] = m.Finished
	}
	return v
}

func (t *iptv) begin() bool {
	t.mon.Lock()
	defer t.mon.Unlock()
	if t.mon.running {
		return false
	}
	t.mon.running, t.mon.done, t.mon.total = true, 0, 0
	return true
}

// round is one test of everything, after begin: its result goes to monitor.json, and Jellyfin
// reads the list again only when it changed.
func (t *iptv) round(strikes int) {
	defer debug.FreeOSMemory()
	defer func() {
		t.mon.Lock()
		t.mon.running = false
		t.mon.Unlock()
	}()
	before, _ := os.ReadFile(t.path("canais.m3u"))
	ok, total, changes, err := t.check(strikes)
	t.busy.Lock()
	defer t.busy.Unlock()
	m, merr := t.monitor()
	if merr != nil {
		log.Printf("iptv: %v (starting it again)", merr)
		m = tvMonitor{}
	}
	failedBefore, asked := m.Error != "", strikes == 1 || m.Finished.IsZero()
	m.Finished, m.Error = time.Now(), ""
	if err != nil {
		m.Error = err.Error()
		if !failedBefore { // it tries again every hour: once is enough
			t.tell(message{Title: "Canais não testados", Body: m.Error, Thread: "canais"})
		}
		log.Printf("iptv: channels not tested: %v", err)
	} else {
		m.OK, m.Total = ok, total
		m.Changes = append(changes, m.Changes...)
		m.Changes = m.Changes[:min(len(m.Changes), tvChanges)]
		log.Printf("iptv: %d of %d channels play, %d changes", ok, total, len(changes))
		if after, _ := os.ReadFile(t.path("canais.m3u")); string(after) != string(before) {
			m.Error = t.tellJellyfin()
		}
		if asked || len(changes) > 0 { // a routine round where nothing changed says nothing
			title, text := t.summary(ok, total, changes)
			t.tell(message{Title: title, Body: text, Thread: "canais"})
		}
	}
	if err := t.writeJSON("monitor.json", m); err != nil {
		log.Printf("iptv: %v", err)
	}
}

// summary is a round as a notification: what changed, and which channels failed but are still
// on the TVs.
func (t *iptv) summary(ok, total int, changes []tvChange) (title, text string) {
	var lines, weak []string
	if len(changes) > 0 {
		lines = append(lines, changesText(changes))
	}
	r, _ := t.rules()
	list, _ := t.channels()
	for _, c := range r.visible(list) {
		if c.state() == "unstable" {
			weak = append(weak, clip(c.Name, 40))
		}
	}
	if n := len(weak); n > 0 {
		names := strings.Join(weak[:min(n, 12)], ", ")
		if n > 12 {
			names += fmt.Sprintf(" e mais %d", n-12)
		}
		lines = append(lines, fmt.Sprintf("%d falharam e saem se falharem de novo: %s", n, names))
	}
	if len(lines) == 0 {
		lines = append(lines, "Todos tocaram, nada mudou.")
	}
	return fmt.Sprintf("TV: %d de %d canais tocando", ok-len(weak), total), strings.Join(lines, "\n")
}

// changesText lists the first changes, to fit a notification.
func changesText(changes []tvChange) string {
	var lines []string
	for i, c := range changes {
		if i == 8 {
			lines = append(lines, fmt.Sprintf("e mais %d, no painel", len(changes)-i))
			break
		}
		lines = append(lines, clip(c.Name, 40)+": "+clip(c.What, 80))
	}
	return strings.Join(lines, "\n")
}

// check plays every channel. One that failed `strikes` tests in a row gets a new address from
// the catalogue when there is one that plays; otherwise it leaves the TVs but stays on the page,
// and returns once it plays again. The list is only locked at the end, so the page can be used
// meanwhile: what was changed or removed there in between is left alone.
func (t *iptv) check(strikes int) (ok, total int, changes []tvChange, err error) {
	if err = t.ready(); err != nil {
		return
	}
	r, err := t.rules()
	if err != nil {
		return
	}
	list, err := t.channels()
	if err != nil {
		return
	}
	list = slices.DeleteFunc(list, r.blocked)
	t.mon.Lock()
	t.mon.total = len(list)
	t.mon.Unlock()

	errs := make([]error, len(list))
	each(len(list), func(i int) {
		if why := r.refused(list[i].ID, list[i].URL); why != "" {
			errs[i] = errors.New(why)
		} else if errs[i] = t.test(list[i].URL); errs[i] != nil {
			errs[i] = t.test(list[i].URL) // a single hiccup does not count
		}
		t.mon.Lock()
		t.mon.done++
		t.mon.Unlock()
	})
	dead, replace := 0, false
	var last error
	for i, e := range errs {
		if e != nil {
			dead++
			last = e
			replace = replace || list[i].Fails+1 >= strikes
		}
	}
	if dead*2 > len(list) {
		return 0, 0, nil, fmt.Errorf("%d de %d canais falharam ao mesmo tempo (%v): parece problema de internet, a lista não foi alterada", dead, len(list), last)
	}
	var found map[string][]tvChannel
	if replace {
		var ferr error
		if found, _, ferr = t.fetchCatalog(r); ferr != nil {
			log.Printf("iptv: no replacement addresses: %v", ferr)
		}
	}
	type key struct{ id, url string }
	type result struct {
		err   error
		moved *tvChannel
	}
	results := make([]result, len(list))
	each(len(list), func(i int) {
		results[i].err = errs[i]
		if errs[i] != nil && list[i].Fails+1 >= strikes {
			if c, ok := t.firstPlaying(found[list[i].ID], list[i].URL, t.test); ok {
				results[i].moved = &c
			}
		}
	})
	byKey := map[key]result{}
	for i, c := range list {
		byKey[key{c.ID, c.URL}] = results[i]
	}

	t.busy.Lock()
	defer t.busy.Unlock()
	if list, err = t.channels(); err != nil {
		return
	}
	now := time.Now()
	for i := range list {
		c := &list[i]
		res, tested := byKey[key{c.ID, c.URL}]
		if !tested {
			continue
		}
		total++
		was := c.OK
		c.record(res.err, now)
		what := ""
		switch {
		case res.moved != nil:
			c.URL, c.Quality, c.OK, c.Fails, c.Error = res.moved.URL, res.moved.Quality, true, 0, ""
			what = "endereço novo, do catálogo"
		case res.err == nil:
			if c.OK = true; !was {
				what = "voltou ao ar"
			}
		case c.Fails >= strikes:
			if c.OK = false; was {
				what = "saiu das TVs: " + c.Error
			}
		}
		if what != "" {
			changes = append(changes, tvChange{now, c.Name, what, c.OK})
		}
		if c.OK {
			ok++
		}
	}
	return ok, total, changes, t.save(list)
}

// watching: somebody is using Jellyfin, which writes a piece of video every few seconds.
func (t *iptv) watching() bool {
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(t.dir), "jellyfin", "cache", "transcodes", "*"))
	return slices.ContainsFunc(files, func(f string) bool {
		fi, err := os.Stat(f)
		return err == nil && time.Since(fi.ModTime()) < 2*time.Minute
	})
}

// due: after a round that could not test (no internet, Jellyfin down) it tries again in an hour.
func (m tvMonitor) due(every time.Duration, now time.Time) bool {
	if m.Error != "" {
		every = min(every, time.Hour)
	}
	return now.Sub(m.Finished) >= every
}

// watchChannels runs the monitor, when nobody is watching: the streams share the internet.
func (t *iptv) watchChannels(every time.Duration) {
	for {
		time.Sleep(5 * time.Minute)
		if _, err := os.Stat(t.path("regras.json")); err != nil { // a lab without Jellyfin
			continue
		}
		if m, _ := t.monitor(); m.due(every, time.Now()) && !t.watching() && t.begin() {
			t.round(tvStrikes)
		}
	}
}

// apiTVCheck starts a test now; the page follows it through GET /api/tv. Asked by hand, one
// failed test is enough for a channel to leave the TVs.
func (a *app) apiTVCheck(w http.ResponseWriter, r *http.Request) {
	var in struct{}
	if !decode(w, r, &in) {
		return
	}
	if !a.tv.begin() {
		fail(w, http.StatusConflict, errors.New("já há um teste de canais em andamento"))
		return
	}
	go a.tv.round(1)
	reply(w, map[string]any{"started": true})
}
