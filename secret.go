package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"unsafe"
)

// Podman secrets are named ccs.g.NAME (every project) or ccs.p.HASH.NAME (one
// project folder and everything below it).
const globalPrefix = "ccs.g."

var envRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func projectPrefix(dir string) string {
	return fmt.Sprintf("ccs.p.%x.", sha256.Sum256([]byte(dir)))[:len("ccs.p.")+16] + "."
}

func podmanSecrets() ([]string, error) {
	out, err := exec.Command("podman", "secret", "ls", "--format", "{{.Name}}").Output()
	if err != nil {
		return nil, fmt.Errorf("podman secret ls: %w", err)
	}
	return strings.Fields(string(out)), nil
}

type secret struct {
	env, id string
	project bool
}

// secretsFor picks the secrets for dir; the innermost folder wins.
func secretsFor(dir string, all []string) []secret {
	prefixes := []string{}
	for d := dir; ; d = filepath.Dir(d) {
		prefixes = append(prefixes, projectPrefix(d))
		if d == filepath.Dir(d) {
			break
		}
	}
	prefixes = append(prefixes, globalPrefix)
	var out []secret
	for _, pre := range prefixes {
		for _, id := range all {
			env, ok := strings.CutPrefix(id, pre)
			if ok && envRe.MatchString(env) && !slices.ContainsFunc(out, func(s secret) bool { return s.env == env }) {
				out = append(out, secret{env, id, pre != globalPrefix})
			}
		}
	}
	slices.SortFunc(out, func(a, b secret) int { return strings.Compare(a.env, b.env) })
	return out
}

func isTTY(f *os.File) bool {
	var t syscall.Termios
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&t)))
	return e == 0
}

func readSecret(name string) ([]byte, error) {
	if !isTTY(os.Stdin) {
		b, err := io.ReadAll(os.Stdin)
		return bytes.TrimRight(b, "\r\n"), err
	}
	stty := func(arg string) error {
		c := exec.Command("stty", arg)
		c.Stdin = os.Stdin
		return c.Run()
	}
	fmt.Fprintf(os.Stderr, "Value for %s (hidden): ", name)
	if err := stty("-echo"); err != nil {
		return nil, fmt.Errorf("can't hide input: %w", err)
	}
	stop := onSignal(func(os.Signal) { stty("echo"); os.Exit(130) })
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	stop()
	stty("echo")
	fmt.Fprintln(os.Stderr)
	return []byte(strings.TrimRight(line, "\r\n")), err
}

func setSecret(id, name string) error {
	v, err := readSecret(name)
	if err != nil {
		return err
	}
	if len(v) == 0 {
		return errors.New("empty value, nothing saved")
	}
	return saveSecret(id, v)
}

func saveSecret(id string, v []byte) error {
	exec.Command("podman", "secret", "rm", id).Run() // absent the first time
	c := exec.Command("podman", "secret", "create", id, "-")
	c.Stdin, c.Stderr = bytes.NewReader(v), os.Stderr
	return c.Run()
}
