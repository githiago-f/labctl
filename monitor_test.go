package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTVCheck(t *testing.T) {
	tv := newTVLab(t)
	test := func(strikes, ok, total int, want ...string) {
		t.Helper()
		gotOK, gotTotal, changes, err := tv.check(strikes)
		var got []string
		for _, c := range changes {
			got = append(got, c.Name+": "+c.What)
		}
		if err != nil || gotOK != ok || gotTotal != total || strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("%d of %d, %q, %v", gotOK, gotTotal, got, err)
		}
	}
	tv.mute["b"] = true // its playlist is fine: only playing it shows the problem
	tv.streams = `[]`
	test(2, 3, 3) // by itself, the first failure only marks it
	list, _ := tv.channels()
	if c := list[1]; c.state() != "unstable" || c.Error != "sem som" || c.uptime() != 0 || !strings.Contains(tv.read("canais.m3u"), "Canal B") {
		t.Fatalf("%+v", c)
	}
	test(2, 2, 3, "Canal B, o segundo: saiu das TVs: sem som")
	if m := tv.read("canais.m3u"); strings.Contains(m, "Canal B") || !strings.Contains(m, `tvg-id="A.br" tvg-chno="1" group-title="Brasil",Canal A`) {
		t.Fatalf("playlist:\n%s", m)
	}
	// the catalogue learned a new address of it; the one on a blocked host is not taken
	tv.streams = `[{"channel":"B.br","url":"https://restream.example/b/master.m3u8","quality":"1080p"},
		{"channel":"A.br","feed":"SD","url":"SRV/a2/master.m3u8"}]`
	test(1, 2, 3)
	tv.dead["a"], tv.mute["b"] = true, false
	test(1, 3, 3, "Canal A: endereço novo, do catálogo", "Canal B, o segundo: voltou ao ar")
	if list, _ = tv.channels(); list[1].uptime() != 25 || list[1].state() != "ok" {
		t.Fatalf("%+v", list[1])
	}
	// everything failing at once is the internet, not the channels; nor is Jellyfin being down
	before := tv.read("canais.json")
	tv.dead["a2"], tv.dead["b"] = true, true
	if _, _, _, err := tv.check(1); err == nil || tv.read("canais.json") != before {
		t.Fatalf("the list changed during an outage (%v)", err)
	}
	tv.ready = func() error { return errors.New("down") }
	var said []string
	tv.tell = func(title, body string) { said = append(said, title+": "+body) }
	tv.begin()
	tv.round(1)
	m, err := tv.monitor()
	if err != nil || m.Error != "down" || tv.read("canais.json") != before || tv.mon.running {
		t.Fatalf("%+v %v", m, err)
	}
	if len(said) != 1 || !strings.Contains(said[0], "não testados") {
		t.Fatalf("%q", said)
	}
	tv.begin()
	if tv.round(1); len(said) != 1 {
		t.Fatalf("the same outage was told twice: %q", said)
	}
	if now := m.Finished; m.due(6*time.Hour, now.Add(50*time.Minute)) || !m.due(6*time.Hour, now.Add(time.Hour)) {
		t.Fatal("after an outage it should try again in an hour")
	}
}

// What is blocked on the page during a test stays blocked.
func TestTVCheckKeepsChanges(t *testing.T) {
	tv := newTVLab(t)
	told := 0
	tv.refresh = func() (string, error) { told++; return "", nil }
	tv.decode = func(string) error {
		if len(tv.read("bloqueados.json")) == 0 {
			tv.busy.Lock()
			defer tv.busy.Unlock()
			return tv.block("canal", "D.br", true)
		}
		return nil
	}
	tv.begin()
	tv.round(2)
	if m := tv.read("canais.m3u"); strings.Contains(m, "Canal D") || !strings.Contains(m, "Canal A") {
		t.Fatal(m)
	}
	told = 0
	said := []string{}
	tv.tell = func(title, body string) { said = append(said, title+": "+body) }
	tv.begin()
	tv.round(2)
	if len(said) != 0 {
		t.Fatalf("a routine round where nothing changed said %q", said)
	}
	tv.decode = func(addr string) error {
		if strings.Contains(addr, "/a/") {
			return errors.New("sem som")
		}
		return nil
	}
	tv.put(t, "monitor.json", `{}`)
	tv.begin()
	tv.round(2) // the first round ever
	if len(said) != 1 || said[0] != "TV: 1 de 2 canais tocando: 1 falharam e saem se falharem de novo: Canal A" {
		t.Fatalf("%q", said)
	}
	if told != 0 {
		t.Fatal("Jellyfin was told although nothing changed")
	}
}

func TestTVPlayed(t *testing.T) {
	for _, c := range []struct{ out, err, want string }{
		{"[out#0/mpegts @ 0x1] video:1121KiB audio:235KiB subtitle:0KiB", "", ""},
		{"[out#0/mpegts @ 0x1] video:1121KiB audio:235KiB subtitle:0KiB", "exit status 69", ""},
		{"[out#0/mpegts @ 0x1] video:3520KiB audio:0KiB subtitle:0KiB", "", "sem som"},
		{"video:0KiB audio:9KiB", "", "sem imagem"},
		{"video:0KiB audio:0KiB", "", "sem imagem nem som"},
		{"Error opening input files: Server returned 404 Not Found", "exit status 8", "HTTP 404"},
		{"Input #0, hls", "exit status 124", "trava"},
		{"Conversion failed!", "exit status 234", "não consegue abrir"},
	} {
		var in error
		if c.err != "" {
			in = errors.New(c.err)
		}
		err := played(c.out, in)
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("played(%q, %q) = %v, want %q", c.out, c.err, err, c.want)
		}
	}
}

func TestTVWatching(t *testing.T) {
	tv := newTVLab(t)
	if tv.watching() {
		t.Fatal("nothing is playing")
	}
	dir := filepath.Join(filepath.Dir(tv.dir), "jellyfin", "cache", "transcodes")
	os.MkdirAll(dir, 0o755)
	f := filepath.Join(dir, "x1.ts")
	os.WriteFile(f, nil, 0o644)
	if !tv.watching() {
		t.Fatal("a piece was just written")
	}
	old := time.Now().Add(-time.Hour)
	os.Chtimes(f, old, old)
	if tv.watching() {
		t.Fatal("that was an hour ago")
	}
}
