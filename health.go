package main

// The box's health, looked at every minute and told through gopush (lab-saude): a service that
// stopped or keeps restarting, disk or memory almost full, the internet gone, a reboot. A
// problem is told after three looks in a row and once, and again when it is over. What it
// cannot tell is the box itself being off: that needs someone outside.

import (
	"bufio"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const healthLooks = 3 // in a row, for a problem to begin or to end

// healthState is notify/health.json: what was told survives a restart of labctl.
type healthState struct {
	Boot string                   `json:"boot"`
	Told map[string]healthProblem `json:"told"`
}

type healthProblem struct {
	Text  string    `json:"text"`
	Since time.Time `json:"since"`
}

type health struct {
	healthState
	bad, good map[string]int
}

func newHealth(s healthState) *health {
	if s.Told == nil {
		s.Told = map[string]healthProblem{}
	}
	return &health{s, map[string]int{}, map[string]int{}}
}

// look takes what is wrong now and returns what to tell: new problems, and those that ended.
// They count as told only after done.
func (h *health) look(now map[string]string) (began, ended []string) {
	for id := range h.bad {
		if now[id] == "" {
			delete(h.bad, id)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(now)) {
		delete(h.good, id)
		h.bad[id]++
		if _, told := h.Told[id]; !told && h.bad[id] >= healthLooks {
			began = append(began, id)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(h.Told)) {
		if now[id] == "" {
			if h.good[id]++; h.good[id] >= healthLooks {
				ended = append(ended, id)
			}
		}
	}
	return began, ended
}

func (h *health) done(now map[string]string, began, ended []string, at time.Time) {
	for _, id := range began {
		h.Told[id] = healthProblem{now[id], at.Add(-(healthLooks - 1) * time.Minute)}
	}
	for _, id := range ended {
		delete(h.Told, id)
		delete(h.good, id)
	}
}

// ---------------------------------------------------------------- what is wrong now

var secondsUp = regexp.MustCompile(`^Up (Less than a second|\d+ seconds?)`)

// serviceProblems reads `docker ps`: service, state and status, tab separated.
func serviceProblems(ps string) map[string]string {
	res := map[string]string{}
	for l := range strings.Lines(ps) {
		f := strings.Split(strings.TrimSpace(l), "\t")
		if len(f) != 3 {
			continue
		}
		switch name, state, status := f[0], f[1], f[2]; {
		case state == "restarting" || state == "running" && secondsUp.MatchString(status):
			res["serviço "+name] = name + " está reiniciando sem parar"
		case state != "running":
			res["serviço "+name] = name + " parou (" + status + ")"
		case strings.Contains(status, "(unhealthy)"):
			res["serviço "+name] = name + " não responde"
		}
	}
	return res
}

// memoryFree is the percentage of memory still available.
func memoryFree(meminfo string) int {
	vals := map[string]int{}
	sc := bufio.NewScanner(strings.NewReader(meminfo))
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) >= 2 {
			vals[strings.TrimSuffix(f[0], ":")], _ = strconv.Atoi(f[1])
		}
	}
	if vals["MemTotal"] == 0 {
		return 100
	}
	return 100 * vals["MemAvailable"] / vals["MemTotal"]
}

func online() bool {
	for _, a := range []string{"1.1.1.1:443", "9.9.9.9:443"} {
		if c, err := net.DialTimeout("tcp", a, 4*time.Second); err == nil {
			c.Close()
			return true
		}
	}
	return false
}

func (c config) problems(told map[string]healthProblem) map[string]string {
	res := map[string]string{}
	out, err := run(30*time.Second, nil, "docker", "ps", "-a", "--filter", "label=com.docker.compose.project=homelab",
		"--filter", "label=com.docker.compose.oneoff=False", "--format", `{{.Label "com.docker.compose.service"}}`+"\t{{.State}}\t{{.Status}}")
	if err == nil {
		maps.Copy(res, serviceProblems(out))
	} else {
		res["docker"] = "o docker não responde"
		for id, p := range told { // unknown, so not over
			if strings.HasPrefix(id, "serviço ") {
				res[id] = p.Text
			}
		}
	}
	var fs syscall.Statfs_t
	if syscall.Statfs(c.homelab, &fs) == nil && fs.Blocks > 0 {
		if used := 100 - 100*fs.Bavail/fs.Blocks; used >= 90 {
			res["disco"] = fmt.Sprintf("disco quase cheio: %d%% usado, %s livres", used, bytesHuman(int64(fs.Bavail)*int64(fs.Bsize)))
		}
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		if free := memoryFree(string(b)); free < 7 {
			res["memória"] = fmt.Sprintf("memória quase cheia: só %d%% livre", free)
		}
	}
	if !online() {
		res["internet"] = "a caixa está sem internet"
	}
	return res
}

// ---------------------------------------------------------------- the watch

func (a *app) watchHealth(every time.Duration, sleepers []*sleeper) {
	file := filepath.Join(a.notify.dir, "health.json")
	for a.notify.server() == "" {
		time.Sleep(time.Hour)
	}
	var s healthState
	if err := readJSON(file, &s); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("health: %v (starting it again)", err)
		s = healthState{}
	}
	h := newHealth(s)
	for ; ; time.Sleep(every) {
		if b, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
			if boot := strings.TrimSpace(string(b)); boot != h.Boot {
				if h.Boot == "" || a.notify.send(topicHealth, message{Title: "A caixa reiniciou", Body: "Ela acabou de ligar; os serviços estão subindo.", Thread: "reinício", Alert: true}) == nil {
					h.Boot = boot
					a.saveHealth(h)
				}
			}
		}
		now := a.cfg.problems(h.Told)
		expected(now, sleepers)
		began, ended := h.look(now)
		if len(began)+len(ended) == 0 {
			continue
		}
		title, body := healthMessage(h, now, began, ended, time.Now())
		if err := a.notify.send(topicHealth, message{Title: title, Body: body, Thread: "caixa", Alert: len(began) > 0}); err != nil { // the next look tries again
			log.Printf("health: %s: %s (not told: %v)", title, body, err)
			continue
		}
		log.Printf("health: %s: %s", title, strings.ReplaceAll(body, "\n", "; "))
		h.done(now, began, ended, time.Now())
		a.saveHealth(h)
	}
}

func (a *app) saveHealth(h *health) {
	if err := a.notify.save("health.json", h.healthState); err != nil {
		log.Printf("health: %v", err)
	}
}

func healthMessage(h *health, now map[string]string, began, ended []string, at time.Time) (title, body string) {
	var lines []string
	for _, id := range began {
		lines = append(lines, now[id])
	}
	for _, id := range ended {
		lines = append(lines, fmt.Sprintf("%s: voltou ao normal (durou %d min)", id, int(at.Sub(h.Told[id].Since).Minutes())))
	}
	// the message takes the place of the one before: what is still wrong goes along
	for _, id := range slices.Sorted(maps.Keys(h.Told)) {
		if !slices.Contains(ended, id) {
			lines = append(lines, "continua: "+h.Told[id].Text)
		}
	}
	title = "Problema na caixa"
	if len(began) == 0 {
		title = "Caixa de volta ao normal"
		if len(h.Told) > len(ended) {
			title = "Um problema a menos na caixa"
		}
	}
	return title, strings.Join(lines, "\n")
}
