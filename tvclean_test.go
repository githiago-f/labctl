package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func stampBytes(mark byte, v int64) []byte {
	b := []byte{mark << 4, 0, 0, 0, 0}
	shiftStamp(b, v)
	return b
}

// fakeTS is a piece with one stream: n units, `step` ticks apart, each of two packets, the
// first with a PCR.
func fakeTS(pid int, kind byte, start, step int64, n int) []byte {
	out := tsTable(0, 0, []byte{0, 0xB0, 13, 0, 1, 0xC1, 0, 0, 0, 1, 0xE0 | 0x0F, 0xF0})
	out = append(out, tsTable(0xFF0, 0, []byte{2, 0xB0, 18, 0, 1, 0xC1, 0, 0, 0xE0 | byte(pid>>8), byte(pid), 0xF0, 0,
		kind, 0xE0 | byte(pid>>8), byte(pid), 0xF0, 0})...)
	for i := range int64(n) {
		dts := (start + i*step) & (tsWrap - 1)
		p := []byte{0x47, 0x40 | byte(pid>>8), byte(pid), 0x30, 7, 0x90}
		p = binary.BigEndian.AppendUint32(p, uint32(dts>>1))
		p = append(p, byte(dts&1)<<7|0x7E, 0)
		p = append(p, 0, 0, 1, 0xE0, 0, 0, 0x80, 0xC0, 10)
		p = append(append(p, stampBytes(3, dts+step)...), stampBytes(1, dts)...)
		out = append(append(out, p...), bytes.Repeat([]byte{0xAA}, tsPacket-len(p))...)
		p = []byte{0x47, byte(pid >> 8), byte(pid), 0x10}
		out = append(append(out, p...), bytes.Repeat([]byte{0xBB}, tsPacket-len(p))...)
	}
	return out
}

func TestStamps(t *testing.T) {
	for _, v := range []int64{0, 1, 90000, 1<<32 + 12345, tsWrap - 1} {
		if got := readStamp(stampBytes(3, v)); got != v {
			t.Errorf("stamp %d became %d", v, got)
		}
	}
	if tsDiff(10, tsWrap-10) != 20 || tsDiff(tsWrap-10, 10) != -20 {
		t.Error("the clock's end is not the short way")
	}
}

// plutoSource: 3 pieces of the programme, 3 of an ad (other ids, the clock from 1 s, not
// encrypted), 3 of the programme again, its clock 90 s ahead.
func plutoSource(t *testing.T, upTo *int) *httptest.Server {
	key := bytes.Repeat([]byte{7}, 16)
	prog := int64(tsWrap - 12*tsClock) // the source's own clock ends in the middle too
	piece := func(i int, sound bool) []byte {
		pid, kind, step, n, at := 0x1E1, byte(0x1B), int64(3000), 150, int64(i%3)*5*tsClock
		if sound {
			pid, kind, step, n = 0x2E1, 0x0F, 9000, 50
		}
		switch i / 3 {
		case 0:
			at += prog
		case 1:
			at, pid = at+tsClock, pid-0x50
		case 2:
			at += prog + 90*tsClock
		}
		return fakeTS(pid, kind, at&(tsWrap-1), step, n)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var i int
		switch p := r.URL.Path; {
		case strings.HasPrefix(p, "/plu-"):
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",DEFAULT=YES,URI=\"a.m3u8?x=1,2\"\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=100,CODECS=\"x,y\",AUDIO=\"a\"\nlow.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=900,AUDIO=\"a\"\nv.m3u8\n")
		case p == "/v.m3u8" || p == "/a.m3u8":
			first := max(0, *upTo-5)
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:%d\n", first)
			for i := first; i < *upTo; i++ {
				if i/3 == 1 {
					fmt.Fprint(w, "#EXT-X-DISCONTINUITY\n#EXT-X-KEY:METHOD=NONE\n")
				} else {
					fmt.Fprint(w, "#EXT-X-KEY:METHOD=AES-128,URI=\"/key\"\n")
				}
				fmt.Fprintf(w, "#EXTINF:5,\n%s%d.ts\n", p[1:2], i)
			}
		case p == "/key":
			_, _ = w.Write(key)
		default:
			if _, err := fmt.Sscanf(p[2:], "%d.ts", &i); err != nil {
				http.NotFound(w, r)
				return
			}
			b := piece(i, p[1] == 'a')
			if i/3 != 1 {
				pad := 16 - len(b)%16
				b = append(b, bytes.Repeat([]byte{byte(pad)}, pad)...)
				iv := make([]byte, 16)
				iv[15] = byte(i)
				c, _ := aes.NewCipher(key)
				cipher.NewCBCEncrypter(c, iv).CryptBlocks(b, b)
			}
			_, _ = w.Write(b)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestCleanThroughAnAd(t *testing.T) {
	upTo := 3
	src := plutoSource(t, &upTo)
	cl := &tvCleaner{web: src.Client(), source: src.URL + "/plu-%s.m3u8", channels: map[string]*cleanChannel{}}
	srv := httptest.NewServer(cl.routes())
	defer srv.Close()
	get := func(path string) string {
		t.Helper()
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != 200 {
			t.Fatalf("%s: %s %s", path, res.Status, b)
		}
		return string(b)
	}
	const id = "62545c0b002f4b0007688b61"
	seen, all := map[string]bool{}, []byte{}
	for ; upTo <= 9; upTo++ {
		for l := range strings.Lines(get("/pluto/" + id + ".m3u8")) {
			if l = strings.TrimSpace(l); l[0] != '#' && !seen[l] {
				seen[l] = true
				all = append(all, get("/pluto/"+l)...)
			} else if strings.HasPrefix(l, "#EXTINF") && l != "#EXTINF:5.000," {
				t.Errorf("odd duration: %s", l)
			}
		}
	}
	if len(seen) != 9 {
		t.Fatalf("%d pieces, want 9", len(seen))
	}
	if n := cl.channel(id, false).clean.breaks; n != 2 {
		t.Errorf("%d breaks, want 2: into the ad and out of it", n)
	}
	counts := map[int]byte{}
	for b := all; len(b) > 0; b = b[tsPacket:] {
		pid := int(b[1]&0x1F)<<8 | int(b[2])
		if pid != 0 && pid != cleanPMT && pid != cleanVideo && pid != cleanAudio {
			t.Fatalf("stray stream id %#x", pid)
		}
		if c, ok := counts[pid]; ok && b[3]&0x0F != (c+1)&0x0F {
			t.Fatalf("packets of %#x not counted in order", pid)
		}
		counts[pid] = b[3] & 0x0F
		if pid == cleanVideo && b[1]&0x40 != 0 {
			_, dts := pesStamps(b[:tsPacket])
			if pcr := int64(binary.BigEndian.Uint32(b[6:]))<<1 | int64(b[10]>>7); pcr != readStamp(dts) {
				t.Fatalf("the PCR (%d) did not follow the clock (%d)", pcr, readStamp(dts))
			}
		}
		if pid == cleanAudio && b[3]&0x20 != 0 && b[5]&0x10 != 0 {
			t.Fatal("the sound kept its own PCR")
		}
	}
	for _, s := range []struct {
		kind byte
		step int64
		n    int
	}{{0x1B, 3000, 9 * 150}, {0x0F, 9000, 9 * 50}} {
		u, _, err := demux(all, s.kind)
		if err != nil || len(u) != s.n {
			t.Fatalf("stream %#x: %d units, want %d (%v)", s.kind, len(u), s.n, err)
		}
		if u[0].dts != 10*tsClock {
			t.Errorf("stream %#x starts at %d", s.kind, u[0].dts)
		}
		for i := 1; i < len(u); i++ {
			if d := u[i].dts - u[i-1].dts; d != s.step {
				t.Fatalf("stream %#x jumps %d ticks at unit %d", s.kind, d, i)
			}
		}
	}
}

func TestCleanRefusesOtherAddresses(t *testing.T) {
	cl := &tvCleaner{web: http.DefaultClient, source: "http://127.0.0.1:1/%s", channels: map[string]*cleanChannel{}}
	for _, p := range []string{"/pluto/x.m3u8", "/pluto/62545c0b002f4b0007688b61", "/pluto/62545c0b002f4b0007688b61/1.ts", "/"} {
		w := httptest.NewRecorder()
		cl.routes().ServeHTTP(w, httptest.NewRequest("GET", p, nil))
		if w.Code != 404 {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
	const pluto = "https://jmp2.uk/plu-62545c0b002f4b0007688b61.m3u8"
	if got := cleaned("http://tv-clean:8097", pluto); got != "http://tv-clean:8097/pluto/62545c0b002f4b0007688b61.m3u8" {
		t.Error(got)
	}
	if cleaned("", pluto) != pluto || cleaned("http://x", "https://e.com/a.m3u8") != "https://e.com/a.m3u8" {
		t.Error("changed an address it should not")
	}
}
