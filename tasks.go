package main

// The ztask board: every ztask store pushed to the box (desktop, work, ...) as sticky
// notes. Each store is a bare repo $HOMELAB_DIR/ztask/<name>.git whose post-receive hook
// checks main out into $HOMELAB_DIR/ztask/<name>/; this file only reads those copies
// (tasks_orders.go changes tasks).

import (
	"bufio"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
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

	Rank    int    `json:"rank"`    // of its priority, 0 first
	Pos     int    `json:"pos"`     // where the user put it in its column; -1: not placed yet
	Group   string `json:"group"`   // the board's column: next, now, blocked, done
	Active  string `json:"active"`  // last time anything was logged about it
	Auto    bool   `json:"auto"`    // opened by `ztask scan` for uncommitted work
	Old     bool   `json:"old"`     // finished more than a week ago
	Waiting bool   `json:"waiting"` // changed on the board, not yet applied by its computer
}

// ztaskRefusal is an order its computer did not apply.
type ztaskRefusal struct {
	Store string `json:"store"`
	Task  string `json:"task"`
	Why   string `json:"why"`
	TS    string `json:"ts"`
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

const doneRecent = 7 * 24 * time.Hour

// ztaskTasks reads every task of every store, with its decisions, last note and plan, as it
// will be once the orders still waiting are applied; and the orders refused in the last day.
func (c config) ztaskTasks() ([]ztaskTask, []ztaskRefusal, error) {
	all, refused := []ztaskTask{}, []ztaskRefusal{}
	ago := func(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339) }
	for _, store := range c.ztaskStores() {
		root := filepath.Join(c.ztaskDir(), store)
		files, err := filepath.Glob(filepath.Join(root, "tasks", "*.json"))
		if err != nil {
			return nil, nil, err
		}
		byID, handled := map[string]int{}, map[string]bool{}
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
			t.Store, t.Active, t.Auto = store, t.Updated, slices.Contains(t.Tags, "auto")
			byID[t.ID] = len(all)
			all = append(all, t)
		}
		readZtaskLog(filepath.Join(root, "log.jsonl"), func(e ztaskEvent) {
			if e.Kind == "inbox" {
				id, result, _ := strings.Cut(e.Msg, " ")
				handled[id] = true
				if why, no := strings.CutPrefix(result, "refused: "); no && e.TS > ago(24*time.Hour) {
					refused = append(refused, ztaskRefusal{store, e.Task, why, e.TS})
				}
				return
			}
			i, ok := byID[e.Task]
			if !ok {
				return
			}
			all[i].Active = max(all[i].Active, e.TS)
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
		orders, err := c.orders(store)
		if err != nil {
			log.Printf("ztask inbox of %s: %v", store, err)
		}
		for _, o := range orders {
			if handled[o.ID] {
				continue
			}
			if o.Op == "create" {
				all = append(all, ztaskTask{ID: "nova-" + o.ID, Store: store, Project: o.Project, Created: o.At, Updated: o.At})
				o.apply(&all[len(all)-1])
			} else if i, ok := byID[o.Task]; ok {
				o.apply(&all[i])
			}
		}
	}
	places := c.places()
	for i := range all {
		t := &all[i]
		t.IsClosed, t.Rank = t.Closed(), rank(priorityRank, t.Priority)
		switch {
		case t.IsClosed:
			t.Group, t.Old = "done", t.Updated < ago(doneRecent)
		case t.Status == "in_progress":
			t.Group = "now"
		case t.Status == "blocked":
			t.Group = "blocked"
		default:
			t.Group = "next"
		}
		t.Pos = slices.Index(places[t.Group], t.Store+"/"+t.ID)
		if t.Decisions == nil {
			t.Decisions = []string{}
		}
	}
	return all, refused, nil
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

// apiTasks: every task of every store (control-pane shows them in the tasks tab): open ones
// by status, priority, then last change; finished ones most recent first.
func (a *app) apiTasks(w http.ResponseWriter, r *http.Request) {
	all, refused, err := a.cfg.ztaskTasks()
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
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
	if stores == nil {
		stores = []string{}
	}
	reply(w, map[string]any{"tasks": all, "stores": stores, "refused": refused})
}
