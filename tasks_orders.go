package main

// Changing tasks from the board. The box never writes to a ztask store: each computer is the
// only writer of its own, so nothing here can conflict with what it pushes. An order goes to
// refs/ztask/inbox of the store's bare repo, a blob {"commands": [...]}; that computer's ztask
// reads it every minute (`ztask config set inbox lab`), applies it and logs an "inbox" event,
// "<order id> ok" or "<order id> refused: <why>", which comes back with its next push. Until
// then the board shows the task as it will be, marked as waiting.

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	inboxRef  = "refs/ztask/inbox"
	maxOrders = 100 // waiting, per store
	maxText   = 2000
)

// ztaskOrder is ztask's Command (src/inbox.zig).
type ztaskOrder struct {
	ID       string `json:"id"`
	At       string `json:"at"`
	Op       string `json:"op"` // update, create
	Task     string `json:"task,omitempty"`
	Project  string `json:"project,omitempty"`
	Title    string `json:"title,omitempty"`
	Status   string `json:"status,omitempty"`
	Priority string `json:"priority,omitempty"`
	Note     string `json:"note,omitempty"`
	Plan     string `json:"plan,omitempty"`
}

var (
	taskID      = regexp.MustCompile(`^T-\d{1,9}$`)
	projectName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

func (c config) ztaskRepo(store string) string { return filepath.Join(c.ztaskDir(), store+".git") }

// storeGit runs git in a store's bare repo as the repo's owner: labctl is root, and an object
// folder made by root would stop that user's next push.
func (c config) storeGit(store string, stdin []byte, args ...string) ([]byte, error) {
	repo := c.ztaskRepo(store)
	fi, err := os.Stat(repo)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"--git-dir", repo}, args...)...)
	cmd.Env = append(os.Environ(), "HOME=/nonexistent")
	cmd.Stdin = bytes.NewReader(stdin)
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && os.Getuid() == 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: st.Uid, Gid: st.Gid}}
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// orders are the ones left in the store's inbox, handled or not.
func (c config) orders(store string) ([]ztaskOrder, error) {
	ref := filepath.Join(c.ztaskRepo(store), filepath.FromSlash(inboxRef)) // loose: only storeOrders writes it
	if _, err := os.Stat(ref); errors.Is(err, os.ErrNotExist) {
		if b, _ := os.ReadFile(filepath.Join(c.ztaskRepo(store), "packed-refs")); !bytes.Contains(b, []byte(" "+inboxRef)) {
			return nil, nil // the usual case, without starting git
		}
	}
	b, err := c.storeGit(store, nil, "cat-file", "blob", inboxRef)
	if err != nil {
		return nil, err
	}
	var in struct{ Commands []ztaskOrder }
	return in.Commands, json.Unmarshal(b, &in)
}

func (c config) storeOrders(store string, list []ztaskOrder) error {
	b, err := json.Marshal(map[string]any{"commands": list})
	if err != nil {
		return err
	}
	sha, err := c.storeGit(store, b, "hash-object", "-w", "--stdin")
	if err != nil {
		return err
	}
	_, err = c.storeGit(store, nil, "update-ref", inboxRef, strings.TrimSpace(string(sha)))
	return err
}

// takesOrders: the store's own config, pushed with it, says whether its computer reads the inbox.
func (c config) takesOrders(store string) bool {
	var conf struct{ Inbox string }
	err := readJSON(filepath.Join(c.ztaskDir(), store, "config.json"), &conf)
	return err == nil && conf.Inbox != "" && conf.Inbox != "off"
}

// apply shows on the task what the order will do to it.
func (o ztaskOrder) apply(t *ztaskTask) {
	set := func(field *string, v string) {
		if v != "" {
			*field = v
		}
	}
	set(&t.Title, o.Title)
	set(&t.Status, o.Status)
	set(&t.Priority, o.Priority)
	set(&t.Plan, o.Plan)
	if isDecision(o.Note) {
		t.Decisions = append(t.Decisions, o.Note)
	} else {
		set(&t.LastNote, o.Note)
	}
	t.Waiting = true
	t.Active = max(t.Active, o.At)
}

// sendOrder leaves an order in the store's inbox, dropping the ones already handled.
func (a *app) sendOrder(store string, o ztaskOrder) error {
	a.orders.Lock()
	defer a.orders.Unlock()
	list, err := a.cfg.orders(store)
	if err != nil {
		return err
	}
	handled := map[string]bool{}
	readZtaskLog(filepath.Join(a.cfg.ztaskDir(), store, "log.jsonl"), func(e ztaskEvent) {
		if e.Kind == "inbox" {
			id, _, _ := strings.Cut(e.Msg, " ")
			handled[id] = true
		}
	})
	list = slices.DeleteFunc(list, func(o ztaskOrder) bool { return handled[o.ID] })
	if len(list) >= maxOrders {
		return errors.New("há ordens demais esperando este computador")
	}
	o.ID, o.At = hex.EncodeToString(random(8)), time.Now().UTC().Format(time.RFC3339)
	return a.cfg.storeOrders(store, append(list, o))
}

// apiTaskOrder: {store, id, status | priority | title | note | decision | plan} changes a task;
// {store, project, title, status, priority} without an id creates one.
func (a *app) apiTaskOrder(w http.ResponseWriter, r *http.Request) {
	var in struct{ Store, ID, Project, Title, Status, Priority, Note, Decision, Plan string }
	if !decode(w, r, &in) {
		return
	}
	bad := func(msg string) { fail(w, http.StatusBadRequest, errors.New(msg)) }
	for _, s := range []*string{&in.Title, &in.Note, &in.Decision, &in.Plan} {
		if *s = strings.TrimSpace(*s); utf8.RuneCountInString(*s) > maxText {
			bad("texto longo demais")
			return
		}
	}
	if !slices.Contains(a.cfg.ztaskStores(), in.Store) {
		bad("computador desconhecido")
		return
	}
	if _, ok := statusRank[in.Status]; in.Status != "" && !ok {
		bad("status desconhecido")
		return
	}
	if _, ok := priorityRank[in.Priority]; in.Priority != "" && !ok {
		bad("prioridade desconhecida")
		return
	}
	o := ztaskOrder{Op: "update", Task: in.ID, Title: in.Title, Status: in.Status, Priority: in.Priority, Note: in.Note, Plan: in.Plan}
	if in.Decision != "" {
		o.Note = "Decisão: " + in.Decision
	}
	if in.ID == "" {
		o.Op, o.Project = "create", in.Project
		if in.Title == "" || !projectName.MatchString(in.Project) {
			bad("uma task nova precisa de título e projeto")
			return
		}
	} else if !taskID.MatchString(in.ID) {
		bad("task desconhecida")
		return
	} else if _, err := os.Stat(filepath.Join(a.cfg.ztaskDir(), in.Store, "tasks", in.ID+".json")); err != nil {
		bad("task desconhecida")
		return
	} else if o == (ztaskOrder{Op: "update", Task: in.ID}) {
		bad("nada para mudar")
		return
	}
	if !a.cfg.takesOrders(in.Store) {
		fail(w, http.StatusConflict, errors.New(in.Store+" ainda não aceita ordens: nele, atualize o ztask e rode  ztask config set inbox lab"))
		return
	}
	if err := a.sendOrder(in.Store, o); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	reply(w, map[string]string{"store": in.Store, "id": in.ID})
}
