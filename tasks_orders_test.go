package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTaskOrders(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git here (the image's build stage)")
	}
	a, dir := testApp(t)
	h := a.routes()
	write := func(name, body string) {
		p := filepath.Join(dir, "ztask", name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("desktop/tasks/T-1.json", `{"id":"T-1","title":"Fix login","status":"in_progress","project":"app","updated":"2026-12-11T10:00:00Z"}`)
	write("desktop/config.json", `{"inbox":"lab"}`)
	write("work/tasks/T-1.json", `{"id":"T-1","title":"Other","status":"todo","project":"api","updated":"2026-12-11T10:00:00Z"}`)
	repo := filepath.Join(dir, "ztask", "desktop.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", repo).CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	const origin = "https://admin.lab.home.arpa"
	c := post(h, "/login", url.Values{"password": {"correct-horse-battery"}}, origin, nil).Result().Cookies()[0]
	order := func(body string, want int) {
		t.Helper()
		if w := postJSON(h, "/api/tasks", body, origin, c); w.Code != want {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	type board struct {
		Tasks   []ztaskTask
		Refused []ztaskRefusal
	}
	look := func() (b board) {
		t.Helper()
		if err := json.Unmarshal(get(h, "/api/tasks", c, nil).Body.Bytes(), &b); err != nil {
			t.Fatal(err)
		}
		return b
	}

	if w := postJSON(h, "/api/tasks", `{"store":"desktop","id":"T-1","status":"done"}`, "https://evil.example", c); w.Code != http.StatusForbidden {
		t.Fatalf("cross-site: %d", w.Code)
	}
	for _, bad := range []string{
		`{"store":"desktop","id":"T-1"}`, `{"store":"desktop","id":"T-1","status":"gone"}`, `{"store":"desktop","id":"T-9","status":"done"}`,
		`{"store":"desktop","id":"../x","status":"done"}`, `{"store":"../desktop","id":"T-1","status":"done"}`, `{"store":"desktop","title":"no project"}`,
		`{"store":"desktop","id":"T-1","note":"` + strings.Repeat("a", maxText+1) + `"}`,
	} {
		order(bad, http.StatusBadRequest)
	}
	order(`{"store":"work","id":"T-1","status":"done"}`, http.StatusConflict) // its ztask does not read orders

	order(`{"store":"desktop","id":"T-1","status":"done"}`, 200)
	order(`{"store":"desktop","id":"T-1","title":"","decision":["usar SSE","sem polling"]}`, 200)
	order(`{"store":"desktop","project":"app","title":"Write docs","status":"planned"}`, 200)
	b := look()
	if len(b.Tasks) != 3 {
		t.Fatalf("%+v", b)
	}
	for _, x := range b.Tasks {
		switch {
		case x.Store == "work" && x.Waiting,
			strings.HasPrefix(x.ID, "nova-") && (x.Group != "next" || !x.Waiting || x.Title != "Write docs"),
			x.Store == "desktop" && x.ID == "T-1" && (x.Group != "done" || !x.Waiting || len(x.Decisions) != 1):
			t.Fatalf("%+v", x)
		}
	}

	// the computer applied the first, refused the second, and has not seen the third
	list, err := a.cfg.orders("desktop")
	if err != nil || len(list) != 3 || list[0].Task != "T-1" || list[1].Note != "Decisão: usar SSE\nsem polling" {
		t.Fatalf("%v %+v", err, list)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	write("desktop/log.jsonl", `{"ts":"`+now+`","task":"T-1","kind":"inbox","msg":"`+list[0].ID+` ok"}`+"\n"+
		`{"ts":"`+now+`","task":"T-1","kind":"inbox","msg":"`+list[1].ID+` refused: no task T-1"}`+"\n")
	b = look()
	if len(b.Refused) != 1 || b.Refused[0].Why != "no task T-1" || b.Refused[0].Store != "desktop" {
		t.Fatalf("%+v", b.Refused)
	}
	for _, x := range b.Tasks {
		if x.ID == "T-1" && x.Waiting {
			t.Fatalf("handled orders still show: %+v", x)
		}
	}
	place := func(body string, want int) {
		t.Helper()
		if w := postJSON(h, "/api/tasks/order", body, origin, c); w.Code != want {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	place(`{"column":"now","keys":["../x"]}`, 400)
	place(`{"column":"done","keys":[]}`, 400)
	place(`{"column":"now","keys":["work/T-1","desktop/T-1"]}`, 200)
	for _, x := range look().Tasks { // T-1 of desktop is being done, the others were not placed
		if want := map[bool]int{true: 1, false: -1}[x.Store == "desktop" && x.ID == "T-1"]; x.Pos != want {
			t.Fatalf("pos %d, want %d: %+v", x.Pos, want, x)
		}
	}
	order(`{"store":"desktop","id":"T-1","priority":"high"}`, 200)
	if list, _ = a.cfg.orders("desktop"); len(list) != 2 {
		t.Fatalf("handled orders are not dropped: %+v", list)
	}
	exec.Command("git", "--git-dir", repo, "pack-refs", "--all").Run()
	if list, err = a.cfg.orders("desktop"); err != nil || len(list) != 2 {
		t.Fatalf("packed ref: %v %+v", err, list)
	}
}
