package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	chome  = "/home/claude"
	runDir = "/run/ccs" // sockets, read-only in the container
)

// What Claude Code loads code or instructions from, shared by every project.
// Read-only outside `ccs setup`, so one project can't plant something that
// runs in the others. settings.json is here because its hooks run commands.
var (
	sharedDirs = []string{"plugins", "skills", "commands", "agents", "rules",
		"hooks", "workflows", "output-styles", "themes"}
	// Claude Code creates a folder here before it runs a plugin's hooks, so it
	// must be writable. A tmpfs per session: shared, it would link projects.
	pluginData = "plugins/data"

	sharedFiles = map[string]string{
		"settings.json": "{\n  \"permissions\": { \"defaultMode\": \"auto\" }\n}\n",
		"CLAUDE.md":     "",
		"gitconfig":     "", // git config can define commands too
	}
)

// sharedPaths lists everything mounted read-only from the state folder.
func sharedPaths() []string {
	shared := slices.Clone(sharedDirs)
	for f := range sharedFiles {
		shared = append(shared, f)
	}
	slices.Sort(shared)
	return shared
}

type session struct {
	dir         string // project, "" for setup
	shell, skip bool
	open        bool
	allow       []string
	ports       []int
	args        []string
}

func real(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// checkDir refuses folders that would expose more than a project.
func checkDir(dir string) error {
	if strings.Contains(dir, ":") {
		return errors.New("podman can't mount a path containing ':'")
	}
	if within(real(home()), dir) || slices.Contains([]string{"/root", "/etc", "/usr", "/var", "/tmp", "/run", "/opt", "/srv", "/mnt", "/media", "/boot", "/dev", "/proc", "/sys"}, dir) {
		return fmt.Errorf("refusing to open %s; go to a project folder", dir)
	}
	exe, _ := os.Executable()
	if dir == real(managersDir()) {
		return fmt.Errorf("refusing to open %s; go to a project folder", dir)
	}
	for _, p := range append(managerFolders(), stateDir(), configDir(), filepath.Dir(exe), filepath.Join(home(), ".local/share/containers")) {
		if p = real(p); within(p, dir) || within(dir, p) {
			return fmt.Errorf("refusing to open %s: it overlaps %s, which the sandbox must not change", dir, p)
		}
	}
	return nil
}

func prepareState(state string) error {
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	// Podman follows a symlink on the host, so one left by a setup session
	// could mount any host path into the next session.
	notLink := func(p string) error {
		if st, err := os.Lstat(p); err == nil && st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink; replace it with a real file or folder", p)
		}
		return nil
	}
	if err := seedGitconfig(state); err != nil {
		return fmt.Errorf("git config: %w", err)
	}
	// pluginData has to exist: podman can't create it in a read-only mount.
	for _, d := range append(slices.Clone(sharedDirs), pluginData) {
		p := filepath.Join(state, d)
		if err := errors.Join(notLink(p), os.MkdirAll(p, 0o700)); err != nil {
			return err
		}
	}
	for f, content := range sharedFiles {
		p := filepath.Join(state, f)
		if err := notLink(p); err != nil {
			return err
		}
		if _, err := os.Stat(p); err != nil {
			if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
				return err
			}
		}
	}
	return nil
}

var nameRe = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

func (s *session) podmanArgs(img, state, sockets, memory string, secrets []secret, tty bool, env []string) []string {
	name, work := "setup", "/workspace"
	if s.dir != "" {
		name, work = nameRe.ReplaceAllString(filepath.Base(s.dir), "-"), s.dir
	}
	if memory == "" {
		memory = "8g"
	}
	a := []string{"run", "--rm", "-i",
		"--name", fmt.Sprintf("ccs-%s-%d", name, os.Getpid()), "--hostname", "ccs",
		// No network at all: the only way out is the mounted sockets.
		"--network", "none",
		"--userns", "keep-id:uid=1000,gid=1000", "--user", "1000:1000",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		// A proxy set on the host would replace the one in the image.
		"--http-proxy=false",
		// SELinux would block the sockets; a no-op where it isn't in use.
		"--security-opt", "label=disable",
		"--pids-limit", "4096", "--memory", memory, "--tz", "local",
		"-v", sockets + ":" + runDir + ":ro",
		"-v", state + ":" + chome + "/.claude",
		"-v", "ccs-mise:" + chome + "/.local/share/mise",
		"-v", "ccs-cache:" + chome + "/.cache",
		"-w", work}
	if tty {
		a = append(a, "-t")
	}
	if s.dir != "" {
		a = append(a, "-v", s.dir+":"+s.dir)
		for _, f := range sharedPaths() {
			a = append(a, "-v", filepath.Join(state, f)+":"+chome+"/.claude/"+f+":ro")
		}
		a = append(a, "--tmpfs", chome+"/.claude/"+pluginData+":rw,nosuid,nodev,mode=1777")
	}
	for _, e := range []string{"TERM", "COLORTERM", "TERM_PROGRAM", "KITTY_WINDOW_ID"} {
		a = append(a, "-e", e)
	}
	for _, e := range env {
		a = append(a, "-e", e)
	}
	for _, x := range secrets {
		a = append(a, "--secret", x.id+",type=env,target="+x.env)
	}
	a = append(a, img)
	if s.shell {
		a = append(a, "bash")
	} else {
		a = append(a, "claude")
		if s.skip {
			a = append(a, "--dangerously-skip-permissions")
		}
	}
	return append(a, s.args...)
}

// seedGitconfig creates the sandbox's git config with your name and email. It
// is only ever created: after that it belongs to you and `ccs setup`. The host
// never reads it, so nothing written there can run on the host.
func seedGitconfig(state string) error {
	file := filepath.Join(state, "gitconfig")
	if _, err := os.Lstat(file); err == nil {
		return nil
	}
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		return err
	}
	for _, k := range []string{"user.name", "user.email"} {
		out, err := exec.Command("git", "config", "--global", "--includes", "--get", k).Output()
		if err != nil {
			continue // not set
		}
		if err := exec.Command("git", "config", "--file", file, k, strings.TrimSpace(string(out))).Run(); err != nil {
			return err
		}
	}
	return nil
}

// signingEnv makes git sign with the key held by this session's agent. It goes
// in the environment because it only applies while that agent runs.
func signingEnv(key string) ([]string, error) {
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		return nil, err
	}
	f := strings.Fields(string(pub))
	if len(f) < 2 {
		return nil, fmt.Errorf("%s.pub is not a public key", key)
	}
	env := []string{"SSH_AUTH_SOCK=" + runDir + "/agent.sock", "GIT_CONFIG_COUNT=3"}
	for i, kv := range [][2]string{{"gpg.format", "ssh"}, {"commit.gpgsign", "true"},
		{"user.signingkey", "key::" + f[0] + " " + f[1]}} {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	return env, nil
}

// startAgent runs an ssh-agent holding only the signing key. The container
// gets its socket, never the key file.
func startAgent(dir, key string) (stop func(), err error) {
	sock := filepath.Join(dir, "agent.sock")
	c := exec.Command("ssh-agent", "-D", "-a", sock)
	if err := c.Start(); err != nil {
		return nil, err
	}
	stop = func() { c.Process.Kill(); c.Wait() }
	for i := 0; ; i++ {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		if i == 100 {
			stop()
			return nil, errors.New("ssh-agent did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	add := exec.Command("ssh-add", "-q", key)
	add.Env = append(os.Environ(), "SSH_AUTH_SOCK="+sock)
	add.Stdin, add.Stdout, add.Stderr = os.Stdin, os.Stderr, os.Stderr
	if err := add.Run(); err != nil {
		stop()
		return nil, fmt.Errorf("signing key %s: %w", key, err)
	}
	return stop, nil
}

func onSignal(fn func(os.Signal)) (stop func()) {
	ch := make(chan os.Signal, 4)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		for s := range ch {
			fn(s)
		}
	}()
	return func() { signal.Stop(ch) }
}

func (s *session) run() (code int, err error) {
	cfg, err := loadConfig()
	if err != nil {
		return 1, err
	}
	if s.dir != "" {
		if err := checkDir(s.dir); err != nil {
			return 1, err
		}
	}
	// Report a bad hand-edited entry now rather than ignoring it silently.
	reach := cfg.access(s.dir, s.allow, s.ports)
	if err := reach.err(); err != nil {
		return 1, err
	}

	base, version := imageInfo()
	if version == "" {
		fmt.Fprintln(os.Stderr, "ccs: first run, building the image (several minutes)")
		if err := buildImage(cfg, false); err != nil {
			return 1, err
		}
		base, _ = imageInfo()
	} else {
		noticeUpdate(version)
	}
	img, err := projectImage(base, cfg.packagesFor(s.dir))
	if err != nil {
		return 1, err
	}
	state := stateDir()
	if err := prepareState(state); err != nil {
		return 1, err
	}
	state = real(state)
	all, err := podmanSecrets()
	if err != nil {
		return 1, err
	}
	secrets := secretsFor(s.dir, all)

	sockets, err := os.MkdirTemp(os.Getenv("XDG_RUNTIME_DIR"), "ccs-")
	if err != nil {
		return 1, err
	}
	defer os.RemoveAll(sockets)
	var env []string
	if cfg.SigningKey != "" {
		key := expand(cfg.SigningKey)
		if env, err = signingEnv(key); err != nil {
			return 1, err
		}
		stop, err := startAgent(sockets, key)
		if err != nil {
			return 1, err
		}
		defer stop()
	}
	live := &liveRules{dir: s.dir, allow: s.allow, good: reach.rules}
	p := &proxy{open: s.open, rules: live.get}
	if err := serve(sockets, p, reach.hostPorts); err != nil {
		return 1, err
	}

	if s.dir != "" && !s.shell && !loggedIn(state, secrets) {
		fmt.Fprintln(os.Stderr, "ccs: not logged in yet; `ccs setup` is the best place for that and for settings")
	}
	cmd := podman(s.podmanArgs(img, state, sockets, cfg.Memory, secrets,
		isTTY(os.Stdin) && isTTY(os.Stdout), env)...)
	if err := cmd.Start(); err != nil {
		return 1, err
	}
	// Ctrl-C reaches podman through the terminal; stay alive to clean up.
	stop := onSignal(func(sig os.Signal) {
		if sig != syscall.SIGINT {
			cmd.Process.Signal(sig)
		}
	})
	defer stop()
	err = cmd.Wait()
	p.report(s.dir == "")
	live.report()
	if e := (*exec.ExitError)(nil); errors.As(err, &e) {
		if c := e.ExitCode(); c >= 0 {
			return c, nil
		}
		return 1, nil
	}
	return 0, err
}

func loggedIn(state string, secrets []secret) bool {
	_, err := os.Stat(filepath.Join(state, ".credentials.json"))
	return err == nil || slices.ContainsFunc(secrets, func(s secret) bool {
		return s.env == "ANTHROPIC_API_KEY" || s.env == "CLAUDE_CODE_OAUTH_TOKEN"
	})
}

func (p *proxy) report(global bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.blocked) == 0 {
		return
	}
	what, cmd := "this project", "  ccs allow"
	if global {
		what, cmd = "every project", "  ccs allow --global"
	}
	fmt.Fprintf(os.Stderr, "ccs: blocked during this session; to allow one for %s:\n", what)
	for _, b := range p.blocked {
		fmt.Fprintln(os.Stderr, cmd, b)
	}
}
