package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The gate is the only part of a manager with a network connection. Claude
// can't reach it except through the proxy socket and the outbox.

// gateRules follows manager.toml, and keeps the last good settings on an error,
// also after a restart.
type gateRules struct {
	file, saved string

	mu      sync.Mutex
	text    string // what cfg was read from
	cfg     managerConfig
	lastErr string
}

// lastGood reads the settings, or the saved ones if they have an error.
func lastGood(file, saved string) (*managerConfig, error) {
	c, err := loadManagerConfig(file)
	if err != nil {
		if old, oldErr := loadManagerConfig(saved); oldErr == nil {
			fmt.Fprintln(os.Stderr, "ccs: using the last good settings:", err)
			return old, nil
		}
	}
	return c, err
}

func newGateRules(file, saved string) (*gateRules, error) {
	c, err := lastGood(file, saved)
	if err != nil {
		return nil, err
	}
	g := &gateRules{file: file, saved: saved, cfg: *c}
	g.config() // saves good ones
	return g, nil
}

func (g *gateRules) config() managerConfig {
	g.mu.Lock()
	defer g.mu.Unlock()
	b, err := os.ReadFile(g.file)
	if err == nil && string(b) == g.text {
		return g.cfg
	}
	var c *managerConfig
	if err == nil {
		c, err = parseManagerConfig(string(b))
	}
	if err == nil {
		err = replaceFile(g.saved, string(b), 0o600)
	}
	if err == nil {
		g.cfg, g.text, g.lastErr = *c, string(b), ""
	} else if err.Error() != g.lastErr {
		g.lastErr = err.Error()
		fmt.Fprintln(os.Stderr, "ccs: keeping the last good settings:", err)
	}
	return g.cfg
}

// replaceFile never leaves half a file.
func replaceFile(file, text string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(file+".new", []byte(text), mode); err != nil {
		return err
	}
	return os.Rename(file+".new", file)
}

func (g *gateRules) rules() []rule {
	c := g.config()
	list := append([]string{}, defaultAllow...)
	if c.Telegram {
		list = append(list, "api.telegram.org")
	}
	out, _ := parseRules(append(list, c.Allow...))
	return out
}

type gate struct {
	rules    *gateRules
	work     string // has schedule.toml and checks/, written by Claude
	state    string // only the gate can write here
	outbox   string
	send     func(string) (rest string, err error)
	rejected string // the schedule last reported as broken
}

// rejectedFile has the reason while a schedule isn't accepted.
const rejectedFile = "rejected"

// tell queues a message of the gate's own, which Claude can't change.
func (g *gate) tell(text string) error { return queueMessage(filepath.Join(g.state, "queue"), text) }

// accept replaces one file that the manager runs.
func (g *gate) accept(name, text string, mode os.FileMode) error {
	return replaceFile(filepath.Join(g.state, "accepted", name), text, mode)
}

// watchSchedule reports every change to the schedule and then accepts it. The
// manager runs only the accepted copy, which Claude can't write, so a job can't
// run unreported and a broken file changes nothing.
func (g *gate) watchSchedule() error {
	text, err := readIn(g.work, "schedule.toml")
	if err != nil {
		text = "" // deleted, or not a file
	}
	text += summaryJob(g.rules.config().Summary)
	old, err := os.ReadFile(filepath.Join(g.state, "accepted", "schedule.toml"))
	first := errors.Is(err, fs.ErrNotExist)
	if err != nil && !first {
		return err
	}
	reason := filepath.Join(g.state, "accepted", rejectedFile)
	after, err := parseSchedule(text)
	if err != nil {
		if text == g.rejected {
			return nil
		}
		g.rejected = text
		msg := "schedule.toml has an error, so the last good schedule stays in use: " + err.Error()
		return errors.Join(g.tell(msg), os.WriteFile(reason, []byte(msg), 0o600))
	}
	g.rejected = ""
	os.Remove(reason)
	if text == string(old) && !first {
		return nil
	}
	if !first {
		before, err := parseSchedule(string(old))
		if err != nil {
			return err
		}
		if msg := scheduleChanges(before, after); msg != "" {
			if err := g.tell(msg); err != nil {
				return err
			}
		}
	}
	return g.accept("schedule.toml", text, 0o600)
}

var scriptRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,60}$`)

const maxScript = 64 << 10

// watchScripts does the same for the scripts in checks/, which jobs run.
func (g *gate) watchScripts() error {
	list, err := os.ReadDir(filepath.Join(g.state, "accepted", "checks"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	names := map[string]bool{}
	for _, e := range list {
		names[e.Name()] = true
	}
	if r, err := os.OpenRoot(g.work); err == nil {
		defer r.Close()
		if f, err := r.OpenFile("checks", os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
			defer f.Close()
			found, _ := f.Readdirnames(100) // shortcut: 100 scripts, raise it if you ever need more
			for _, n := range found {
				names[n] = true
			}
		}
	}
	for _, n := range slices.Sorted(maps.Keys(names)) {
		if !scriptRe.MatchString(n) || strings.HasSuffix(n, ".new") {
			continue
		}
		name := filepath.Join("checks", n)
		file := filepath.Join(g.state, "accepted", name)
		old, oldErr := os.ReadFile(file)
		text, err := readIn(g.work, name)
		if err != nil {
			if oldErr == nil {
				if err := errors.Join(g.tell("Removed script "+name), os.Remove(file)); err != nil {
					return err
				}
			}
			continue
		}
		if oldErr == nil && text == string(old) || len(text) > maxScript {
			continue
		}
		msg := "New script " + name
		if oldErr == nil {
			msg = "Changed script " + name
		}
		shown := text
		if len(text) > 3000 {
			shown = text[:3000]
			msg += fmt.Sprintf(" (the first 3000 of %d bytes)", len(text))
		}
		if err := g.tell(msg + ":\n" + shown); err != nil {
			return err
		}
		if err := g.accept(name, text, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// readIn reads a small regular file that Claude may have replaced with a link
// or a pipe. os.Root keeps links inside dir.
func readIn(dir, name string) (string, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer r.Close()
	f, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", name)
	}
	b, err := io.ReadAll(io.LimitReader(f, 256<<10))
	return string(b), err
}

// release is when a message from the time made may be sent: at once, or after
// quiet hours and the morning summary's time.
func release(c managerConfig, made time.Time) time.Time {
	quiet, _ := inQuiet(c.Quiet, made)
	if !quiet {
		return made
	}
	next := func(from time.Time, clock string) time.Time {
		t, err := time.Parse("15:04", clock)
		if err != nil {
			return from
		}
		n := time.Date(from.Year(), from.Month(), from.Day(), t.Hour(), t.Minute(), 0, 0, from.Location())
		if n.Before(from) {
			n = n.AddDate(0, 0, 1)
		}
		return n
	}
	_, to, _ := strings.Cut(c.Quiet, "-")
	end := next(made, to)
	summary := next(end, c.Summary)
	if early, _ := inQuiet(c.Quiet, summary); early {
		return end
	}
	return summary
}

// deliver sends what is waiting as one message, oldest first and at most five
// at a time. What can't be sent stays.
func (g *gate) deliver(now time.Time) error {
	cfg := g.rules.config()
	if quiet, _ := inQuiet(cfg.Quiet, now); quiet {
		return nil
	}
	var files, texts []string
	for _, dir := range []string{filepath.Join(g.state, "queue"), g.outbox} {
		list, err := os.ReadDir(dir) // sorted by name, which is the time
		if err != nil {
			return err
		}
		for _, e := range list {
			if strings.HasPrefix(e.Name(), ".") || len(files) == 5 {
				continue // still being written, or for the next round
			}
			st, err := e.Info()
			if err != nil {
				continue
			}
			// Claude can set a file's time: one in the future counts as new.
			if made := st.ModTime(); made.Before(now) && now.Before(release(cfg, made)) {
				continue
			}
			files = append(files, filepath.Join(dir, e.Name()))
			text, err := readIn(dir, e.Name())
			text = strings.TrimSpace(strings.ToValidUTF8(text, "?")) // as it is sent
			if err == nil && text != "" {
				texts = append(texts, text)
			}
		}
	}
	var sendErr error
	if all := strings.Join(texts, "\n\n"); all != "" {
		var rest string
		rest, sendErr = g.send(all)
		if sendErr != nil && rest == all {
			return sendErr
		}
		if sendErr != nil { // the first part arrived: keep only the rest
			if err := g.tell(rest); err != nil {
				return err
			}
		}
	}
	for _, f := range files {
		sendErr = errors.Join(sendErr, os.RemoveAll(f))
	}
	return sendErr
}

// sender returns how to reach you, from telegram.json and the gate's secrets.
func sender(config string) func(string) (string, error) {
	token, hook := os.Getenv("TELEGRAM_BOT_TOKEN"), os.Getenv("SLACK_WEBHOOK_URL")
	return func(text string) (string, error) {
		var access struct{ AllowFrom []string }
		if b, err := os.ReadFile(filepath.Join(config, "telegram.json")); err == nil {
			if err := json.Unmarshal(b, &access); err != nil {
				return text, err
			}
		}
		if token != "" && len(access.AllowFrom) > 0 {
			return sendTelegram(token, access.AllowFrom[0], text)
		}
		if hook != "" {
			return sendSlack(hook, text)
		}
		fmt.Println("ccs: no Telegram or Slack to send this to:", text)
		return "", nil
	}
}

func gateMain() error {
	// The image points these at the gate itself.
	for _, e := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		os.Unsetenv(e)
	}
	old, _ := filepath.Glob(filepath.Join(runDir, "*.sock"))
	for _, s := range old {
		os.Remove(s)
	}
	rules, err := newGateRules(filepath.Join(configMount, "manager.toml"), filepath.Join(gateMount, "accepted", "manager.toml"))
	if err != nil {
		return err
	}
	p := &proxy{rules: rules.rules, hint: "Ask the user to add it to `allow` in manager.toml:"}
	if err := serve(runDir, p, nil); err != nil {
		return err
	}
	g := &gate{rules: rules, work: workMount, state: gateMount, outbox: outboxMount, send: sender(configMount)}
	var last [3]string // log each error once
	for ; ; time.Sleep(5 * time.Second) {
		for i, err := range []error{g.watchScripts(), g.watchSchedule(), g.deliver(time.Now())} {
			msg := fmt.Sprint(err)
			if err != nil && msg != last[i] {
				fmt.Fprintln(os.Stderr, "ccs:", err)
			}
			last[i] = msg
		}
	}
}
