package main

// Free-to-air TV for the lab's Jellyfin, in $HOMELAB_DIR/iptv (mounted read-only there):
//
//	regras.json     from the setup repo: what is never accepted (restreams of pay TV), the
//	                languages to bring, the public catalogue, and where each guide is
//	bloqueados.json what you blocked on the page: channels, groups, hosts
//	oficiais.m3u    from the setup repo: the list to start with
//	canais.json     the list as it is now, kept by this page (blocked ones stay in it, unseen)
//	catalogo.json   what the last catalogue import found that is not in the list
//	canais.m3u      made from canais.json: only the channels that play; Jellyfin's tuner
//	guia.xml        the TV guide (XMLTV) of those channels
//
// The catalogue (iptv-org) is made by volunteers and mixes broadcasters' own streams with
// restreams of pay TV. Everything in it is taken except what the blocklists name, plain HTTP
// and bare IP addresses. A blocklist only knows the pirates somebody has listed.

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type tvRules struct {
	Languages struct {
		Add   []string `json:"add"`   // channels in these go straight into the list
		Offer []string `json:"offer"` // these are shown, to add one by one
	} `json:"languages"`
	Block struct {
		Hosts    []string `json:"hosts"`    // "x.com" also blocks its subdomains, "cfd" the whole ending
		Channels []string `json:"channels"` // patterns of channel ids: pay TV brands
		Except   []string `json:"except"`   // hosts of the brands' own free channels (Pluto TV)
	} `json:"block"`
	Catalog struct {
		Streams  string `json:"streams"`
		Channels string `json:"channels"`
		Feeds    string `json:"feeds"`
	} `json:"catalog"`
	Guide struct {
		URL      string               `json:"url"`      // {feed} is replaced
		Channels map[string][2]string `json:"channels"` // our id: [feed, the feed's channel id]
		// services whose stream address has the guide's channel id in it (Pluto TV)
		Services []struct {
			Stream string `json:"stream"` // pattern with the id as its group
			URL    string `json:"url"`
		} `json:"services"`
	} `json:"guide"`

	brands []*regexp.Regexp
	mine   tvBlocks
}

// tvBlocks is what was blocked on the page.
type tvBlocks struct {
	Channels []string `json:"channels"`
	Groups   []string `json:"groups"`
	Hosts    []string `json:"hosts"`
}

type tvChannel struct {
	ID      string    `json:"id"` // iptv-org's: TVBrasil.br, or DW.de@English for one of its feeds
	Name    string    `json:"name"`
	Number  int       `json:"number,omitempty"`
	Group   string    `json:"group"`
	Country string    `json:"country,omitempty"`
	Quality string    `json:"quality,omitempty"`
	URL     string    `json:"url"`
	OK      bool      `json:"ok"`
	Error   string    `json:"error,omitempty"`
	Checked time.Time `json:"checked,omitzero"`

	// in the catalogue only: the language it was offered for, its other addresses
	Lang string   `json:"lang,omitempty"`
	Alt  []string `json:"alt,omitempty"`
}

type tvShow struct {
	Start time.Time `json:"start"`
	Stop  time.Time `json:"stop"`
	Title string    `json:"title"`
	Sub   string    `json:"sub,omitempty"`
	Desc  string    `json:"desc,omitempty"`
}

type iptv struct {
	dir     string
	web     *http.Client           // the catalogue and the guide
	play    *http.Client           // streams: HTTPS and public addresses only
	refresh func() (string, error) // makes Jellyfin read the list and the guide again
	busy    sync.Mutex             // one change at a time
}

var errBusy = errors.New("já há uma atualização de canais em andamento")

func newIPTV(c config) *iptv {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: publicOnly}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext, tr.Proxy = dialer.DialContext, nil
	return &iptv{
		dir:  filepath.Join(c.homelab, "iptv"),
		web:  &http.Client{Timeout: 2 * time.Minute, Transport: tr, CheckRedirect: httpsOnly},
		play: &http.Client{Timeout: 20 * time.Second, Transport: tr, CheckRedirect: httpsOnly},
		refresh: func() (string, error) {
			return run(4*time.Minute, []string{"HOMELAB_DIR=" + c.homelab}, "bash", filepath.Join(c.homelab, "bootstrap-jellyfin.sh"))
		},
	}
}

func httpsOnly(r *http.Request, via []*http.Request) error {
	if r.URL.Scheme != "https" {
		return errors.New("redirect to an address without HTTPS")
	}
	if len(via) > 5 {
		return errors.New("too many redirects")
	}
	return nil
}

// publicOnly: labctl is on the host's network, so a playlist must not be able to point it at
// the box itself or at the LAN.
func publicOnly(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return fmt.Errorf("%s is not a public address", host)
	}
	return nil
}

// ---------------------------------------------------------------- files

func (t *iptv) path(name string) string { return filepath.Join(t.dir, name) }

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	return nil
}

// write replaces a file of the iptv folder in one step, owned like the folder (labctl is
// root, Jellyfin and setup are not).
func (t *iptv) write(name string, data []byte) error {
	tmp := t.path("." + name + ".tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if fi, err := os.Stat(t.dir); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			_ = os.Lchown(tmp, int(st.Uid), int(st.Gid))
		}
	}
	return os.Rename(tmp, t.path(name))
}

func (t *iptv) writeJSON(name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return t.write(name, append(b, '\n'))
}

func (t *iptv) rules() (tvRules, error) {
	var r tvRules
	if err := readJSON(t.path("regras.json"), &r); err != nil {
		return r, err
	}
	for _, p := range r.Block.Channels {
		re, err := regexp.Compile(p)
		if err != nil {
			return r, fmt.Errorf("regras.json: %w", err)
		}
		r.brands = append(r.brands, re)
	}
	err := readJSON(t.path("bloqueados.json"), &r.mine)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return r, err
}

// channels is the current list; before the first change it is the one setup brought.
func (t *iptv) channels() ([]tvChannel, error) {
	var list []tvChannel
	err := readJSON(t.path("canais.json"), &list)
	if !errors.Is(err, os.ErrNotExist) {
		return list, err
	}
	b, err := os.ReadFile(t.path("oficiais.m3u"))
	if err != nil {
		return nil, err
	}
	return parseM3U(string(b)), nil
}

// save writes the list and the playlist made from it.
func (t *iptv) save(list []tvChannel) error {
	r, err := t.rules()
	if err != nil {
		return err
	}
	slices.SortStableFunc(list, func(a, b tvChannel) int { return cmp.Compare(a.Number, b.Number) })
	if err := t.writeJSON("canais.json", list); err != nil {
		return err
	}
	return t.write("canais.m3u", []byte(formatM3U(r.visible(list))))
}

var m3uAttr = regexp.MustCompile(`([a-z-]+)="([^"]*)"`)

func parseM3U(s string) []tvChannel {
	var list []tvChannel
	var cur *tvChannel
	for l := range strings.Lines(s) {
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "#EXTINF"):
			cur = &tvChannel{OK: true}
			for _, m := range m3uAttr.FindAllStringSubmatch(l, -1) {
				switch m[1] {
				case "tvg-id":
					cur.ID = m[2]
				case "tvg-chno":
					cur.Number, _ = strconv.Atoi(m[2])
				case "group-title":
					cur.Group = m[2]
				}
			}
			if i := strings.LastIndex(l, `",`); i >= 0 {
				cur.Name = l[i+2:]
			}
		case l == "" || strings.HasPrefix(l, "#"):
		case cur != nil:
			cur.URL = l
			list = append(list, *cur)
			cur = nil
		}
	}
	return list
}

// names come from the public catalogue: nothing in them may end the line or the attribute
var m3uClean = strings.NewReplacer("\n", " ", "\r", " ", `"`, "'")

func formatM3U(list []tvChannel) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n# Made by labctl (the dashboard's tv tab) from canais.json: do not edit.\n")
	for _, c := range list {
		if c.OK {
			fmt.Fprintf(&b, "#EXTINF:-1 tvg-id=\"%s\" tvg-chno=\"%d\" group-title=\"%s\",%s\n%s\n", m3uClean.Replace(c.ID),
				c.Number, m3uClean.Replace(c.Group), m3uClean.Replace(c.Name), m3uClean.Replace(c.URL))
		}
	}
	return b.String()
}

// ---------------------------------------------------------------- streams

func hostIn(host string, list []string) bool {
	return slices.ContainsFunc(list, func(h string) bool { return host == h || strings.HasSuffix(host, "."+h) })
}

// refused says why a channel is never accepted, or "".
func (r tvRules) refused(id, raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || strings.ContainsAny(raw, "\r\n\" ") {
		return "endereço sem HTTPS"
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case net.ParseIP(host) != nil || !strings.Contains(host, "."):
		return "endereço IP, sem dono conhecido"
	case hostIn(host, r.Block.Hosts):
		return "retransmissão pirata (" + host + ")"
	case !hostIn(host, r.Block.Except) && slices.ContainsFunc(r.brands, func(p *regexp.Regexp) bool { return p.MatchString(id) }):
		return "canal de TV paga"
	}
	return ""
}

// blocked: by you, on the page.
func (r tvRules) blocked(c tvChannel) bool {
	u, err := url.Parse(c.URL)
	return err != nil || slices.Contains(r.mine.Channels, c.ID) || slices.Contains(r.mine.Groups, c.Group) ||
		hostIn(strings.ToLower(u.Hostname()), r.mine.Hosts)
}

func (r tvRules) visible(list []tvChannel) []tvChannel {
	res := []tvChannel{}
	for _, c := range list {
		if !r.blocked(c) && r.refused(c.ID, c.URL) == "" {
			res = append(res, c)
		}
	}
	return res
}

func (t *iptv) get(ctx context.Context, cl *http.Client, addr string, limit int64) ([]byte, *url.URL, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", "Lavf/61.7.100") // what Jellyfin's ffmpeg sends
	res, err := cl.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // without the long address
		}
		return nil, nil, err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return nil, nil, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit))
	return b, res.Request.URL, err
}

// probe follows an HLS stream as a player does: playlist, one variant, its newest segment.
func (t *iptv) probe(addr string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	for range 3 { // master playlist, media playlist
		b, at, err := t.get(ctx, t.play, addr, 4<<20)
		if err != nil {
			return err
		}
		if !bytes.HasPrefix(bytes.TrimPrefix(bytes.TrimSpace(b), []byte("\xef\xbb\xbf")), []byte("#EXTM3U")) {
			return errors.New("não é uma transmissão HLS")
		}
		next, segment := nextHLS(string(b))
		if next == "" {
			return errors.New("transmissão vazia")
		}
		u, err := at.Parse(next)
		if err != nil || u.Scheme != "https" {
			return errors.New("trecho sem HTTPS")
		}
		addr = u.String()
		if segment {
			if strings.Contains(string(b), "METHOD=SAMPLE-AES") {
				return errors.New("protegida por DRM")
			}
			data, _, err := t.get(ctx, t.play, addr, 32<<10)
			if err == nil && len(data) < 188 { // one MPEG-TS packet
				err = errors.New("vídeo vazio")
			}
			return err
		}
	}
	return errors.New("lista de transmissão inválida")
}

// nextHLS is the first variant of a master playlist, or the last segment of a media playlist.
func nextHLS(s string) (uri string, segment bool) {
	master := strings.Contains(s, "#EXT-X-STREAM-INF")
	for l := range strings.Lines(s) {
		if l = strings.TrimSpace(l); l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		uri = l
		if master {
			break
		}
	}
	return uri, !master
}

// each runs f for every index, at most 16 at a time.
func each(n int, f func(int)) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, 16)
	for i := range n {
		slots <- struct{}{}
		wg.Go(func() { defer func() { <-slots }(); f(i) })
	}
	wg.Wait()
}

// ---------------------------------------------------------------- catalogue

type catalogChannel struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Country    string   `json:"country"`
	Categories []string `json:"categories"`
	NSFW       bool     `json:"is_nsfw"`
	Closed     string   `json:"closed"`
}

type catalogFeed struct {
	Channel   string   `json:"channel"`
	ID        string   `json:"id"`
	Languages []string `json:"languages"`
}

type catalogStream struct {
	Channel   string `json:"channel"`
	Feed      string `json:"feed"`
	URL       string `json:"url"`
	Quality   string `json:"quality"`
	UserAgent string `json:"user_agent"`
	Referrer  string `json:"referrer"`
}

// an ordinary feed name says nothing: TVBrasil.br, not TVBrasil.br@SD
func tvID(channel, feed string) string {
	if feed == "" || feed == "SD" || feed == "HD" {
		return channel
	}
	return channel + "@" + feed
}

func lines(quality string) int {
	n, _ := strconv.Atoi(strings.TrimRight(quality, "ip"))
	if n > 1080 { // more than the TVs need, and heavy to convert
		return 1
	}
	return n
}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9._@+-]{1,80}$`)

// fetchCatalog is what may be taken from the public catalogue: for each channel, its addresses,
// best quality first. The channels of the languages to add are named in the second result.
func (t *iptv) fetchCatalog(r tvRules) (map[string][]tvChannel, map[string]bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	var streams []catalogStream
	var infos []catalogChannel
	var feeds []catalogFeed
	for addr, v := range map[string]any{r.Catalog.Streams: &streams, r.Catalog.Channels: &infos, r.Catalog.Feeds: &feeds} {
		b, _, err := t.get(ctx, t.web, addr, 64<<20)
		if err == nil {
			err = json.Unmarshal(b, v)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("catálogo: %w", err)
		}
	}
	byID := map[string]catalogChannel{}
	for _, c := range infos {
		byID[c.ID] = c
	}
	langs := map[[2]string][]string{}
	for _, f := range feeds {
		langs[[2]string{f.Channel, f.ID}] = f.Languages
	}
	speaks := func(s catalogStream, want []string) string { // the first wanted language it has
		i := slices.IndexFunc(want, func(l string) bool { return slices.Contains(langs[[2]string{s.Channel, s.Feed}], l) })
		if i < 0 {
			return ""
		}
		return want[i]
	}
	add := map[string]bool{}
	found, lang := map[string][]tvChannel{}, map[string]string{}
	for _, s := range streams {
		c, ok := byID[s.Channel]
		id := tvID(s.Channel, s.Feed)
		// a stream that wants a special browser or referrer is meant for one site's player
		if !ok || c.NSFW || c.Closed != "" || s.UserAgent != "" || s.Referrer != "" || !idPattern.MatchString(id) || r.refused(s.Channel, s.URL) != "" {
			continue
		}
		if speaks(s, r.Languages.Add) != "" {
			add[id] = true
		}
		if lang[id] == "" {
			lang[id] = speaks(s, r.Languages.Offer)
		}
		name := c.Name
		if _, feed, ok := strings.Cut(id, "@"); ok && !slices.Contains([]string{"BR", "Brazil", "Portuguese", "INT"}, feed) {
			name += " " + feed
		}
		found[id] = append(found[id], tvChannel{ID: id, Name: name, Group: tvGroup(c), Country: c.Country, Quality: s.Quality, URL: s.URL})
	}
	for id, l := range found {
		for i := range l {
			l[i].Lang = lang[id]
		}
		slices.SortStableFunc(l, func(a, b tvChannel) int { return cmp.Compare(lines(b.Quality), lines(a.Quality)) })
	}
	return found, add, nil
}

// tvGroups: the first one whose category the channel has.
var tvGroups = []struct{ category, group string }{
	{"religious", "Religioso"}, {"kids", "Infantil"}, {"animation", "Infantil"}, {"news", "Notícias"},
	{"business", "Notícias"}, {"weather", "Notícias"}, {"legislative", "Público"}, {"public", "Público"},
	{"sports", "Esporte"}, {"movies", "Filmes"}, {"series", "Séries"}, {"music", "Música"},
	{"documentary", "Documentários e cultura"}, {"science", "Documentários e cultura"},
	{"culture", "Documentários e cultura"}, {"education", "Documentários e cultura"},
	{"shop", "Compras"},
}

func tvGroup(c catalogChannel) string {
	for _, g := range tvGroups {
		if slices.Contains(c.Categories, g.category) {
			return g.group
		}
	}
	return "Variedades e regionais"
}

// firstPlaying returns the first address that plays, skipping one already known to be dead.
func (t *iptv) firstPlaying(options []tvChannel, skip string) (tvChannel, bool) {
	for i, c := range options {
		if i == 6 {
			break
		}
		if c.URL != skip && t.probe(c.URL) == nil {
			c.OK, c.Checked = true, time.Now()
			return c, true
		}
	}
	return tvChannel{}, false
}

// importCatalog brings the channels that are not in the list yet: those in your languages that
// play go into the list; the others are offered on the page and tested when you add them
// (there are thousands).
func (t *iptv) importCatalog() (added, offered int, err error) {
	r, err := t.rules()
	if err != nil {
		return 0, 0, err
	}
	have, err := t.channels()
	if err != nil {
		return 0, 0, err
	}
	found, add, err := t.fetchCatalog(r)
	if err != nil {
		return 0, 0, err
	}
	urls := map[string]bool{}
	for _, c := range have {
		delete(found, c.ID)
		urls[c.URL] = true
	}
	var ids []string
	offer := []tvChannel{}
	for id, l := range found {
		switch {
		case slices.ContainsFunc(l, func(c tvChannel) bool { return urls[c.URL] }): // known under another name
		case add[id]:
			ids = append(ids, id)
		case l[0].Lang != "":
			c := l[0]
			for _, x := range l[1:] {
				c.Alt = append(c.Alt, x.URL)
			}
			offer = append(offer, c)
		}
	}
	slices.Sort(ids)
	res := make([]tvChannel, len(ids))
	each(len(ids), func(i int) { res[i], _ = t.firstPlaying(found[ids[i]], "") })
	byName := func(a, b tvChannel) int { return cmp.Or(cmp.Compare(a.Group, b.Group), cmp.Compare(a.Name, b.Name)) }
	slices.SortStableFunc(res, byName)
	slices.SortStableFunc(offer, byName)
	next := nextNumber(have)
	for _, c := range res {
		if c.OK && !urls[c.URL] {
			urls[c.URL] = true
			c.Number, c.Lang = next, ""
			next++
			added++
			have = append(have, c)
		}
	}
	if err := t.writeJSON("catalogo.json", offer); err != nil {
		return 0, 0, err
	}
	return added, len(offer), t.save(have)
}

// importAll imports, then brings the new channels' guide and tells Jellyfin.
func (t *iptv) importAll() (map[string]any, error) {
	added, offered, err := t.importCatalog()
	if err != nil {
		return nil, err
	}
	note := ""
	if added > 0 { // with their guide, which also tells Jellyfin
		if _, err := t.updateGuide(); err != nil {
			log.Printf("iptv: %v", err)
		}
		note = t.tellJellyfin()
	}
	return map[string]any{"added": added, "offered": offered, "note": note}, nil
}

// nextNumber: imported channels start at 100, after the hand-picked ones.
func nextNumber(list []tvChannel) int {
	n := 99
	for _, c := range list {
		n = max(n, c.Number)
	}
	return n + 1
}

func (t *iptv) catalog() ([]tvChannel, error) {
	list := []tvChannel{}
	err := readJSON(t.path("catalogo.json"), &list)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return list, err
}

// ---------------------------------------------------------------- the list

type tvCheck struct {
	OK    int      `json:"ok"`
	Total int      `json:"total"`
	Notes []string `json:"notes"` // what changed, one line each
}

// check tries every channel. One that stopped gets a new address from the catalogue when there
// is one; otherwise it leaves the TVs but stays on the page, and returns once it plays again.
func (t *iptv) check() (tvCheck, error) {
	out := tvCheck{Notes: []string{}}
	r, err := t.rules()
	if err != nil {
		return out, err
	}
	list, err := t.channels()
	if err != nil {
		return out, err
	}
	all := list
	list = slices.DeleteFunc(slices.Clone(list), func(c tvChannel) bool { return r.blocked(c) })
	errs := make([]error, len(list))
	each(len(list), func(i int) {
		if why := r.refused(list[i].ID, list[i].URL); why != "" {
			errs[i] = errors.New(why)
		} else if errs[i] = t.probe(list[i].URL); errs[i] != nil {
			errs[i] = t.probe(list[i].URL) // a single hiccup does not count
		}
	})
	dead := 0
	var last error
	for _, e := range errs {
		if e != nil {
			dead++
			last = e
		}
	}
	if dead*2 > len(list) {
		return out, fmt.Errorf("%d de %d canais falharam ao mesmo tempo (%v): parece problema de internet, a lista não foi alterada", dead, len(list), last)
	}
	var found map[string][]tvChannel
	if dead > 0 {
		if found, _, err = t.fetchCatalog(r); err != nil {
			log.Printf("iptv: no replacement addresses: %v", err)
		}
	}
	now := time.Now()
	moved := make([]bool, len(list))
	each(len(list), func(i int) {
		if errs[i] != nil {
			if c, ok := t.firstPlaying(found[list[i].ID], list[i].URL); ok {
				list[i].URL, list[i].Quality, errs[i], moved[i] = c.URL, c.Quality, nil, true
			}
		}
	})
	for i := range list {
		c, was := &list[i], list[i].OK
		c.OK, c.Error, c.Checked = errs[i] == nil, "", now
		switch {
		case moved[i]:
			out.Notes = append(out.Notes, c.Name+": endereço novo, do catálogo")
		case c.OK && !was:
			out.Notes = append(out.Notes, c.Name+": voltou ao ar")
		case !c.OK:
			c.Error = errs[i].Error()
			out.Notes = append(out.Notes, c.Name+": fora do ar ("+c.Error+")")
		}
		if c.OK {
			out.OK++
		}
	}
	out.Total = len(list)
	for _, c := range all {
		if r.blocked(c) {
			list = append(list, c)
		}
	}
	return out, t.save(list)
}

func (t *iptv) add(id string) (tvChannel, error) {
	found, err := t.catalog()
	if err != nil {
		return tvChannel{}, err
	}
	i := slices.IndexFunc(found, func(c tvChannel) bool { return c.ID == id })
	if i < 0 {
		return tvChannel{}, errors.New("esse canal não está no resultado da busca: busque no catálogo de novo")
	}
	r, err := t.rules()
	if err != nil {
		return tvChannel{}, err
	}
	c := found[i]
	if why := r.refused(c.ID, c.URL); why != "" {
		return c, errors.New(why)
	}
	list, err := t.channels()
	if err != nil {
		return c, err
	}
	for _, x := range list {
		if x.ID == id {
			return c, errors.New(x.Name + " já está na lista")
		}
	}
	options := []tvChannel{c}
	for _, u := range c.Alt {
		if r.refused(c.ID, u) == "" {
			x := c
			x.URL = u
			options = append(options, x)
		}
	}
	c, ok := t.firstPlaying(options, "")
	if !ok {
		return found[i], errors.New(found[i].Name + " não está tocando agora")
	}
	c.Number, c.Lang, c.Alt = nextNumber(list), "", nil
	if err := t.save(append(list, c)); err != nil {
		return c, err
	}
	return c, t.writeJSON("catalogo.json", slices.Delete(found, i, i+1))
}

// block hides a channel, a group or a host (kind) from the TVs and from later imports;
// unblocking brings back what was in the list.
func (t *iptv) block(kind, value string, on bool) error {
	r, err := t.rules()
	if err != nil {
		return err
	}
	list, err := t.channels()
	if err != nil {
		return err
	}
	value = strings.TrimSpace(value)
	var of *[]string
	switch kind {
	case "canal":
		of = &r.mine.Channels
	case "grupo":
		of = &r.mine.Groups
	case "host":
		of, value = &r.mine.Hosts, strings.ToLower(value)
	default:
		return errors.New("tipo de bloqueio desconhecido")
	}
	if value == "" {
		return errors.New("nada para bloquear")
	}
	*of = slices.DeleteFunc(*of, func(v string) bool { return v == value })
	if on {
		*of = append(*of, value)
	}
	if err := t.writeJSON("bloqueados.json", r.mine); err != nil {
		return err
	}
	return t.save(list)
}

// ---------------------------------------------------------------- guide (XMLTV)

type xmltvChannel struct {
	XMLName xml.Name `xml:"channel"`
	ID      string   `xml:"id,attr"`
	Name    string   `xml:"display-name"`
}

type xmltvShow struct {
	XMLName  xml.Name `xml:"programme"`
	Start    string   `xml:"start,attr"`
	Stop     string   `xml:"stop,attr"`
	Channel  string   `xml:"channel,attr"`
	Title    string   `xml:"title"`
	Sub      string   `xml:"sub-title,omitempty"`
	Desc     string   `xml:"desc,omitempty"`
	Category []string `xml:"category,omitempty"`
}

const xmltvTime = "20060102150405 -0700"

// updateGuide downloads the guides that have our channels and keeps only those channels, under
// our ids. Pictures are left out: the TVs would fetch them from third parties.
func (t *iptv) updateGuide() (int, error) {
	r, err := t.rules()
	if err != nil {
		return 0, err
	}
	list, err := t.channels()
	if err != nil {
		return 0, err
	}
	services := make([]*regexp.Regexp, len(r.Guide.Services))
	for i, v := range r.Guide.Services {
		if services[i], err = regexp.Compile(v.Stream); err != nil || services[i].NumSubexp() != 1 {
			return 0, fmt.Errorf("regras.json: guide.services: %q precisa de um grupo com o id", v.Stream)
		}
	}
	source := func(c tvChannel) (addr, id string) {
		if g, ok := r.Guide.Channels[c.ID]; ok {
			return strings.ReplaceAll(r.Guide.URL, "{feed}", g[0]), g[1]
		}
		for i, re := range services {
			if m := re.FindStringSubmatch(c.URL); m != nil {
				return r.Guide.Services[i].URL, m[1]
			}
		}
		return "", ""
	}
	feeds := map[string]map[string][]string{} // guide address: its channel id: our ids
	var out bytes.Buffer
	out.WriteString(xml.Header + "<tv>\n")
	enc := xml.NewEncoder(&out)
	for _, c := range r.visible(list) {
		addr, id := source(c)
		if addr == "" {
			continue
		}
		if feeds[addr] == nil {
			feeds[addr] = map[string][]string{}
		}
		feeds[addr][id] = append(feeds[addr][id], c.ID)
		if err := enc.Encode(xmltvChannel{ID: c.ID, Name: c.Name}); err != nil {
			return 0, err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	with := map[string]bool{}
	var failed []string
	for _, feed := range slices.Sorted(maps.Keys(feeds)) {
		var shows []xmltvShow
		b, _, err := t.get(ctx, t.web, feed, 64<<20)
		if err == nil {
			shows, err = readGuide(b, feeds[feed])
		}
		if err != nil { // the guide reaches about three days ahead: what we had still serves
			log.Printf("iptv: guide %s: %v", feed, err)
			failed = append(failed, feed)
			shows = t.oldShows(feeds[feed])
		}
		for _, s := range shows {
			with[s.Channel] = true
			if err := enc.Encode(s); err != nil {
				return 0, err
			}
		}
	}
	if len(feeds) > 0 && len(failed) == len(feeds) {
		return 0, errors.New("nenhum guia pôde ser baixado; o anterior foi mantido")
	}
	if err := enc.Close(); err != nil {
		return 0, err
	}
	out.WriteString("\n</tv>\n")
	return len(with), t.write("guia.xml", out.Bytes())
}

// readGuide returns the shows of the wanted channels (their id: ours) of a gzipped guide.
func readGuide(gz []byte, ids map[string][]string) ([]xmltvShow, error) {
	z, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, err
	}
	var shows []xmltvShow
	err = readShows(io.LimitReader(z, 1<<30), func(s xmltvShow) error {
		for _, id := range ids[s.Channel] {
			s.Channel = id
			shows = append(shows, s)
		}
		return nil
	})
	return shows, err
}

func (t *iptv) oldShows(ids map[string][]string) []xmltvShow {
	f, err := os.Open(t.path("guia.xml"))
	if err != nil {
		return nil
	}
	defer f.Close()
	ours := slices.Concat(slices.Collect(maps.Values(ids))...)
	var shows []xmltvShow
	_ = readShows(f, func(s xmltvShow) error {
		if slices.Contains(ours, s.Channel) {
			shows = append(shows, s)
		}
		return nil
	})
	return shows
}

func readShows(r io.Reader, each func(xmltvShow) error) error {
	dec := xml.NewDecoder(bufio.NewReader(r))
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if el, ok := tok.(xml.StartElement); ok && el.Name.Local == "programme" {
			var s xmltvShow
			if err := dec.DecodeElement(&s, &el); err != nil {
				return err
			}
			if err := each(s); err != nil {
				return err
			}
		}
	}
}

// shows is the guide from now on, by channel.
func (t *iptv) shows(now time.Time) (map[string][]tvShow, time.Time, error) {
	res := map[string][]tvShow{}
	f, err := os.Open(t.path("guia.xml"))
	if errors.Is(err, os.ErrNotExist) {
		return res, time.Time{}, nil
	} else if err != nil {
		return nil, time.Time{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, time.Time{}, err
	}
	err = readShows(f, func(x xmltvShow) error {
		start, err1 := time.Parse(xmltvTime, x.Start)
		stop, err2 := time.Parse(xmltvTime, x.Stop)
		if err1 == nil && err2 == nil && stop.After(now) {
			res[x.Channel] = append(res[x.Channel], tvShow{Start: start, Stop: stop, Title: x.Title, Sub: x.Sub, Desc: x.Desc})
		}
		return nil
	})
	for _, l := range res {
		slices.SortFunc(l, func(a, b tvShow) int { return a.Start.Compare(b.Start) })
	}
	return res, fi.ModTime(), err
}

// watchGuide keeps the guide fresh: it only reaches about three days ahead.
func (t *iptv) watchGuide(every time.Duration) {
	for {
		fi, err := os.Stat(t.path("guia.xml"))
		_, noRules := os.Stat(t.path("regras.json"))
		if noRules == nil && (err != nil || time.Since(fi.ModTime()) > every) && t.busy.TryLock() {
			if n, err := t.updateGuide(); err != nil {
				log.Printf("iptv: %v", err)
			} else {
				log.Printf("iptv: guide updated, %d channels", n)
				t.tellJellyfin()
			}
			debug.FreeOSMemory()
			t.busy.Unlock()
		}
		time.Sleep(time.Hour)
	}
}

// tellJellyfin returns a note for the page when Jellyfin could not be told.
func (t *iptv) tellJellyfin() string {
	if out, err := t.refresh(); err != nil {
		log.Printf("iptv: bootstrap-jellyfin: %v: %s", err, out)
		return "Jellyfin não foi avisado: " + strings.TrimSpace(out+" "+err.Error())
	}
	return ""
}

// ---------------------------------------------------------------- API

type tvRow struct {
	tvChannel
	Guide bool    `json:"guide"`
	Now   *tvShow `json:"now,omitempty"`
	Next  *tvShow `json:"next,omitempty"`
}

func (a *app) apiTV(w http.ResponseWriter, _ *http.Request) {
	res := map[string]any{"channels": []tvRow{}, "installed": false}
	list, err := a.tv.channels()
	if errors.Is(err, os.ErrNotExist) { // a lab without Jellyfin
		reply(w, res)
		return
	}
	now := time.Now()
	shows, updated, gerr := a.tv.shows(now)
	rules, rerr := a.tv.rules()
	if err = errors.Join(err, gerr, rerr); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	rows, ok := []tvRow{}, 0
	var checked time.Time
	groups := map[string]int{}
	for _, c := range rules.visible(list) {
		groups[c.Group]++
		row := tvRow{tvChannel: c}
		for _, s := range shows[c.ID] {
			if !s.Start.After(now) {
				row.Now = &s
			} else {
				row.Next = &s
				break
			}
		}
		row.Guide = row.Now != nil || row.Next != nil
		if c.OK {
			ok++
		}
		if c.Checked.After(checked) {
			checked = c.Checked
		}
		rows = append(rows, row)
	}
	res["channels"], res["installed"], res["ok"] = rows, true, ok
	res["groups"], res["blocked"] = tvGroupRows(groups), rules.blockedRows(list)
	if !updated.IsZero() {
		res["guideUpdated"] = updated
	}
	if !checked.IsZero() {
		res["checked"] = checked
	}
	reply(w, res)
}

type tvGroupRow struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

func tvGroupRows(m map[string]int) []tvGroupRow {
	rows := []tvGroupRow{}
	for _, g := range slices.Sorted(maps.Keys(m)) {
		rows = append(rows, tvGroupRow{g, m[g]})
	}
	return rows
}

type tvBlockRow struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
	Name  string `json:"name"`
}

func (r tvRules) blockedRows(list []tvChannel) []tvBlockRow {
	rows := []tvBlockRow{}
	for _, v := range r.mine.Groups {
		rows = append(rows, tvBlockRow{"grupo", v, v})
	}
	for _, v := range r.mine.Hosts {
		rows = append(rows, tvBlockRow{"host", v, v})
	}
	for _, v := range r.mine.Channels {
		name := v
		if i := slices.IndexFunc(list, func(c tvChannel) bool { return c.ID == v }); i >= 0 {
			name = list[i].Name
		}
		rows = append(rows, tvBlockRow{"canal", v, name})
	}
	return rows
}

func (a *app) apiTVGuide(w http.ResponseWriter, r *http.Request) {
	shows, _, err := a.tv.shows(time.Now())
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	list := shows[r.URL.Query().Get("id")]
	if list == nil {
		list = []tvShow{}
	}
	reply(w, list)
}

// apiTVCatalog: how many channels are offered, by language and group; with ?lang=&group=,
// those channels.
func (a *app) apiTVCatalog(w http.ResponseWriter, r *http.Request) {
	list, err := a.tv.catalog()
	if len(list) > 0 && err == nil {
		var rules tvRules
		rules, err = a.tv.rules()
		list = rules.visible(list)
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	type key struct{ lang, group string }
	if q := r.URL.Query(); q.Get("group") != "" {
		reply(w, slices.DeleteFunc(list, func(c tvChannel) bool { return key{c.Lang, c.Group} != key{q.Get("lang"), q.Get("group")} }))
		return
	}
	count := map[key]int{}
	for _, c := range list {
		count[key{c.Lang, c.Group}]++
	}
	rows := []map[string]any{}
	for k, n := range count {
		rows = append(rows, map[string]any{"lang": k.lang, "group": k.group, "count": n})
	}
	reply(w, map[string]any{"total": len(list), "groups": rows})
}

type tvInput struct{ ID, Kind, Value string }

// tvChange runs one change of the list at a time; f returns what the page shows.
func (a *app) tvChange(f func(tvInput) (map[string]any, error)) http.Handler {
	return a.api(func(w http.ResponseWriter, r *http.Request) {
		var in tvInput
		if !decode(w, r, &in) {
			return
		}
		if !a.tv.busy.TryLock() {
			fail(w, http.StatusConflict, errBusy)
			return
		}
		defer a.tv.busy.Unlock()
		defer debug.FreeOSMemory() // the catalogue and the guides are tens of MB, needed only now
		out, err := f(in)
		if err != nil {
			fail(w, http.StatusConflict, err)
			return
		}
		reply(w, out)
	})
}

func (a *app) tvRoutes(mux *http.ServeMux) {
	t := a.tv
	mux.Handle("GET /api/tv", a.api(a.apiTV))
	mux.Handle("GET /api/tv/guide", a.api(a.apiTVGuide))
	mux.Handle("GET /api/tv/catalog", a.api(a.apiTVCatalog))
	mux.Handle("POST /api/tv/check", a.tvChange(func(tvInput) (map[string]any, error) {
		c, err := t.check()
		if err != nil {
			return nil, err
		}
		if note := t.tellJellyfin(); note != "" {
			c.Notes = append(c.Notes, note)
		}
		if len(c.Notes) == 0 {
			c.Notes = append(c.Notes, "nada mudou")
		}
		return map[string]any{"ok": c.OK, "total": c.Total, "notes": c.Notes}, nil
	}))
	mux.Handle("POST /api/tv/import", a.tvChange(func(tvInput) (map[string]any, error) {
		return t.importAll()
	}))
	mux.Handle("POST /api/tv/guide", a.tvChange(func(tvInput) (map[string]any, error) {
		n, err := t.updateGuide()
		if err != nil {
			return nil, err
		}
		return map[string]any{"channels": n, "note": t.tellJellyfin()}, nil
	}))
	mux.Handle("POST /api/tv/add", a.tvChange(func(in tvInput) (map[string]any, error) {
		c, err := t.add(in.ID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"name": c.Name, "note": t.tellJellyfin()}, nil
	}))
	for path, on := range map[string]bool{"block": true, "unblock": false} {
		mux.Handle("POST /api/tv/"+path, a.tvChange(func(in tvInput) (map[string]any, error) {
			if err := t.block(in.Kind, in.Value, on); err != nil {
				return nil, err
			}
			return map[string]any{"value": in.Value, "note": t.tellJellyfin()}, nil
		}))
	}
}
