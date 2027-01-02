package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// The quadlets of a manager: what each container may see and do.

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

func envVar(name, value string) option {
	v := name + "=" + value
	return option{"Environment=" + v, []string{"-e", v}}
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
		envVar("CCS_MANAGER", string(m)),
		option{"WorkingDir=" + workMount, []string{"-w", workMount}},
		volume(m.path("sock"), runDir+":ro"),
		volume(m.path("config"), configMount+":ro"),
		volume(m.path("work"), workMount),
		volume(m.path("outbox"), outboxMount),
		volume(m.path("requests"), requestsMount),
		volume(m.path("paused"), pausedMount+":ro"),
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
			envVar("TELEGRAM_STATE_DIR", telegramMount),
			// Static: who may write to the bot is read once and never changed.
			envVar("TELEGRAM_ACCESS_MODE", "static"))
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
	after := fmt.Sprintf("Wants=%[1]s.service\nAfter=%[1]s.service\n", m.gate())
	for name, text := range map[string]string{
		m.gate():      quadlet(m.gate(), "ccs gate for "+string(m), "", "gate", m.gateOptions(secrets)),
		m.container(): quadlet(m.container(), "ccs manager "+string(m), after, "manager", m.options(c, secrets, false)),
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
