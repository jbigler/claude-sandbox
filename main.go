// ccs runs Claude Code in a container that sees only the current folder and
// reaches only the domains and host ports you allow. See README.md.
package main

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const usage = `Usage:
  ccs [flags] [claude args...]   Claude Code, sandboxed to this folder
  ccs [flags] shell [args...]    bash in the same sandbox
  ccs [flags] setup [args...]    log in, change settings and plugins (no project mounted)

  ccs manager help               named Claudes that run all the time

  ccs allow [--global] [--remove] DOMAIN...   example.com, *.example.com, host:port
  ccs port  [--global] [--remove] PORT...     open a port on this machine (next session)
  ccs package add PACKAGE...     Debian packages for this project (next session)
  ccs package clear              remove all of this project's packages
  ccs secret set|rm NAME [--project]          environment secret, in Podman
  ccs secret list
  ccs status                     what this folder can reach
  ccs update [--full]            latest versions; --full also refreshes Debian

Flags, for one run:
  --allow DOMAIN        --port PORT
  --skip-permissions    never ask (the default is auto mode)
  --open-network        allow every public host

Config: ~/.config/ccs/config.toml
`

//go:embed ccs.fish
var fishCompletions string

func die(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "ccs: "+format+"\n", a...)
	os.Exit(1)
}

func check(err error) {
	if err != nil {
		die("%v", err)
	}
}

func checkPort(p int) error {
	if p < 1 || p > 65535 {
		return fmt.Errorf("bad port %d", p)
	}
	if p == proxyPort {
		return fmt.Errorf("port %d is used by ccs itself", p)
	}
	return nil
}

func cwd() string {
	d, err := os.Getwd()
	check(err)
	d, err = filepath.EvalSymlinks(d)
	check(err)
	return d
}

// parseFlags consumes ccs's own flags from the front of args.
func (s *session) parseFlags(args []string) ([]string, error) {
	for len(args) > 0 {
		name, val, hasVal := strings.Cut(args[0], "=")
		switch name {
		case "--skip-permissions":
			s.skip = true
		case "--open-network":
			s.open = true
		case "--allow", "--port":
			if !hasVal {
				if len(args) < 2 {
					return nil, fmt.Errorf("%s needs a value", name)
				}
				args = args[1:]
				val = args[0]
			}
			if name == "--allow" {
				d, err := cleanDomain(val)
				if err != nil {
					return nil, err
				}
				s.allow = append(s.allow, d)
			} else {
				p, err := parsePort(val)
				if err == nil {
					err = checkPort(p)
				}
				if err != nil {
					return nil, err
				}
				s.ports = append(s.ports, p)
			}
		default:
			return args, nil
		}
		args = args[1:]
	}
	return args, nil
}

func parseSession(args []string, dir string) (*session, error) {
	s := &session{dir: dir}
	args, err := s.parseFlags(args)
	if err != nil {
		return nil, err
	}
	if len(args) > 0 {
		switch args[0] {
		case "shell", "setup", "manage": // manage: the old name of setup
			s.shell = args[0] == "shell"
			if !s.shell {
				s.dir = ""
			}
			if args, err = s.parseFlags(args[1:]); err != nil {
				return nil, err
			}
		case "plugin", "plugins": // only ever changes the shared folders
			s.dir = ""
		}
	}
	s.args = args
	return s, nil
}

// options splits known switches from positional arguments.
func options(args []string, known ...string) (pos []string, on map[string]bool) {
	on = map[string]bool{}
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			if !slices.Contains(known, a) {
				die("unknown option %s", a)
			}
			on[a] = true
		} else {
			pos = append(pos, a)
		}
	}
	return
}

func allowOrPort(cmd string, args []string) {
	pos, on := options(args, "--global", "--remove")
	if len(pos) == 0 {
		die("usage: ccs %s [--global] [--remove] VALUE...", cmd)
	}
	dir := cwd()
	if !on["--global"] && !on["--remove"] {
		check(checkDir(dir))
	}
	var values []any
	for _, v := range pos {
		if cmd == "allow" {
			d, err := cleanDomain(v)
			check(err)
			values = append(values, d)
		} else {
			n, err := parsePort(v)
			check(err)
			check(checkPort(n))
			values = append(values, n)
		}
	}
	key, scope := cmd, dir
	if cmd == "port" {
		key = "ports"
	}
	if on["--global"] {
		scope = ""
	}
	check(editConfig(scope, key, values, on["--remove"]))
	where, verb := contract(dir), "added for"
	if on["--global"] {
		where = "every project"
	}
	if on["--remove"] {
		verb = "removed for"
	}
	note := ""
	if cmd == "port" {
		note = " (from the next session)"
	}
	fmt.Printf("%s %s %s%s\n", strings.Join(pos, ", "), verb, where, note)
}

func packageCmd(args []string) {
	pos, _ := options(args)
	dir := cwd()
	if len(pos) == 1 && pos[0] == "clear" {
		check(clearPackages(dir))
		fmt.Printf("packages cleared for %s (from the next session)\n", contract(dir))
		if c, err := loadConfig(); err == nil && len(c.packagesFor(dir)) > 0 {
			fmt.Println("still set by a parent folder:", strings.Join(c.packagesFor(dir), ", "))
		}
		return
	}
	if len(pos) < 2 || pos[0] != "add" {
		die("usage: ccs package add PACKAGE..., or ccs package clear")
	}
	check(checkDir(dir))
	names := strings.Fields(strings.Join(pos[1:], " ")) // "a b" works like a b
	var values []any
	for _, p := range names {
		check(checkPackage(p))
		values = append(values, p)
	}
	check(editConfig(dir, "packages", values, false))
	fmt.Printf("%s added for %s (installed when the next session starts)\n", strings.Join(names, ", "), contract(dir))
}

func secretCmd(args []string) {
	pos, on := options(args, "--project")
	if len(pos) == 0 {
		die("usage: ccs secret set|rm NAME [--project], or ccs secret list")
	}
	dir := cwd()
	if pos[0] == "list" && len(pos) == 1 {
		all, err := podmanSecrets()
		check(err)
		printSecrets(secretsFor(dir, all))
		return
	}
	if len(pos) != 2 || pos[0] != "set" && pos[0] != "rm" {
		die("usage: ccs secret set|rm NAME [--project], or ccs secret list")
	}
	name := pos[1]
	if !envRe.MatchString(name) {
		die("bad name %q: use an environment variable name, and enter the value when asked", name)
	}
	id := globalPrefix + name
	if on["--project"] {
		id = projectPrefix(dir) + name
	}
	if pos[0] == "set" {
		check(setSecret(id, name))
		return
	}
	c := exec.Command("podman", "secret", "rm", id)
	c.Stderr = os.Stderr
	check(c.Run())
}

func printSecrets(list []secret) {
	for _, s := range list {
		if s.project {
			fmt.Println(" ", s.env, "(project)")
		} else {
			fmt.Println(" ", s.env)
		}
	}
}

func printEntries(list []entry) {
	for _, e := range list {
		if e.err != nil {
			fmt.Printf("  BAD %q: %v\n", e.text, e.err)
		} else {
			fmt.Println(" ", e.text)
		}
	}
}

func status() {
	c, err := loadConfig()
	check(err)
	dir := cwd()
	fmt.Println(contract(dir))
	if err := checkDir(dir); err != nil {
		fmt.Println("  can't be opened:", err)
	}
	reach := c.access(dir, nil, nil)
	fmt.Println("\nDomains (plus the built-in list):")
	printEntries(reach.domains)
	fmt.Println("\nHost ports:")
	printEntries(reach.ports)
	fmt.Println("\nProject packages:")
	for _, p := range c.packagesFor(dir) {
		printEntries([]entry{{p, checkPackage(p)}})
	}
	fmt.Println("\nSecrets:")
	all, err := podmanSecrets()
	check(err)
	printSecrets(secretsFor(dir, all))
	fmt.Println("\nBuilt-in domains:\n  " + strings.Join(defaultAllow, "\n  "))
	if reach.err() != nil {
		die("sessions won't start here until you fix the BAD entries in %s", configFile())
	}
}

// complete prints candidates for the fish completions.
func complete(what string) {
	c, err := loadConfig()
	if err != nil {
		return
	}
	dir := cwd()
	// Bad entries are left out: --remove refuses them.
	offer := func(list []entry) {
		for _, e := range list {
			if e.err == nil {
				fmt.Println(e.text)
			}
		}
	}
	switch what {
	case "allow":
		offer(c.access(dir, nil, nil).domains)
	case "port":
		offer(c.access(dir, nil, nil).ports)
	case "manager":
		for _, m := range managers() {
			fmt.Println(m)
		}
	case "secret":
		all, _ := podmanSecrets()
		for _, s := range secretsFor(dir, all) {
			fmt.Println(s.env)
		}
	}
}

func main() {
	args := os.Args[1:]
	cmd := ""
	if len(args) > 0 {
		cmd = args[0]
	}
	if !strings.HasPrefix(cmd, "_") {
		check(migrateJSON())
	}
	switch cmd {
	case "help", "-h", "--help":
		fmt.Print(usage)
	case "allow", "port":
		allowOrPort(cmd, args[1:])
	case "package":
		packageCmd(args[1:])
	case "secret":
		secretCmd(args[1:])
	case "status":
		status()
	case "update", "upgrade":
		pos, on := options(args[1:], "--full")
		if len(pos) > 0 {
			die("usage: ccs update [--full]")
		}
		check(update(on["--full"]))
	case "manager":
		check(managerCmd(args[1:]))
	case "_weekly":
		check(weekly())
	case "_gate":
		check(gateMain())
	case "_manager":
		check(supervise())
	case "_live":
		check(live(slices.Contains(args, "--once")))
	case "_worker":
		cfg, err := managerSettings()
		if err == nil {
			err = workerHook(strings.Join(args[1:], " "), os.Stdin, cfg.Workers)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			if slices.Contains(args, "ask") {
				os.Exit(2) // tells Claude Code to refuse
			}
			os.Exit(1)
		}
	case "_calendar":
		check(calendarCommand(runDir, args[1:], os.Stdout))
	case "_dashboard":
		check(dashboardMain())
	case "_image":
		check(migrateJSON())
		c, err := loadConfig()
		check(err)
		check(buildImage(c, slices.Contains(args, "--full")))
	case "_relay":
		signal.Ignore(syscall.SIGINT, syscall.SIGHUP)
		check(relay(runDir))
	case "_complete":
		if len(args) == 2 {
			complete(args[1])
		}
	case "_fish":
		fmt.Print(fishCompletions)
	default:
		s, err := parseSession(args, cwd())
		check(err)
		code, err := s.run() // returns, so its deferred cleanup has run
		if err != nil && !errors.Is(err, os.ErrProcessDone) {
			die("%v", err)
		}
		os.Exit(code)
	}
}
