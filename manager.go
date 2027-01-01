package main

import (
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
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

	// Mount points in the containers.
	configMount   = "/manager"  // read-only
	workMount     = "/work"     // read-only in the gate
	outboxMount   = "/outbox"   // messages for the gate to send
	requestsMount = "/requests" // from the dashboard
	gateMount     = "/gate"     // only in the gate
	scheduleMount = "/schedule" // the schedule the gate accepted, read-only
	telegramMount = "/telegram" // the plugin's state, a tmpfs
)

const managerUsage = `Usage:
  ccs manager create NAME [--project OWNER/REPO]... [--no-telegram]
  ccs manager secret NAME set|rm|list [VARIABLE]   GH_TOKEN, SLACK_WEBHOOK_URL, ...
  ccs manager setup NAME      pair Telegram, log in, change settings and plugins
  ccs manager start|restart NAME
  ccs manager stop NAME       until the next start or boot
  ccs manager attach NAME     its screen; Ctrl-b d leaves it running
  ccs manager logs NAME [journalctl options]
  ccs manager list
  ccs manager remove NAME     keeps its folder
  ccs manager dashboard [stop]

Each manager's folder is ~/managers/NAME.
`

//go:embed templates
var templates embed.FS

var (
	managerRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)
	repoRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$`)
	memoryRe  = regexp.MustCompile(`^[1-9][0-9]*[mg]$`)
)

type managerConfig struct {
	Projects      []string `toml:"projects"`
	Allow         []string `toml:"allow"`
	Quiet         string   `toml:"quiet"`
	Memory        string   `toml:"memory"`
	Telegram      bool     `toml:"telegram"`
	RemoteControl bool     `toml:"remote_control"`
}

func loadManagerConfig(file string) (*managerConfig, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	c := &managerConfig{Memory: "3g"}
	md, err := toml.Decode(string(b), c)
	if err == nil && len(md.Undecoded()) > 0 {
		err = fmt.Errorf("unknown setting %s", md.Undecoded()[0])
	}
	if err == nil {
		_, err = parseRules(c.Allow)
	}
	if err == nil {
		_, err = inQuiet(c.Quiet, time.Now())
	}
	if err == nil && !memoryRe.MatchString(c.Memory) {
		err = fmt.Errorf("bad memory %q (use 3g or 2048m)", c.Memory)
	}
	for _, p := range c.Projects {
		if _, repo, _ := strings.Cut(p, "/"); !repoRe.MatchString(p) || repo == "." || repo == ".." {
			err = errors.Join(err, fmt.Errorf("bad project %q (use OWNER/REPO)", p))
		}
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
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

func managersDir() string { return filepath.Join(home(), "managers") }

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

func (m manager) secrets() (out []secret, err error) {
	all, err := podmanSecrets()
	for _, id := range all {
		if env, ok := strings.CutPrefix(id, m.prefix()); ok && envRe.MatchString(env) {
			out = append(out, secret{env: env, id: id})
		}
	}
	return
}

// Only the gate sends notifications, so Claude never sees the Slack URL.
func gateOnly(env string) bool { return env == "SLACK_WEBHOOK_URL" }

// option is one container setting, as a quadlet line and as podman flags.
type option struct {
	quadlet string
	flags   []string
}

func volume(from, to string) option {
	return option{"Volume=" + from + ":" + to, []string{"-v", from + ":" + to}}
}

func envSecret(s secret) option {
	v := s.id + ",type=env,target=" + s.env
	return option{"Secret=" + v, []string{"--secret", v}}
}

// commonOptions are the same limits `ccs` sets on its own containers.
func commonOptions(memory string) []option {
	return []option{
		{"UserNS=keep-id:uid=1000,gid=1000", []string{"--userns", "keep-id:uid=1000,gid=1000"}},
		{"User=1000", []string{"--user", "1000:1000"}},
		{"Group=1000", nil},
		{"DropCapability=all", []string{"--cap-drop", "ALL"}},
		{"NoNewPrivileges=true", []string{"--security-opt", "no-new-privileges"}},
		{"SecurityLabelDisable=true", []string{"--security-opt", "label=disable"}},
		{"PidsLimit=4096", []string{"--pids-limit", "4096"}},
		{"Timezone=local", []string{"--tz", "local"}},
		// A proxy set on the host would replace the one in the image.
		{"PodmanArgs=--http-proxy=false", []string{"--http-proxy=false"}},
		{"PodmanArgs=--memory=" + memory, []string{"--memory", memory}},
	}
}

// options describes the manager's own container. In setup the login, settings
// and plugins are writable; otherwise Claude can't change what it runs.
func (m manager) options(c *managerConfig, secrets []secret, setup bool) []option {
	claude := chome + "/.claude"
	o := append(commonOptions(c.Memory),
		option{"Network=none", []string{"--network", "none"}},
		option{"Environment=CCS_MANAGER=" + string(m), []string{"-e", "CCS_MANAGER=" + string(m)}},
		option{"WorkingDir=" + workMount, []string{"-w", workMount}},
		volume(m.path("sock"), runDir+":ro"),
		volume(m.path("config"), configMount+":ro"),
		volume(m.path("work"), workMount),
		volume(m.path("outbox"), outboxMount),
		volume(m.path("requests"), requestsMount),
		volume(m.path("gate", "accepted"), scheduleMount+":ro"),
		volume(m.path("claude"), claude),
		volume(m.container()+"-mise", chome+"/.local/share/mise"),
		volume(m.container()+"-cache", chome+"/.cache"))
	tmpfs := func(at string) {
		v := at + ":rw,nosuid,nodev,mode=1777"
		o = append(o, option{"Tmpfs=" + v, []string{"--tmpfs", v}})
	}
	if c.Telegram {
		tmpfs(telegramMount)
		o = append(o,
			volume(m.path("config", "telegram.json"), telegramMount+"/access.json:ro"),
			option{"Environment=TELEGRAM_STATE_DIR=" + telegramMount, []string{"-e", "TELEGRAM_STATE_DIR=" + telegramMount}},
			// Static: who may write to the bot is read once and never changed.
			option{"Environment=TELEGRAM_ACCESS_MODE=static", []string{"-e", "TELEGRAM_ACCESS_MODE=static"}})
	}
	if !setup {
		for _, f := range sharedPaths() {
			o = append(o, volume(m.path("claude", f), claude+"/"+f+":ro"))
		}
		tmpfs(claude + "/" + pluginData)
	}
	for _, s := range secrets {
		if !gateOnly(s.env) {
			o = append(o, envSecret(s))
		}
	}
	return o
}

func (m manager) gateOptions(secrets []secret) []option {
	o := append(commonOptions("256m"),
		volume(m.path("sock"), runDir),
		volume(m.path("config"), configMount+":ro"),
		volume(m.path("work"), workMount+":ro"),
		volume(m.path("outbox"), outboxMount),
		volume(m.path("gate"), gateMount))
	for _, s := range secrets {
		if gateOnly(s.env) || s.env == "TELEGRAM_BOT_TOKEN" {
			o = append(o, envSecret(s))
		}
	}
	return o
}

// quadlet writes a systemd unit for Podman. "%" is special to systemd.
func quadlet(name, description, unit, command string, opts []option) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Written by ccs at every start; changes are lost.\n[Unit]\nDescription=%s\nStartLimitIntervalSec=0\n%s\n", description, unit)
	fmt.Fprintf(&b, "[Container]\nImage=%s\nContainerName=%s\nHostName=%s\nExec=%s\n", managerImage, name, name, command)
	for _, o := range opts {
		b.WriteString(strings.ReplaceAll(o.quadlet, "%", "%%") + "\n")
	}
	b.WriteString("\n[Service]\nRestart=always\nRestartSec=10\nTimeoutStartSec=300\n\n[Install]\nWantedBy=default.target\n")
	return b.String()
}

func unitDir(kind string) string {
	d := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(d) {
		d = filepath.Join(home(), ".config")
	}
	return filepath.Join(d, kind)
}

func quadletFile(name string) string {
	return filepath.Join(unitDir("containers/systemd"), name+".container")
}

func writeUnit(file, text string) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	return os.WriteFile(file, []byte(text), 0o644)
}

func systemctl(args ...string) error {
	c := exec.Command("systemctl", append([]string{"--user"}, args...)...)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("systemctl --user %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

// unitState is "active", "inactive", "failed", or "activating", which includes
// the wait before a crashed unit starts again.
func unitState(unit string) string {
	out, _ := exec.Command("systemctl", "--user", "show", "-p", "ActiveState", "--value", unit+".service").Output()
	return strings.TrimSpace(string(out))
}

// stopped is false if systemd can't say.
func stopped(unit string) bool {
	s := unitState(unit)
	return s == "inactive" || s == "failed"
}

// writeUnits also checks everything the units mount, so a link that setup left
// behind can't expose another host folder at the next boot.
func (m manager) writeUnits() error {
	c, err := m.config()
	if err != nil {
		return err
	}
	if err := errors.Join(m.createDirs(), prepareState(m.path("claude"))); err != nil {
		return err
	}
	secrets, err := m.secrets()
	if err != nil {
		return err
	}
	if err := writeUnit(quadletFile(m.gate()), quadlet(m.gate(), "ccs gate for "+string(m), "", "gate", m.gateOptions(secrets))); err != nil {
		return err
	}
	after := fmt.Sprintf("Wants=%[1]s.service\nAfter=%[1]s.service\n", m.gate())
	if err := writeUnit(quadletFile(m.container()), quadlet(m.container(), "ccs manager "+string(m), after, "manager", m.options(c, secrets, false))); err != nil {
		return err
	}
	return systemctl("daemon-reload")
}

func (m manager) createDirs() (err error) {
	for _, d := range []string{"config", "work", "outbox", "requests", "sock", "gate/queue", "gate/accepted", "claude/agents"} {
		err = errors.Join(err, os.MkdirAll(m.path(d), 0o700))
	}
	return err
}

// createFiles makes a manager's folder. It never overwrites a file.
func (m manager) createFiles(projects []string, telegram bool) error {
	if err := m.createDirs(); err != nil {
		return err
	}
	quoted := []string{}
	for _, p := range projects {
		quoted = append(quoted, fmt.Sprintf("%q", p))
	}
	vars := strings.NewReplacer("@NAME@", string(m), "@PROJECTS@", strings.Join(quoted, ", "), "@TELEGRAM@", fmt.Sprint(telegram))
	for from, to := range map[string]string{
		"manager.toml": "config/manager.toml", "schedule.toml": "work/schedule.toml",
		"tasks.md": "work/tasks.md", "activities.md": "work/activities.md", "notes.md": "work/notes.md",
		"settings.json": "claude/settings.json", "CLAUDE.md": "claude/CLAUDE.md",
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
		default:
			return fmt.Errorf("unknown option %s", args[0])
		}
		args = args[1:]
	}
	if _, err := os.Stat(m.path("config", "manager.toml")); err == nil {
		return fmt.Errorf("%s already exists", contract(m.path()))
	}
	if err := m.createFiles(projects, telegram); err != nil {
		return err
	}
	fmt.Printf("created %s\nNext:\n  ccs manager secret %[2]s set GH_TOKEN\n  ccs manager setup %[2]s\n  ccs manager start %[2]s\n", contract(m.path()), m)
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
	if err := m.writeUnits(); err != nil {
		return err
	}
	if err := systemctl("restart", m.gate()); err != nil {
		return err
	}
	secrets, err := m.secrets()
	if err != nil {
		return err
	}
	run := func(tty bool, command ...string) error {
		args := []string{"run", "--rm", "-i", "--name", m.container() + "-setup"}
		if tty {
			args = append(args, "-t", "-e", "TERM", "-e", "COLORTERM")
		}
		for _, o := range m.options(c, secrets, true) {
			args = append(args, o.flags...)
		}
		return podman(append(append(args, managerImage), command...)...).Run()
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

// pairTelegram finds out who may use the bot: whoever sends it a code that is
// shown only on this terminal.
func (m manager) pairTelegram() error {
	file := m.path("config", "telegram.json")
	if _, err := os.Stat(file); err == nil {
		return nil
	}
	fmt.Println("In Telegram, send /newbot to @BotFather. It gives you a token.")
	token, err := readSecret("TELEGRAM_BOT_TOKEN")
	if err != nil {
		return err
	}
	var me struct{ Username string }
	if err := telegramCall(string(token), "getMe", nil, &me); err != nil {
		return err
	}
	n, err := rand.Int(rand.Reader, big.NewInt(900000))
	if err != nil {
		return err
	}
	code := fmt.Sprint(100000 + n.Int64())
	fmt.Printf("Now send %s to @%s in Telegram (waiting up to 10 minutes)\n", code, me.Username)
	id, err := waitForCode(string(token), code, time.Now().Add(10*time.Minute))
	if err != nil {
		return err
	}
	if err := saveSecret(m.prefix()+"TELEGRAM_BOT_TOKEN", token); err != nil {
		return err
	}
	b, err := json.MarshalIndent(map[string]any{"dmPolicy": "allowlist", "allowFrom": []string{fmt.Sprint(id)}}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(file, b, 0o600); err != nil {
		return err
	}
	fmt.Println("paired")
	_, err = sendTelegram(string(token), fmt.Sprint(id), "Paired with the ccs manager "+string(m)+".")
	return err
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
	if err := ensureManagerImage(); err != nil {
		return err
	}
	if err := m.writeUnits(); err != nil {
		return err
	}
	if err := enableUpdates(); err != nil {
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

// enableUpdates rebuilds the image every week, as `ccs update` does.
func enableUpdates() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir := unitDir("systemd/user")
	if err := writeUnit(filepath.Join(dir, "ccs-update.service"),
		fmt.Sprintf("[Unit]\nDescription=Update ccs and its managers\n\n[Service]\nType=oneshot\nExecStart=%q _weekly\n", strings.ReplaceAll(exe, "%", "%%"))); err != nil {
		return err
	}
	if err := writeUnit(filepath.Join(dir, "ccs-update.timer"),
		"[Unit]\nDescription=Update ccs every week\n\n[Timer]\nOnCalendar=Sun 04:00\nPersistent=true\n\n[Install]\nWantedBy=timers.target\n"); err != nil {
		return err
	}
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	return systemctl("enable", "-q", "--now", "ccs-update.timer")
}

// weekly updates, and tells every manager's owner if that failed.
func weekly() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	c := exec.Command(exe, "update")
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if err = c.Run(); err != nil {
		for _, m := range managers() {
			// In the gate's own queue: the outbox is writable by Claude.
			queueMessage(m.path("gate", "queue"), "The weekly ccs update failed, so the old version keeps running. See: journalctl --user -u ccs-update")
		}
	}
	return err
}

// buildManagerImage adds what only managers need to the shared image. Running
// managers restart on the new one; if the build fails they keep the old one.
func buildManagerImage() error {
	list := managers()
	if len(list) == 0 {
		return nil
	}
	bun, err := latestBun()
	if err != nil {
		return err
	}
	id := func() string {
		out, _ := exec.Command("podman", "image", "inspect", "-f", "{{.Id}}", managerImage).Output()
		return strings.TrimSpace(string(out))
	}
	old := id()
	c := podman("build", "-t", managerImage, "-f", filepath.Join(srcDir, "Containerfile.manager"), "--build-arg", "BUN_VERSION="+bun, srcDir)
	c.Stdout = os.Stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("manager image build failed: %w", err)
	}
	if old == "" || old == id() {
		return nil
	}
	units := []string{"ccs-dashboard"}
	for _, m := range list {
		units = append(units, m.gate(), m.container())
	}
	for _, u := range units {
		if !stopped(u) {
			err = errors.Join(err, systemctl("restart", u))
		}
	}
	exec.Command("podman", "rmi", old).Run() // fails harmlessly while in use
	return err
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

// refreshDashboard rewrites the dashboard's unit, because it mounts each
// manager separately. With create false it only updates an existing one.
func refreshDashboard(create bool) error {
	file := quadletFile("ccs-dashboard")
	old, err := os.ReadFile(file)
	if err != nil && !create {
		return nil
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	opts := append(commonOptions("256m"),
		option{quadlet: fmt.Sprintf("PublishPort=127.0.0.1:%d:%d", dashboardPort, dashboardPort)},
		option{quadlet: "Environment=CCS_DASHBOARD_HOSTS=" + strings.Join(cfg.DashboardHosts, ",")})
	for _, m := range managers() {
		at := "/managers/" + string(m)
		opts = append(opts, volume(m.path("work"), at+"/work:ro"), volume(m.path("requests"), at+"/requests"), volume(m.path("gate", "accepted"), at+"/schedule:ro"))
	}
	text := quadlet("ccs-dashboard", "ccs dashboard", "", "dashboard", opts)
	if text == string(old) && !create {
		return nil
	}
	if err := writeUnit(file, text); err != nil {
		return err
	}
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	return systemctl("restart", "ccs-dashboard")
}

func dashboardCmd(args []string) error {
	switch {
	case len(args) == 0:
		if len(managers()) == 0 {
			return errors.New("no managers yet; make one first: ccs manager create NAME")
		}
		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		for _, h := range cfg.DashboardHosts {
			if !validHost(h) {
				return fmt.Errorf("bad dashboard_hosts entry %q", h)
			}
		}
		if err := ensureManagerImage(); err != nil {
			return err
		}
		if err := refreshDashboard(true); err != nil {
			return err
		}
		fmt.Printf("http://127.0.0.1:%d\nFrom another computer: ssh -L %[1]d:127.0.0.1:%[1]d THIS-HOST, then open the same address there.\n", dashboardPort)
		return nil
	case len(args) == 1 && args[0] == "stop":
		err := systemctl("stop", "ccs-dashboard")
		return errors.Join(err, os.Remove(quadletFile("ccs-dashboard")), systemctl("daemon-reload"))
	}
	return errors.New("usage: ccs manager dashboard [stop]")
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
		return podman("exec", "-it", "-e", "TERM", m.container(), "tmux", "attach", "-t", tmuxSession).Run()
	case "remove":
		return m.remove()
	}
	return fmt.Errorf("unknown command %q; see `ccs manager help`", args[0])
}
