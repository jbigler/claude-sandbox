package main

import (
	"cmp"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// A manager is an always-on Claude Code. It runs as two quadlets: ccs-NAME has
// Claude and no network, ccs-NAME-gate has the network and the rules. This file
// is the host side; gate.go and supervisor.go run in the containers.

const (
	managerImage   = "localhost/ccs-manager:latest"
	dashboardPort  = 8470
	telegramPlugin = "telegram@claude-plugins-official"
)

const managerUsage = `Usage:
  ccs manager create NAME [--project OWNER/REPO]... [--no-telegram] [--workers N]
  ccs manager secret NAME set|rm|list [VARIABLE]   GH_TOKEN, SLACK_WEBHOOK_URL, ...
  ccs manager setup NAME      pair Telegram, log in, change settings and plugins
  ccs manager start|restart NAME
  ccs manager stop NAME       until the next start or boot
  ccs manager attach NAME     its screen; Ctrl-b d leaves it running
  ccs manager shell NAME [COMMAND...]              bash, or one command, in there
  ccs manager allow NAME [--remove] DOMAIN...      host:443 for a private address
  ccs manager logs NAME [journalctl options]
  ccs manager list
  ccs manager status NAME
  ccs manager remove NAME     keeps its folder
  ccs manager dashboard [stop]
  ccs manager --host HOST ...  any of these on another computer, over SSH

Each manager's folder is ~/.local/share/ccs-managers/NAME, or in managers_dir if
~/.config/ccs/config.toml has one.
`

//go:embed templates
var templates embed.FS

var (
	managerRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)
	repoRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$`)
	memoryRe  = regexp.MustCompile(`^[1-9][0-9]*[mg]$`)
)

type managerConfig struct {
	Projects []string `toml:"projects"`
	Allow    []string `toml:"allow"`
	Quiet    string   `toml:"quiet"`
	Summary  string   `toml:"summary"`
	Memory   string   `toml:"memory"`
	Workers  int      `toml:"workers"`
	Packages []string `toml:"packages"`

	Calendars     []calendarConfig `toml:"calendar"`
	Telegram      bool             `toml:"telegram"`
	RemoteControl bool             `toml:"remote_control"`
}

func loadManagerConfig(file string) (*managerConfig, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	c, err := parseManagerConfig(string(b))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return c, nil
}

func parseManagerConfig(text string) (*managerConfig, error) {
	c := &managerConfig{Memory: "3g", Workers: 1}
	md, err := toml.Decode(text, c)
	if err == nil && len(md.Undecoded()) > 0 {
		err = fmt.Errorf("unknown setting %s", md.Undecoded()[0])
	}
	if err == nil {
		_, err = parseRules(c.Allow)
	}
	if err == nil {
		_, err = inQuiet(c.Quiet, time.Now())
	}
	if err == nil && c.Summary != "" {
		_, err = time.Parse("15:04", c.Summary)
	}
	if err == nil {
		err = checkCalendars(c.Calendars)
	}
	if err == nil && !memoryRe.MatchString(c.Memory) {
		err = fmt.Errorf("bad memory %q (use 3g or 2048m)", c.Memory)
	}
	if err == nil && (c.Workers < 1 || c.Workers > maxWorkers) {
		err = fmt.Errorf("bad workers %d (use 1 to %d)", c.Workers, maxWorkers)
	}
	for _, p := range c.Packages {
		err = errors.Join(err, checkPackage(p))
	}
	for _, p := range c.Projects {
		if _, repo, _ := strings.Cut(p, "/"); !repoRe.MatchString(p) || repo == "." || repo == ".." {
			err = errors.Join(err, fmt.Errorf("bad project %q (use OWNER/REPO)", p))
		}
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

// inQuiet reports whether t is in a range such as "22:00-07:00".
func inQuiet(r string, t time.Time) (bool, error) {
	if r == "" {
		return false, nil
	}
	from, to, _ := strings.Cut(r, "-")
	a, err1 := time.Parse("15:04", from)
	b, err2 := time.Parse("15:04", to)
	if err1 != nil || err2 != nil {
		return false, fmt.Errorf("bad quiet hours %q (use 22:00-07:00)", r)
	}
	mins := func(t time.Time) int { return t.Hour()*60 + t.Minute() }
	n, x, y := mins(t), mins(a), mins(b)
	if x <= y {
		return n >= x && n < y, nil
	}
	return n >= x || n < y, nil
}

func managersDir() string {
	c, err := loadConfig()
	check(err) // another folder would look as if there were no managers
	if c.ManagersDir != "" {
		return expand(c.ManagersDir)
	}
	return xdg("XDG_DATA_HOME", ".local/share", "ccs-managers")
}

type manager string

func (m manager) path(p ...string) string {
	return filepath.Join(append([]string{managersDir(), string(m)}, p...)...)
}
func (m manager) config() (*managerConfig, error) {
	return loadManagerConfig(m.path("config", "manager.toml"))
}
func (m manager) container() string { return "ccs-" + string(m) }
func (m manager) gate() string      { return m.container() + "-gate" }
func (m manager) prefix() string    { return "ccs.m." + string(m) + "." }

func managers() (out []manager) {
	files, _ := filepath.Glob(filepath.Join(managersDir(), "*", "config", "manager.toml"))
	for _, f := range files {
		if n := filepath.Base(filepath.Dir(filepath.Dir(f))); managerRe.MatchString(n) {
			out = append(out, manager(n))
		}
	}
	return
}

// managerFolders also has removed ones, because they still hold a login.
func managerFolders() (out []string) {
	files, _ := filepath.Glob(filepath.Join(managersDir(), "*", "config", "manager.toml*"))
	for _, f := range files {
		out = append(out, filepath.Dir(filepath.Dir(f)))
	}
	return
}

func (m manager) secrets() (out []secret, err error) {
	all, err := podmanSecrets()
	for _, id := range all {
		if env, ok := strings.CutPrefix(id, m.prefix()); ok && envRe.MatchString(env) {
			out = append(out, secret{env: env, id: id})
		}
	}
	return
}

// createFiles makes a manager's folder. It never overwrites a file.
func (m manager) createFiles(projects []string, telegram bool, workers int) error {
	if err := m.createDirs(); err != nil {
		return err
	}
	quoted := []string{}
	for _, p := range projects {
		quoted = append(quoted, fmt.Sprintf("%q", p))
	}
	vars := strings.NewReplacer("@NAME@", string(m), "@PROJECTS@", strings.Join(quoted, ", "), "@TELEGRAM@", fmt.Sprint(telegram),
		"@WORKERS@", fmt.Sprint(workers), "@MEMORY@", memoryFor(workers))
	for from, to := range map[string]string{
		"manager.toml": "config/manager.toml", "schedule.toml": "work/schedule.toml",
		"tasks.md": "work/tasks.md", "activities.md": "work/activities.md", "notes.md": "work/notes.md",
		"settings.json": "claude/settings.json", "gitconfig": "claude/gitconfig", "CLAUDE.md": "claude/CLAUDE.md",
		"agents/manager.md": "claude/agents/manager.md", "agents/worker.md": "claude/agents/worker.md",
		"agents/reviewer.md": "claude/agents/reviewer.md",
	} {
		b, err := templates.ReadFile("templates/" + from)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(m.path(to), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		_, err = vars.WriteString(f, string(b))
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	if err := prepareState(m.path("claude")); err != nil {
		return err
	}
	_, err := m.config()
	return err
}

func (m manager) create(args []string) error {
	var projects []string
	telegram := true
	workers := 0
	for len(args) > 0 {
		name, val, hasVal := strings.Cut(args[0], "=")
		switch {
		case args[0] == "--no-telegram":
			telegram = false
		case name == "--project" && (hasVal || len(args) > 1):
			if !hasVal {
				args = args[1:]
				val = args[0]
			}
			if !repoRe.MatchString(val) {
				return fmt.Errorf("bad project %q (use OWNER/REPO)", val)
			}
			projects = append(projects, val)
		case name == "--workers" && (hasVal || len(args) > 1):
			if !hasVal {
				args = args[1:]
				val = args[0]
			}
			n, err := strconv.Atoi(val)
			if err != nil || n < 1 || n > maxWorkers {
				return fmt.Errorf("bad --workers %q (use 1 to %d)", val, maxWorkers)
			}
			workers = n
		default:
			return fmt.Errorf("unknown option %s", args[0])
		}
		args = args[1:]
	}
	if _, err := os.Stat(m.path("config", "manager.toml")); err == nil {
		return fmt.Errorf("%s already exists", contract(m.path()))
	}
	// Keep a folder that isn't from a manager: a project in it could be a trap.
	if _, err := os.Lstat(m.path()); err == nil {
		if _, err := os.Stat(m.path("config", "manager.toml.removed")); err != nil {
			return fmt.Errorf("%s exists and isn't a manager's folder; use another name", contract(m.path()))
		}
	}
	total, cpus := machine()
	why := "as you asked"
	if workers == 0 {
		workers = suggestWorkers(total, promised(), cpus)
		why = fmt.Sprintf("because this machine has %.1f GB and %d CPUs", total, cpus)
	}
	if err := m.createFiles(projects, telegram, workers); err != nil {
		return err
	}
	fmt.Printf("created %s\n%d at a time (workers and jobs) in %s of memory, %s; change both in config/manager.toml\n", contract(m.path()), workers, memoryFor(workers), why)
	fmt.Printf("Next:\n  ccs manager secret %[1]s set GH_TOKEN\n  ccs manager setup %[1]s\n  ccs manager start %[1]s\n", m)
	return nil
}

func ensureManagerImage() error {
	if exec.Command("podman", "image", "exists", managerImage).Run() == nil {
		return nil
	}
	fmt.Fprintln(os.Stderr, "ccs: first manager, building the image (several minutes)")
	c, err := loadConfig()
	if err != nil {
		return err
	}
	return buildImage(c, false)
}

const installTelegram = `set -e
claude plugin list --json 2>/dev/null | grep -q '` + telegramPlugin + `' && exit 0
claude plugin marketplace add anthropics/claude-plugins-official
claude plugin install --scope user ` + telegramPlugin + `
# Later the plugin folder is read-only, so its packages must be there already.
find ~/.claude/plugins/cache -path '*telegram*' -name package.json -not -path '*/node_modules/*' -execdir bun install --no-summary \;`

func (m manager) setup() error {
	c, err := m.config()
	if err != nil {
		return err
	}
	if !stopped(m.container()) {
		return fmt.Errorf("stop it first: ccs manager stop %s", m)
	}
	if err := ensureManagerImage(); err != nil {
		return err
	}
	if c.Telegram {
		if err := m.pairTelegram(); err != nil {
			return err
		}
	}
	if _, err := m.writeUnits(); err != nil {
		return err
	}
	if err := systemctl("restart", m.gate()); err != nil {
		return err
	}
	secrets, err := m.secrets()
	if err != nil {
		return err
	}
	img, err := m.image(c)
	if err != nil {
		return err
	}
	run := func(tty bool, command ...string) error {
		args := []string{"run", "--rm", "-i", "--name", m.container() + "-setup"}
		if tty {
			args = append(args, "-t", "-e", "TERM", "-e", "COLORTERM")
		}
		args = append(args, flags(m.options(c, secrets, true))...)
		return podman(append(append(args, img), command...)...).Run()
	}
	if c.Telegram {
		if err := run(false, "bash", "-c", installTelegram); err != nil {
			return fmt.Errorf("installing the Telegram plugin: %w", err)
		}
	}
	fmt.Println("\nLog in, trust the folder and answer any question Claude asks. Then type /exit.")
	err = run(true, "setup")
	// Whatever happened in there, don't leave links for the next start.
	return errors.Join(err, prepareState(m.path("claude")))
}

func (m manager) start(verb string) error {
	c, err := m.config()
	if err != nil {
		return err
	}
	if _, err := os.Stat(m.path("claude", ".credentials.json")); err != nil {
		return fmt.Errorf("not logged in; run: ccs manager setup %s", m)
	}
	if _, err := os.Stat(m.path("config", "telegram.json")); c.Telegram && err != nil {
		return fmt.Errorf("Telegram isn't paired; run: ccs manager setup %s", m)
	}
	if total, _ := machine(); total > 0 && gigabytes(c.Memory) > total {
		fmt.Fprintf(os.Stderr, "ccs: memory is %s but this machine has %.1f GB; lower workers and memory in %s\n", c.Memory, total, contract(m.path("config", "manager.toml")))
	}
	secrets, err := m.secrets()
	if err != nil {
		return err
	}
	for _, cal := range c.Calendars {
		if !slices.ContainsFunc(secrets, func(s secret) bool { return s.env == cal.secret() }) {
			fmt.Fprintf(os.Stderr, "ccs: calendar %s has no password; run: ccs manager secret %s set %s\n", cal.Name, m, cal.secret())
		}
	}
	if err := ensureManagerImage(); err != nil {
		return err
	}
	if _, err := m.writeUnits(); err != nil {
		return err
	}
	if err := installUpdateTimer(); err != nil {
		return err
	}
	if out, err := exec.Command("loginctl", "enable-linger").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "ccs: it won't start at boot until you run `sudo loginctl enable-linger $USER`: %s\n", strings.TrimSpace(string(out)))
	}
	if err := systemctl(verb, m.gate(), m.container()); err != nil {
		return err
	}
	return refreshDashboard(false)
}

func (m manager) remove() error {
	if _, err := os.Stat(m.path("config", "manager.toml")); err != nil {
		return fmt.Errorf("no manager %s", m)
	}
	for _, u := range []string{m.container(), m.gate()} {
		if !stopped(u) {
			if err := systemctl("stop", u); err != nil {
				return err
			}
		}
		if err := os.Remove(quadletFile(u)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	secrets, err := m.secrets()
	if err != nil {
		return err
	}
	for _, s := range secrets {
		exec.Command("podman", "secret", "rm", s.id).Run()
	}
	pruneManagerImages()
	exec.Command("podman", "volume", "rm", m.container()+"-mise", m.container()+"-cache").Run()
	if err := os.Rename(m.path("config", "manager.toml"), m.path("config", "manager.toml.removed")); err != nil {
		return err
	}
	if len(managers()) == 0 {
		exec.Command("systemctl", "--user", "disable", "--now", "ccs-update.timer").Run()
	}
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	fmt.Printf("removed; its files, including the Claude login, are still in %s\n", contract(m.path()))
	return refreshDashboard(false)
}

func (m manager) secretCmd(args []string) error {
	if len(args) == 1 && args[0] == "list" {
		list, err := m.secrets()
		printSecrets(list)
		return err
	}
	if len(args) != 2 || args[0] != "set" && args[0] != "rm" {
		return fmt.Errorf("usage: ccs manager secret %s set|rm NAME, or list", m)
	}
	if !envRe.MatchString(args[1]) {
		return fmt.Errorf("bad name %q: use an environment variable name, and enter the value when asked", args[1])
	}
	id := m.prefix() + args[1]
	if args[0] == "set" {
		if err := setSecret(id, args[1]); err != nil {
			return err
		}
	} else if err := podman("secret", "rm", id).Run(); err != nil {
		return err
	}
	if !stopped(m.container()) {
		fmt.Printf("applies after: ccs manager restart %s\n", m)
	}
	return nil
}

// allowCmd edits the list in manager.toml, which the gate reads within seconds.
func (m manager) allowCmd(args []string) error {
	pos, on := options(args, "--remove")
	if len(pos) == 0 {
		return fmt.Errorf("usage: ccs manager allow %s [--remove] DOMAIN...", m)
	}
	file := real(m.path("config", "manager.toml"))
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	text := string(b)
	for _, v := range pos {
		d, err := cleanDomain(v)
		if err != nil {
			return err
		}
		c, err := parseManagerConfig(text)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		if !toggle(&c.Allow, d, on["--remove"]) {
			if on["--remove"] {
				return fmt.Errorf("%s is not set here", d)
			}
			continue
		}
		// c is now what the file must mean. Edit the text, then prove it.
		text = editList(text, nil, "allow", d, on["--remove"])
		if got, err := parseManagerConfig(text); err != nil || fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", c) {
			return fmt.Errorf("can't safely edit %s for you; please change %q there by hand", file, d)
		}
	}
	if err := replaceFile(file, text, 0o600); err != nil {
		return err
	}
	c, err := parseManagerConfig(text)
	if err == nil {
		fmt.Printf("%s may now reach, besides the usual sites: %s\n", m, cmp.Or(strings.Join(c.Allow, ", "), "nothing"))
	}
	return err
}

// shellQuote is for a login shell that may be bash or fish: they differ in what
// a backslash between quotes means, so it goes outside.
func shellQuote(s string) string {
	return "'" + strings.NewReplacer("'", `'\''`, `\`, `'\\'`).Replace(s) + "'"
}

// onHost runs `ccs manager` there, and ends ccs with its exit code.
func onHost(host string, args []string) error {
	line := "~/.local/bin/ccs manager"
	for _, a := range args {
		line += " " + shellQuote(a)
	}
	ssh := []string{"-T"}
	if isTTY(os.Stdin) && isTTY(os.Stdout) {
		ssh[0] = "-t"
	}
	c := exec.Command("ssh", append(ssh, "--", host, line)...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	err := c.Run()
	if e := (*exec.ExitError)(nil); errors.As(err, &e) {
		os.Exit(e.ExitCode()) // it has said why
	}
	return err
}

// exec runs a command in the running manager, and ends ccs with its exit code.
func (m manager) exec(command ...string) error {
	if unitState(m.container()) != "active" {
		return fmt.Errorf("%s isn't running; run: ccs manager start %s", m, m)
	}
	args := []string{"exec", "-i"}
	if isTTY(os.Stdin) && isTTY(os.Stdout) {
		args = append(args, "-t", "-e", "TERM", "-e", "COLORTERM")
	}
	// The image doesn't know every terminal, such as kitty.
	args = append(args, m.container(), "sh", "-c", `infocmp "$TERM" >/dev/null 2>&1 || export TERM=xterm-256color; exec "$@"`, "sh")
	err := podman(append(args, command...)...).Run()
	if e := (*exec.ExitError)(nil); errors.As(err, &e) {
		os.Exit(e.ExitCode()) // it has said why
	}
	return err
}

func listManagers() {
	for _, m := range managers() {
		projects := ""
		if c, err := m.config(); err != nil {
			projects = "BAD: " + err.Error()
		} else {
			projects = strings.Join(c.Projects, " ")
		}
		fmt.Printf("%-16s %-10s %s\n", m, unitState(m.container()), projects)
	}
}

func managerCmd(args []string) error {
	if len(args) == 0 || slices.Contains([]string{"help", "-h", "--help"}, args[0]) {
		fmt.Print(managerUsage)
		return nil
	}
	if host, ok := strings.CutPrefix(args[0], "--host="); ok {
		args = append([]string{"--host", host}, args[1:]...)
	}
	if args[0] == "--host" {
		if len(args) < 3 {
			return errors.New("usage: ccs manager --host HOST COMMAND...")
		}
		return onHost(args[1], args[2:])
	}
	switch args[0] {
	case "list":
		listManagers()
		return nil
	case "dashboard":
		return dashboardCmd(args[1:])
	}
	if len(args) < 2 {
		return errors.New("no manager name given; see `ccs manager help`")
	}
	m, rest := manager(args[1]), args[2:]
	if !managerRe.MatchString(string(m)) || strings.HasSuffix(string(m), "-gate") || strings.HasSuffix(string(m), "-setup") || m == "dashboard" || m == "update" {
		return fmt.Errorf("bad manager name %q (use lowercase letters, digits and -)", m)
	}
	if args[0] == "create" {
		return m.create(rest)
	}
	if _, err := os.Stat(m.path("config", "manager.toml")); err != nil {
		return fmt.Errorf("no manager %s; `ccs manager list` shows them", m)
	}
	switch args[0] {
	case "secret":
		return m.secretCmd(rest)
	case "allow":
		return m.allowCmd(rest)
	case "shell":
		if len(rest) == 0 {
			rest = []string{"bash"}
		}
		return m.exec(rest...)
	case "logs":
		c := exec.Command("journalctl", append([]string{"--user", "-u", m.container(), "-u", m.gate()}, rest...)...)
		c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
		return c.Run()
	}
	if len(rest) > 0 {
		return fmt.Errorf("unexpected %q", rest[0])
	}
	switch args[0] {
	case "setup":
		return m.setup()
	case "start", "restart":
		return m.start(args[0])
	case "stop":
		return systemctl("stop", m.container(), m.gate())
	case "attach":
		return m.exec("tmux", "attach", "-t", tmuxSession)
	case "status":
		c := exec.Command("systemctl", "--user", "status", "--no-pager", "-n", "5", m.container(), m.gate())
		c.Stdout, c.Stderr = os.Stdout, os.Stderr
		err := c.Run()
		if e := (*exec.ExitError)(nil); errors.As(err, &e) {
			return nil // systemd also uses the exit code to say "stopped"
		}
		return err
	case "remove":
		return m.remove()
	}
	return fmt.Errorf("unknown command %q; see `ccs manager help`", args[0])
}
