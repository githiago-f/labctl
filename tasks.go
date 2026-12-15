package main

// The ztask board: every ztask store pushed to the box (desktop, work, ...) as sticky
// notes. Each store is a bare repo $HOMELAB_DIR/ztask/<name>.git whose post-receive hook
// checks main out into $HOMELAB_DIR/ztask/<name>/; this page only reads those copies.

import (
	"bufio"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type ztaskTask struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Status      string   `json:"status"`
	Priority    string   `json:"priority"`
	Tags        []string `json:"tags"`
	Created     string   `json:"created"`
	Updated     string   `json:"updated"`
	Project     string   `json:"project"`

	Store     string   `json:"store"`
	Decisions []string `json:"decisions"` // "[HH:MM:SS YYYY-MM-DD] Decisão: ...", oldest first
	LastNote  string   `json:"lastNote"`
	Plan      string   `json:"plan"`
	IsClosed  bool     `json:"closed"`
}

type ztaskEvent struct {
	TS   string `json:"ts"`
	Task string `json:"task"`
	Kind string `json:"kind"`
	Msg  string `json:"msg"`
}

func (t ztaskTask) Closed() bool { return t.Status == "done" || t.Status == "cancelled" }

// isDecision mirrors ztask: a note starting with "Decisão:"/"Decision:", after an optional
// "[...]" stamp.
func isDecision(note string) bool {
	s := strings.TrimSpace(note)
	if strings.HasPrefix(s, "[") {
		i := strings.Index(s, "]")
		if i < 0 {
			return false
		}
		s = strings.TrimSpace(s[i+1:])
	}
	l := strings.ToLower(s)
	return strings.HasPrefix(l, "decisão:") || strings.HasPrefix(l, "decisao:") || strings.HasPrefix(l, "decision:")
}

func (c config) ztaskDir() string { return filepath.Join(c.homelab, "ztask") }

// ztaskStores lists the checked-out stores (directories with a tasks/ folder).
func (c config) ztaskStores() []string {
	entries, err := os.ReadDir(c.ztaskDir())
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || strings.HasSuffix(e.Name(), ".git") || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if st, err := os.Stat(filepath.Join(c.ztaskDir(), e.Name(), "tasks")); err == nil && st.IsDir() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

const maxTaskFile = 1 << 20

// ztaskTasks reads every task of every store, with its decisions, last note and plan.
func (c config) ztaskTasks() ([]ztaskTask, error) {
	var all []ztaskTask
	for _, store := range c.ztaskStores() {
		root := filepath.Join(c.ztaskDir(), store)
		files, err := filepath.Glob(filepath.Join(root, "tasks", "*.json"))
		if err != nil {
			return nil, err
		}
		byID := map[string]int{}
		for _, f := range files {
			if st, err := os.Lstat(f); err != nil || !st.Mode().IsRegular() || st.Size() > maxTaskFile {
				continue // never follow links out of the store
			}
			b, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			var t ztaskTask
			if json.Unmarshal(b, &t) != nil || t.ID == "" {
				continue
			}
			t.Store = store
			byID[t.ID] = len(all)
			all = append(all, t)
		}
		readZtaskLog(filepath.Join(root, "log.jsonl"), func(e ztaskEvent) {
			i, ok := byID[e.Task]
			if !ok {
				return
			}
			switch e.Kind {
			case "note":
				if isDecision(e.Msg) {
					all[i].Decisions = append(all[i].Decisions, strings.TrimSpace(e.Msg))
				} else {
					all[i].LastNote = e.Msg
				}
			case "plan":
				all[i].Plan = e.Msg
			}
		})
	}
	return all, nil
}

func readZtaskLog(path string, each func(ztaskEvent)) {
	if st, err := os.Lstat(path); err != nil || !st.Mode().IsRegular() {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	var events []ztaskEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var e ztaskEvent
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			events = append(events, e)
		}
	}
	if err := sc.Err(); err != nil {
		log.Printf("ztask log %s: %v (showing what was read)", path, err)
	}
	// merged stores are not in time order on disk; ztask sorts by time on read too
	sort.SliceStable(events, func(i, j int) bool { return events[i].TS < events[j].TS })
	for _, e := range events {
		each(e)
	}
}

var statusRank = map[string]int{"in_progress": 0, "blocked": 1, "planned": 2, "todo": 3, "done": 4, "cancelled": 5}
var priorityRank = map[string]int{"critical": 0, "high": 1, "medium": 2, "low": 3}

func rank(m map[string]int, k string) int {
	if v, ok := m[k]; ok {
		return v
	}
	return len(m)
}

// apiTasks: every task of every store (control-pane shows them as sticky notes): open ones
// by status, priority, then last change; finished ones most recent first.
func (a *app) apiTasks(w http.ResponseWriter, r *http.Request) {
	all, err := a.cfg.ztaskTasks()
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	for i := range all {
		all[i].IsClosed = all[i].Closed()
		if all[i].Decisions == nil {
			all[i].Decisions = []string{}
		}
	}
	sort.SliceStable(all, func(i, j int) bool {
		x, y := all[i], all[j]
		if x.IsClosed != y.IsClosed {
			return !x.IsClosed
		}
		if x.IsClosed {
			return x.Updated > y.Updated
		}
		if a, b := rank(statusRank, x.Status), rank(statusRank, y.Status); a != b {
			return a < b
		}
		if a, b := rank(priorityRank, x.Priority), rank(priorityRank, y.Priority); a != b {
			return a < b
		}
		return x.Updated > y.Updated
	})
	stores := a.cfg.ztaskStores()
	if all == nil {
		all = []ztaskTask{}
	}
	if stores == nil {
		stores = []string{}
	}
	reply(w, map[string]any{"tasks": all, "stores": stores})
}
