package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The gate is the only part of a manager with a network connection. Claude
// can't reach it except through the proxy socket and the outbox.

// gateRules follows manager.toml, and keeps the last good rules on an error.
type gateRules struct {
	file string

	mu     sync.Mutex
	cfg    managerConfig
	broken string
}

func (g *gateRules) config() managerConfig {
	g.mu.Lock()
	defer g.mu.Unlock()
	c, err := loadManagerConfig(g.file)
	if err == nil {
		g.cfg, g.broken = *c, ""
	} else if err.Error() != g.broken {
		g.broken = err.Error()
		fmt.Fprintln(os.Stderr, "ccs: keeping the last good settings:", err)
	}
	return g.cfg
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
	rules  *gateRules
	work   string // has schedule.toml, written by Claude
	state  string // only the gate can write here
	outbox string
	send   func(string) error
	failed string
}

// watchSchedule reports every change to the schedule, so that Claude can't add
// a lasting job unseen.
func (g *gate) watchSchedule() error {
	now, err := readIn(g.work, "schedule.toml")
	if err != nil {
		now = ""
	}
	seen := filepath.Join(g.state, "schedule.toml")
	b, err := os.ReadFile(seen)
	if first := err != nil; first || string(b) == now {
		if first {
			return os.WriteFile(seen, []byte(now), 0o600)
		}
		return nil
	}
	if text := scheduleChanges(string(b), now); text != "" {
		if err := queueMessage(filepath.Join(g.state, "queue"), text); err != nil {
			return err
		}
	}
	return os.WriteFile(seen, []byte(now), 0o600)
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

// deliver sends waiting messages, oldest first. One that can't be sent stays.
func (g *gate) deliver(now time.Time) error {
	if quiet, _ := inQuiet(g.rules.config().Quiet, now); quiet {
		return nil
	}
	sent := 0
	for _, dir := range []string{filepath.Join(g.state, "queue"), g.outbox} {
		list, err := os.ReadDir(dir) // sorted by name, which is the time
		if err != nil {
			return err
		}
		for _, e := range list {
			if strings.HasPrefix(e.Name(), ".") {
				continue // still being written
			}
			if sent == 5 { // per round, so a loop can't flood you
				return nil
			}
			file := filepath.Join(dir, e.Name())
			text, err := readIn(dir, e.Name())
			if err == nil && strings.TrimSpace(text) != "" {
				if err := g.send(text); err != nil {
					return err
				}
				sent++
			}
			if err := os.RemoveAll(file); err != nil {
				return err
			}
		}
	}
	return nil
}

// sender returns how to reach you, from telegram.json and the gate's secrets.
func sender(config string) func(string) error {
	token, hook := os.Getenv("TELEGRAM_BOT_TOKEN"), os.Getenv("SLACK_WEBHOOK_URL")
	return func(text string) error {
		var access struct{ AllowFrom []string }
		if b, err := os.ReadFile(filepath.Join(config, "telegram.json")); err == nil {
			if err := json.Unmarshal(b, &access); err != nil {
				return err
			}
		}
		if token != "" && len(access.AllowFrom) > 0 {
			return sendTelegram(token, access.AllowFrom[0], text)
		}
		if hook != "" {
			return sendSlack(hook, text)
		}
		fmt.Println("ccs: no Telegram or Slack to send this to:", text)
		return nil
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
	rules := &gateRules{file: filepath.Join(configMount, "manager.toml")}
	p := &proxy{rules: rules.rules, hint: "Ask the user to add it to `allow` in manager.toml:"}
	if err := serve(runDir, p, nil); err != nil {
		return err
	}
	g := &gate{rules: rules, work: workMount, state: gateMount, outbox: outboxMount, send: sender(configMount)}
	for ; ; time.Sleep(5 * time.Second) {
		for _, err := range []error{g.watchSchedule(), g.deliver(time.Now())} {
			if err != nil && err.Error() != g.failed {
				g.failed = err.Error()
				fmt.Fprintln(os.Stderr, "ccs:", err)
			}
		}
	}
}
