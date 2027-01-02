package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// A manager's folders and quadlets: what is mounted where, and who may write.

// Mount points in the manager's containers.
const (
	configMount   = "/manager"
	workMount     = "/work"
	outboxMount   = "/outbox"
	requestsMount = "/requests"
	pausedMount   = "/paused"
	scheduleMount = "/schedule"
	gateMount     = "/gate"
	telegramMount = "/telegram" // the plugin's state, a tmpfs
	dashMount     = "/managers" // in the dashboard, with a folder per manager
)

// mode is what one container may do with a folder.
type mode int

const (
	hidden mode = iota
	readOnly
	writable
)

// folder is one folder of a manager. The dashboard has it in dashMount/NAME,
// under its mount point's name.
type folder struct {
	host, mount             string
	claude, gate, dashboard mode
}

// folders is the only list of them. runDir is mounted by claudeOptions, and
// claude/ has rules of its own there.
var folders = []folder{
	{"config", configMount, readOnly, readOnly, hidden},
	{"work", workMount, writable, readOnly, readOnly},
	{"outbox", outboxMount, writable, writable, hidden},          // messages for the gate to send
	{"requests", requestsMount, writable, hidden, writable},      // jobs to run now
	{"paused", pausedMount, readOnly, hidden, writable},          // jobs you paused
	{"gate/accepted", scheduleMount, readOnly, hidden, readOnly}, // what the gate lets the manager run
	{"gate", gateMount, hidden, writable, hidden},
	{"sock", runDir, hidden, writable, hidden},
}

// mounts returns the folders that one container may see.
func (m manager) mounts(under string, may func(folder) mode) (out []option) {
	for _, f := range folders {
		switch may(f) {
		case readOnly:
			out = append(out, volume(m.path(f.host), under+f.mount+":ro"))
		case writable:
			out = append(out, volume(m.path(f.host), under+f.mount))
		}
	}
	return
}

func (m manager) createDirs() (err error) {
	for _, f := range folders {
		err = errors.Join(err, os.MkdirAll(m.path(f.host), 0o700))
	}
	return errors.Join(err, os.MkdirAll(m.path("gate", "queue"), 0o700), os.MkdirAll(m.path("claude", "agents"), 0o700))
}

// secretsFor returns the secrets of one of the two containers. Only the gate
// sends notifications and reads calendars, so Claude never sees those secrets.
func (m manager) secretsFor(gate bool, all []secret) []secret {
	return slices.DeleteFunc(slices.Clone(all), func(s secret) bool {
		onlyGate := s.env == "SLACK_WEBHOOK_URL" || strings.HasPrefix(s.env, calendarSecret)
		if gate {
			return !onlyGate && s.env != "TELEGRAM_BOT_TOKEN"
		}
		return onlyGate
	})
}

// options describes the manager's own container.
func (m manager) options(c *managerConfig, secrets []secret, setup bool) []option {
	o := claudeOptions(c.Memory, m.path("claude"), m.path("sock"), m.container(), setup, m.secretsFor(false, secrets))
	o = append(o, m.mounts("", func(f folder) mode { return f.claude })...)
	o = append(o, envVar("CCS_MANAGER", string(m)), workdir(workMount))
	if c.Telegram {
		o = append(o, tmpfs(telegramMount),
			volume(m.path("config", "telegram.json"), telegramMount+"/access.json:ro"),
			envVar("TELEGRAM_STATE_DIR", telegramMount),
			// Static: who may write to the bot is read once and never changed.
			envVar("TELEGRAM_ACCESS_MODE", "static"))
	}
	return o
}

func (m manager) gateOptions(secrets []secret) []option {
	o := append(limits("256m"), m.mounts("", func(f folder) mode { return f.gate })...)
	for _, s := range m.secretsFor(true, secrets) {
		o = append(o, envSecret(s))
	}
	return o
}

// quadlet writes a systemd unit for Podman. "%" is special to systemd.
func quadlet(name, img, description, unit, command string, opts []option) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Written by ccs at every start and update; changes are lost.\n[Unit]\nDescription=%s\nStartLimitIntervalSec=0\n%s\n", description, unit)
	fmt.Fprintf(&b, "[Container]\nImage=%s\nContainerName=%s\nHostName=%s\nExec=%s\n", img, name, name, command)
	for _, o := range opts {
		b.WriteString(strings.ReplaceAll(o.quadlet, "%", "%%") + "\n")
	}
	b.WriteString("\n[Service]\nRestart=always\nRestartSec=10\nTimeoutStartSec=300\n\n[Install]\nWantedBy=default.target\n")
	return b.String()
}

func quadletFile(name string) string {
	return filepath.Join(xdg("XDG_CONFIG_HOME", ".config", "containers/systemd"), name+".container")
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
func (m manager) writeUnits() (changed bool, err error) {
	c, err := m.config()
	if err != nil {
		return false, err
	}
	if err := errors.Join(m.createDirs(), prepareState(m.path("claude"))); err != nil {
		return false, err
	}
	secrets, err := m.secrets()
	if err != nil {
		return false, err
	}
	img, err := m.image(c)
	if err != nil {
		return false, err
	}
	after := fmt.Sprintf("Wants=%[1]s.service\nAfter=%[1]s.service\n", m.gate())
	for name, text := range map[string]string{
		m.gate():      quadlet(m.gate(), managerImage, "ccs gate for "+string(m), "", "gate", m.gateOptions(secrets)),
		m.container(): quadlet(m.container(), img, "ccs manager "+string(m), after, "manager", m.options(c, secrets, false)),
	} {
		old, _ := os.ReadFile(quadletFile(name))
		if string(old) == text {
			continue
		}
		changed = true
		if err := writeUnit(quadletFile(name), text); err != nil {
			return changed, err
		}
	}
	return changed, systemctl("daemon-reload")
}

// refreshUnits brings every quadlet in line with this version of ccs, also of
// stopped managers, because they use the new image at the next boot.
func refreshUnits(newImage bool) (err error) {
	for _, m := range managers() {
		if _, e := os.Stat(quadletFile(m.container())); e != nil {
			continue // never started
		}
		changed, e := m.writeUnits()
		if e != nil {
			err = errors.Join(err, fmt.Errorf("%s was not restarted: %w", m, e))
			continue
		}
		for _, u := range []string{m.gate(), m.container()} {
			if (changed || newImage) && !stopped(u) {
				err = errors.Join(err, systemctl("restart", u))
			}
		}
	}
	if _, e := os.Stat(quadletFile("ccs-dashboard")); e == nil {
		err = errors.Join(err, refreshDashboard(newImage))
	}
	return err
}
