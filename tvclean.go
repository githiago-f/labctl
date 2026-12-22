package main

// tv-clean: a small HLS server between Jellyfin and Pluto TV. At an ad break Pluto changes the
// stream ids and restarts the clock. A player that follows HLS copes, but Jellyfin copies the
// stream with ffmpeg, which only copies the streams it chose at the start: nothing comes out for
// the whole break (90 s), and the TV stops for good. Here every piece gets the same ids and one
// clock that never jumps, with sound and image in one file; nothing is decoded.
//
//	GET /pluto/<channel>.m3u8      the playlist
//	GET /pluto/<channel>/<n>.ts    its pieces, kept in memory
//
// It runs as its own container (`labctl tv-clean`), on Jellyfin's network, with no files.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	tsPacket   = 188
	tsClock    = 90000   // ticks per second
	tsWrap     = 1 << 33 // the clock has 33 bits
	cleanVideo = 0x100
	cleanAudio = 0x101
	cleanPMT   = 0x1000
	cleanKeep  = 10 // pieces in memory, per channel
	cleanIdle  = 10 * time.Minute
)

// ---------------------------------------------------------------- MPEG-TS

// tsUnit is one access unit (PES packet) as whole TS packets.
type tsUnit struct {
	dts  int64
	data []byte
}

// tsDiff is a-b on the 33-bit clock, the short way around.
func tsDiff(a, b int64) int64 {
	d := (a - b) & (tsWrap - 1)
	if d >= tsWrap/2 {
		d -= tsWrap
	}
	return d
}

func readStamp(b []byte) int64 {
	return int64(b[0]>>1&7)<<30 | int64(b[1])<<22 | int64(b[2]>>1)<<15 | int64(b[3])<<7 | int64(b[4]>>1)
}

func shiftStamp(b []byte, off int64) {
	v := (readStamp(b) + off) & (tsWrap - 1)
	b[0] = b[0]&0xF0 | byte(v>>30)<<1 | 1
	b[1], b[2] = byte(v>>22), byte(v>>15)<<1|1
	b[3], b[4] = byte(v>>7), byte(v)<<1|1
}

// tsPayload is where a packet's payload starts (tsPacket when it has none).
func tsPayload(p []byte) int {
	at := 4
	if p[3]&0x20 != 0 {
		at += 1 + int(p[4])
	}
	if p[3]&0x10 == 0 || at > tsPacket {
		return tsPacket
	}
	return at
}

// pesStamps finds the PTS and DTS of a packet that starts an access unit; dts is pts when the
// unit has only one.
func pesStamps(p []byte) (pts, dts []byte) {
	b := p[tsPayload(p):]
	if len(b) < 14 || b[0] != 0 || b[1] != 0 || b[2] != 1 || b[7]&0x80 == 0 {
		return nil, nil
	}
	pts = b[9:14]
	if b[7]&0x40 == 0 || len(b) < 19 {
		return pts, pts
	}
	return pts, b[14:19]
}

func tsSection(p []byte) []byte {
	b := p[tsPayload(p):]
	if len(b) == 0 || 1+int(b[0])+3 > len(b) {
		return nil
	}
	b = b[1+int(b[0]):]
	n := 3 + int(b[1]&0x0F)<<8 + int(b[2])
	if n < 16 || n > len(b) {
		return nil
	}
	return b[:n-4] // without the CRC
}

// demux takes the first stream of one of the wanted types out of a piece.
func demux(ts []byte, wanted ...byte) (units []tsUnit, kind byte, err error) {
	pmt, pid := -1, -1
	for ; len(ts) >= tsPacket; ts = ts[tsPacket:] {
		p := ts[:tsPacket]
		if p[0] != 0x47 {
			return nil, 0, errors.New("not MPEG-TS")
		}
		id, start := int(p[1]&0x1F)<<8|int(p[2]), p[1]&0x40 != 0
		switch {
		case id == 0 && start && pmt < 0:
			for s := tsSection(p); len(s) >= 12; s = s[4:] {
				if s[8] != 0 || s[9] != 0 {
					pmt = int(s[10]&0x1F)<<8 | int(s[11])
					break
				}
			}
		case id == pmt && start && pid < 0:
			s := tsSection(p)
			if len(s) < 12 {
				continue
			}
			for at := 12 + int(s[10]&0x0F)<<8 + int(s[11]); at+5 <= len(s); at += 5 + int(s[at+3]&0x0F)<<8 + int(s[at+4]) {
				if slices.Contains(wanted, s[at]) {
					kind, pid = s[at], int(s[at+1]&0x1F)<<8|int(s[at+2])
					break
				}
			}
		case id == pid && pid >= 0:
			if start {
				if _, dts := pesStamps(p); dts != nil {
					units = append(units, tsUnit{dts: readStamp(dts)})
				}
			}
			if n := len(units); n > 0 {
				units[n-1].data = append(units[n-1].data, p...)
			}
		}
	}
	return units, kind, nil
}

// shift moves a unit on the clock and gives it its new stream id.
func (u tsUnit) shift(pid int, off int64, count *byte) {
	for b := u.data; len(b) >= tsPacket; b = b[tsPacket:] {
		p := b[:tsPacket]
		p[1], p[2] = p[1]&0xE0|byte(pid>>8), byte(pid)
		if p[3]&0x20 != 0 && p[4] > 0 {
			p[5] &^= 0x80 // no discontinuity any more
			if p[5]&0x10 != 0 && p[4] >= 7 {
				if pid == cleanVideo {
					base := int64(binary.BigEndian.Uint32(p[6:]))<<1 | int64(p[10]>>7)
					base = (base + off) & (tsWrap - 1)
					binary.BigEndian.PutUint32(p[6:], uint32(base>>1))
					p[10] = p[10]&0x7F | byte(base&1)<<7
				} else { // one clock is enough; without its flag the room must be stuffing
					p[5] &^= 0x10
					copy(p[6:], p[12:5+int(p[4])])
					copy(p[5+int(p[4])-6:5+int(p[4])], bytes.Repeat([]byte{0xFF}, 6))
				}
			}
		}
		if p[1]&0x40 != 0 {
			pts, dts := pesStamps(p)
			if pts != nil {
				shiftStamp(pts, off)
				if &pts[0] != &dts[0] {
					shiftStamp(dts, off)
				}
			}
		}
		p[3] = p[3]&0xF0 | *count&0x0F
		if p[3]&0x10 != 0 {
			*count++
		}
	}
}

func tsTable(pid int, count byte, section []byte) []byte {
	crc := uint32(math.MaxUint32)
	for _, b := range section {
		crc ^= uint32(b) << 24
		for range 8 {
			if crc&(1<<31) != 0 {
				crc = crc<<1 ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}
	p := append([]byte{0x47, 0x40 | byte(pid>>8), byte(pid), 0x10 | count&0x0F, 0}, section...)
	p = binary.BigEndian.AppendUint32(p, crc)
	return append(p, bytes.Repeat([]byte{0xFF}, tsPacket-len(p))...)
}

// tsClean is the state that makes the pieces of a channel one stream.
type tsClean struct {
	started      bool
	vnext, anext int64 // where the next unit belongs on the new clock
	voff, aoff   int64 // from the source's clock to it
	breaks       int   // times the source's clock jumped
	vcount       byte
	acount       byte
	tables       byte
}

func unitsEnd(u []tsUnit, off int64) int64 {
	n := len(u)
	step := int64(tsClock / 30)
	if n > 1 {
		if d := tsDiff(u[n-1].dts, u[n-2].dts); d > 0 && d < tsClock {
			step = d
		}
	}
	return u[n-1].dts + off + step
}

// join makes one piece out of the image and the sound of the same moment.
func (c *tsClean) join(video, audio []byte) ([]byte, time.Duration, error) {
	vu, vkind, err := demux(video, 0x1B, 0x24)
	if err != nil {
		return nil, 0, err
	}
	if len(vu) == 0 {
		return nil, 0, errors.New("no image")
	}
	au, akind, err := demux(audio, 0x0F, 0x11, 0x03, 0x04, 0x81, 0x87)
	if err != nil {
		return nil, 0, err
	}
	if !c.started {
		c.started, c.vnext, c.anext = true, 10*tsClock, 0
		c.voff = c.vnext - vu[0].dts
		c.aoff = c.voff
	}
	const near = tsClock / 2
	if d := tsDiff(vu[0].dts+c.voff, c.vnext); d < -near || d > near {
		c.voff = c.vnext - vu[0].dts
		c.breaks++
	}
	begin := vu[0].dts + c.voff
	if len(au) > 0 {
		if d := tsDiff(au[0].dts+c.aoff, c.anext); d < -near/5 || d > near/5 {
			c.aoff = c.voff // normally both are on the source's clock
			if d := tsDiff(au[0].dts+c.aoff, begin); d < -near || d > near {
				c.aoff = begin - au[0].dts
			}
			if late := tsDiff(c.anext, au[0].dts+c.aoff); late > 0 && late < near {
				c.aoff += late // the sound before it has not ended yet
			}
		}
		c.anext = unitsEnd(au, c.aoff)
	}
	end := unitsEnd(vu, c.voff)
	c.vnext = end

	section := func(id byte, body ...byte) []byte {
		n := len(body) + 4
		return append([]byte{id, 0xB0 | byte(n>>8), byte(n)}, body...)
	}
	streams := []byte{0, 1, 0xC1, 0, 0, 0xE0 | cleanVideo>>8, cleanVideo & 0xFF, 0xF0, 0,
		vkind, 0xE0 | cleanVideo>>8, cleanVideo & 0xFF, 0xF0, 0}
	if len(au) > 0 {
		streams = append(streams, akind, 0xE0|cleanAudio>>8, cleanAudio&0xFF, 0xF0, 0)
	}
	out := make([]byte, 0, len(video)+len(audio)+2*tsPacket)
	out = append(out, tsTable(0, c.tables, section(0, 0, 1, 0xC1, 0, 0, 0, 1, 0xE0|cleanPMT>>8, cleanPMT&0xFF))...)
	out = append(out, tsTable(cleanPMT, c.tables, section(2, streams...))...)
	c.tables++
	for len(vu)+len(au) > 0 {
		if len(au) == 0 || len(vu) > 0 && tsDiff(vu[0].dts+c.voff, au[0].dts+c.aoff) <= 0 {
			vu[0].shift(cleanVideo, c.voff, &c.vcount)
			out, vu = append(out, vu[0].data...), vu[1:]
		} else {
			au[0].shift(cleanAudio, c.aoff, &c.acount)
			out, au = append(out, au[0].data...), au[1:]
		}
	}
	return out, time.Duration(tsDiff(end, begin)) * time.Second / tsClock, nil
}

// ---------------------------------------------------------------- playlists

type hlsPiece struct {
	seq     int
	url     string
	key, iv string // AES-128
}

var hlsAttr = regexp.MustCompile(`([A-Z0-9-]+)=("[^"]*"|[^,]*)`)

func hlsAttrs(l string) map[string]string {
	res := map[string]string{}
	_, l, _ = strings.Cut(l, ":")
	for _, m := range hlsAttr.FindAllStringSubmatch(l, -1) {
		res[m[1]] = strings.Trim(m[2], `"`)
	}
	return res
}

// hlsMaster is the best image of a master playlist, and its sound when that is apart.
func hlsMaster(s string, at *url.URL) (video, audio string, err error) {
	best, group, next := -1, "", map[string]string(nil)
	sounds := map[string]string{}
	resolve := func(ref string) string {
		u, e := at.Parse(ref)
		if e != nil {
			return ""
		}
		return u.String()
	}
	for l := range strings.Lines(s) {
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "#EXT-X-MEDIA:"):
			a := hlsAttrs(l)
			if _, ok := sounds[a["GROUP-ID"]]; a["TYPE"] == "AUDIO" && a["URI"] != "" && (!ok || a["DEFAULT"] == "YES") {
				sounds[a["GROUP-ID"]] = resolve(a["URI"])
			}
		case strings.HasPrefix(l, "#EXT-X-STREAM-INF:"):
			next = hlsAttrs(l)
		case l != "" && l[0] != '#' && next != nil:
			if bw, _ := strconv.Atoi(next["BANDWIDTH"]); bw > best {
				best, group, video = bw, next["AUDIO"], resolve(l)
			}
			next = nil
		}
	}
	if video == "" {
		return "", "", errors.New("no streams in the playlist")
	}
	return video, sounds[group], nil
}

func hlsPieces(s string, at *url.URL) (list []hlsPiece, err error) {
	if !strings.HasPrefix(s, "#EXTM3U") {
		return nil, errors.New("not a playlist")
	}
	var cur hlsPiece
	for l := range strings.Lines(s) {
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "#EXT-X-MEDIA-SEQUENCE:"):
			cur.seq, _ = strconv.Atoi(l[len("#EXT-X-MEDIA-SEQUENCE:"):])
		case strings.HasPrefix(l, "#EXT-X-KEY:"):
			a := hlsAttrs(l)
			cur.key, cur.iv = "", ""
			switch a["METHOD"] {
			case "NONE":
			case "AES-128":
				u, err := at.Parse(a["URI"])
				if err != nil {
					return nil, err
				}
				cur.key, cur.iv = u.String(), a["IV"]
			default:
				return nil, errors.New("protected stream")
			}
		case l != "" && l[0] != '#':
			u, err := at.Parse(l)
			if err != nil {
				return nil, err
			}
			cur.url = u.String()
			list = append(list, cur)
			cur.seq++
		}
	}
	return list, nil
}

func (p hlsPiece) decrypt(data, key []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	iv := make([]byte, 16)
	if p.iv == "" {
		binary.BigEndian.PutUint64(iv[8:], uint64(p.seq))
	} else {
		b, err := hex.DecodeString(strings.TrimPrefix(strings.ToLower(p.iv), "0x"))
		if err != nil || len(b) != 16 {
			return nil, errors.New("bad IV")
		}
		iv = b
	}
	if len(data) == 0 || len(data)%16 != 0 {
		return nil, errors.New("truncated piece")
	}
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(data, data)
	pad := int(data[len(data)-1])
	if pad == 0 || pad > 16 {
		return nil, errors.New("wrong key")
	}
	return data[:len(data)-pad], nil
}

// ---------------------------------------------------------------- one channel

type cleanPiece struct {
	n    int
	dur  time.Duration
	data []byte
}

type cleanChannel struct {
	sync.Mutex
	used         time.Time
	clean        tsClean
	video, audio string // the media playlists of this session at Pluto
	last         int    // their last piece taken, -1 at first
	lastURL      string
	keys         map[string][]byte
	pieces       []cleanPiece
	n            int
}

type tvCleaner struct {
	sync.Mutex
	web      *http.Client
	source   string // %s is the channel
	channels map[string]*cleanChannel
}

func (t *tvCleaner) get(ctx context.Context, addr string, limit int64) ([]byte, *url.URL, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Safari/537.36") // as Jellyfin
	res, err := t.web.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // without the long address, which has the session's token
		}
		return nil, nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = errors.New("too big")
	}
	return b, res.Request.URL, err
}

func (t *tvCleaner) list(ctx context.Context, addr string) ([]hlsPiece, error) {
	b, at, err := t.get(ctx, addr, 1<<20)
	if err != nil {
		return nil, err
	}
	return hlsPieces(string(b), at)
}

// fetch downloads a piece, tried twice; the keys were read before.
func (t *tvCleaner) fetch(ctx context.Context, p hlsPiece, keys map[string][]byte) (b []byte, err error) {
	for range 2 {
		if b, _, err = t.get(ctx, p.url, 24<<20); err == nil {
			if p.key == "" {
				return b, nil
			}
			return p.decrypt(b, keys[p.key])
		}
	}
	return nil, err
}

// update brings the pieces that came out since the last time.
func (t *tvCleaner) update(ctx context.Context, id string, c *cleanChannel) error {
	var video, audio []hlsPiece
	lists := func() (err error) {
		if video, err = t.list(ctx, c.video); err == nil && c.audio != "" {
			audio, err = t.list(ctx, c.audio)
		}
		return err
	}
	if c.video == "" || lists() != nil { // a first time, or its session ended
		b, at, err := t.get(ctx, fmt.Sprintf(t.source, id), 1<<20)
		if err != nil {
			return err
		}
		if c.video, c.audio, err = hlsMaster(string(b), at); err != nil {
			return err
		}
		c.last = -1
		if err := lists(); err != nil {
			c.video = ""
			return err
		}
		if i := slices.IndexFunc(video, func(p hlsPiece) bool { return p.url == c.lastURL }); i >= 0 {
			c.last = video[i].seq
		} else if len(video) > 4 { // close to live
			c.last = video[len(video)-5].seq
		}
	}
	if len(video) == 0 {
		return errors.New("empty playlist")
	}
	if newest := video[len(video)-1].seq; newest < c.last {
		c.last = newest - 1 // it started to count again
	}
	for i, v := range video {
		if v.seq <= c.last {
			continue
		}
		want := []hlsPiece{v}
		if c.audio != "" {
			if a := slices.IndexFunc(audio, func(p hlsPiece) bool { return p.seq == v.seq }); a >= 0 {
				want = append(want, audio[a])
			} else if len(video)-i < 3 {
				break // its sound is about to come
			}
		}
		for _, p := range want {
			if p.key != "" && c.keys[p.key] == nil {
				k, _, err := t.get(ctx, p.key, 16)
				if err != nil {
					return fmt.Errorf("key: %w", err)
				}
				if c.keys == nil || len(c.keys) > 32 {
					c.keys = map[string][]byte{}
				}
				c.keys[p.key] = k
				// the other piece's key may just have been dropped with the old ones
				for _, q := range want {
					if q.key != "" && c.keys[q.key] == nil {
						if c.keys[q.key], _, err = t.get(ctx, q.key, 16); err != nil {
							return fmt.Errorf("key: %w", err)
						}
					}
				}
			}
		}
		data, errs := make([][]byte, len(want)), make([]error, len(want))
		var wg sync.WaitGroup
		for j, p := range want {
			wg.Go(func() { data[j], errs[j] = t.fetch(ctx, p, c.keys) })
		}
		wg.Wait()
		if ctx.Err() != nil {
			return ctx.Err() // it is tried again the next time
		}
		c.last, c.lastURL = v.seq, v.url
		if errs[0] != nil {
			log.Printf("tv-clean: %s: piece %d lost: %v", id, v.seq, errs[0])
			continue
		}
		sound := data[0] // image and sound together
		if len(want) > 1 {
			if sound = data[1]; errs[1] != nil {
				log.Printf("tv-clean: %s: sound of piece %d lost: %v", id, v.seq, errs[1])
			}
		} else if c.audio != "" {
			sound = nil
		}
		breaks := c.clean.breaks
		out, dur, err := c.clean.join(data[0], sound)
		if c.clean.breaks > breaks {
			log.Printf("tv-clean: %s: joined a break at piece %d", id, v.seq)
		}
		if err != nil {
			log.Printf("tv-clean: %s: piece %d left out: %v", id, v.seq, err)
			continue
		}
		c.n++
		c.pieces = append(c.pieces, cleanPiece{c.n, dur, out})
		c.pieces = slices.Delete(c.pieces, 0, max(0, len(c.pieces)-cleanKeep))
	}
	return nil
}

func (t *tvCleaner) channel(id string, create bool) *cleanChannel {
	t.Lock()
	defer t.Unlock()
	c := t.channels[id]
	if c == nil && create {
		// counted from the clock, so that a restart never goes back
		c = &cleanChannel{last: -1, n: int(time.Now().Unix())}
		t.channels[id] = c
	}
	if c != nil {
		c.used = time.Now()
	}
	return c
}

func (t *tvCleaner) forget(idle time.Duration) {
	t.Lock()
	defer t.Unlock()
	for id, c := range t.channels {
		if time.Since(c.used) > idle {
			delete(t.channels, id)
		}
	}
}

var plutoID = regexp.MustCompile(`^[0-9a-f]{24}$`)

func (t *tvCleaner) playlist(w http.ResponseWriter, r *http.Request) {
	id, ok := strings.CutSuffix(r.PathValue("file"), ".m3u8")
	if !ok || !plutoID.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	c := t.channel(id, true)
	c.Lock()
	defer c.Unlock()
	// not the request's context: a player that gives up must not cost the next one a piece
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := t.update(ctx, id, c); err != nil {
		log.Printf("tv-clean: %s: %v", id, err)
		if len(c.pieces) == 0 {
			http.Error(w, "stream unavailable", http.StatusBadGateway)
			return
		}
	}
	if len(c.pieces) == 0 {
		http.Error(w, "nothing yet", http.StatusServiceUnavailable)
		return
	}
	show := c.pieces[max(0, len(c.pieces)-cleanKeep+3):] // the oldest are for who is late
	longest := slices.MaxFunc(show, func(a, b cleanPiece) int { return cmp.Compare(a.dur, b.dur) }).dur
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n",
		int(math.Ceil(longest.Seconds())), show[0].n)
	for _, p := range show {
		fmt.Fprintf(w, "#EXTINF:%.3f,\n%s/%d.ts\n", p.dur.Seconds(), id, p.n)
	}
}

func (t *tvCleaner) piece(w http.ResponseWriter, r *http.Request) {
	name, _ := strings.CutSuffix(r.PathValue("piece"), ".ts")
	n, err := strconv.Atoi(name)
	c := t.channel(r.PathValue("id"), false)
	if err != nil || c == nil {
		http.NotFound(w, r)
		return
	}
	c.Lock()
	i := slices.IndexFunc(c.pieces, func(p cleanPiece) bool { return p.n == n })
	var data []byte
	if i >= 0 {
		data = c.pieces[i].data
	}
	c.Unlock()
	if data == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}

func (t *tvCleaner) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /pluto/{file}", t.playlist)
	mux.HandleFunc("GET /pluto/{id}/{piece}", t.piece)
	return mux
}

func serveClean(listen string) {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: publicOnly}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext, tr.Proxy = dialer.DialContext, nil
	t := &tvCleaner{source: "https://jmp2.uk/plu-%s.m3u8", channels: map[string]*cleanChannel{},
		web: &http.Client{Timeout: 10 * time.Second, Transport: tr, CheckRedirect: httpsOnly}}
	go func() {
		for range time.Tick(time.Minute) {
			t.forget(cleanIdle)
		}
	}()
	srv := &http.Server{Addr: listen, Handler: t.routes(), ReadHeaderTimeout: 10 * time.Second}
	log.Printf("tv-clean listening on %s", listen)
	log.Fatal(srv.ListenAndServe())
}

// ---------------------------------------------------------------- labctl's side

var plutoStream = regexp.MustCompile(`^https://jmp2\.uk/plu-([0-9a-f]{24})\.m3u8$`)

// cleaned is the address Jellyfin gets for a channel: canais.json keeps the real one.
func cleaned(base, addr string) string {
	if m := plutoStream.FindStringSubmatch(addr); m != nil && base != "" {
		return strings.TrimSuffix(base, "/") + "/pluto/" + m[1] + ".m3u8"
	}
	return addr
}

// syncList writes canais.m3u again when a new version or setting makes it differently.
func (t *iptv) syncList() {
	if !t.busy.TryLock() {
		return
	}
	defer t.busy.Unlock()
	r, err := t.rules()
	if err != nil {
		return // a lab without Jellyfin
	}
	list, err := t.channels()
	if err != nil {
		return
	}
	if before, err := os.ReadFile(t.path("canais.m3u")); err != nil || string(before) == t.playlist(r, list) {
		return
	}
	if err := t.save(list); err != nil {
		log.Printf("iptv: %v", err)
	} else if note := t.tellJellyfin(); note != "" {
		log.Printf("iptv: %s", note)
	}
}
