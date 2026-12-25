package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const image = "localhost/ccs:latest"

// srcDir is the checkout, set by install.sh at build time.
var srcDir string

var versionRe = regexp.MustCompile(`^[0-9]+(\.[0-9]+)+$`)

func get(url string) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	res.Body.Close()
	cancel()
	if err == nil && res.StatusCode != 200 {
		err = fmt.Errorf("%s: %s", url, res.Status)
	}
	res.Body = io.NopCloser(strings.NewReader(string(b)))
	return res, err
}

func checked(name, v string, err error) (string, error) {
	v = strings.TrimSpace(v)
	if err == nil && !versionRe.MatchString(v) {
		err = fmt.Errorf("unexpected version %.40q", v)
	}
	if err != nil {
		return "", fmt.Errorf("latest %s: %w", name, err)
	}
	return v, nil
}

func latestClaude() (string, error) {
	res, err := get("https://downloads.claude.ai/claude-code-releases/latest")
	var b []byte
	if err == nil {
		b, err = io.ReadAll(res.Body)
	}
	return checked("Claude Code", string(b), err)
}

func latestNode() (string, error) {
	res, err := get("https://nodejs.org/dist/index.json")
	v := ""
	if err == nil {
		var list []struct {
			Version string `json:"version"`
			LTS     any    `json:"lts"` // false or a codename
		}
		err = json.NewDecoder(res.Body).Decode(&list)
		for _, r := range list { // newest first
			if name, ok := r.LTS.(string); ok && name != "" {
				v = strings.TrimPrefix(r.Version, "v")
				break
			}
		}
	}
	return checked("Node", v, err)
}

func latestMise() (string, error) {
	// The redirect target ends in the tag; unlike the API it has no rate limit.
	res, err := get("https://github.com/jdx/mise/releases/latest")
	v := ""
	if err == nil {
		v = strings.TrimPrefix(path.Base(res.Request.URL.Path), "v")
	}
	return checked("mise", v, err)
}

func podman(args ...string) *exec.Cmd {
	c := exec.Command("podman", args...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	return c
}

// imageInfo returns the image's id and Claude Code version, or "" if absent.
func imageInfo() (id, version string) {
	out, err := exec.Command("podman", "image", "inspect", "-f",
		`{{.Id}} {{index .Labels "ccs.claude"}}`, image).Output()
	if f := strings.Fields(string(out)); err == nil && len(f) == 2 {
		return f[0], f[1]
	}
	return "", ""
}

func checkSrc() error {
	if _, err := os.Stat(filepath.Join(srcDir, "Containerfile")); srcDir == "" || err != nil {
		return fmt.Errorf("source folder %q is missing; run install.sh from its new location", srcDir)
	}
	return nil
}

func fullFlags(full bool) []string {
	if full {
		return []string{"--pull=always", "--no-cache"}
	}
	return nil
}

func buildImage(cfg *Config, full bool) error {
	if err := checkSrc(); err != nil {
		return err
	}
	claude, err := latestClaude()
	if err != nil {
		return err
	}
	node, err := latestNode()
	if err != nil {
		return err
	}
	mise, err := latestMise()
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "ccs: building image: Claude Code %s, Node %s, mise %s\n", claude, node, mise)
	args := []string{"build", "-t", image, "--target", "sandbox",
		"--build-arg", "SRC_DIR=" + srcDir,
		"--build-arg", "CLAUDE_VERSION=" + claude,
		"--build-arg", "NODE_VERSION=" + node,
		"--build-arg", "MISE_VERSION=" + mise,
		"--build-arg", "EXTRA_PACKAGES=" + strings.Join(cfg.Packages, " ")}
	args = append(args, fullFlags(full)...)
	old, _ := imageInfo()
	c := podman(append(args, srcDir)...)
	c.Stdout = os.Stderr // keep `ccs -p` output clean
	if err := c.Run(); err != nil {
		return fmt.Errorf("image build failed: %w", err)
	}
	saveLatest(claude)
	if id, _ := imageInfo(); old != "" && old != id {
		// Fails harmlessly while a session still uses it.
		exec.Command("podman", "rmi", old).Run()
	}
	return nil
}

// update rebuilds ccs itself, then lets the new binary rebuild the image.
func update(full bool) error {
	if err := checkSrc(); err != nil {
		return err
	}
	c := exec.Command(filepath.Join(srcDir, "install.sh"), fullFlags(full)...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("install.sh failed: %w", err)
	}
	args := []string{"ccs", "_image"}
	if full {
		args = append(args, "--full")
	}
	return syscall.Exec(filepath.Join(home(), ".local/bin/ccs"), args, os.Environ())
}

func latestFile() string { return filepath.Join(cacheDir(), "latest") }

func saveLatest(v string) {
	os.MkdirAll(cacheDir(), 0o700)
	os.WriteFile(latestFile(), []byte(v), 0o600)
}

// noticeUpdate reports a newer version found earlier, and refreshes that
// answer in the background at most once a day. It never delays a start.
func noticeUpdate(have string) {
	b, _ := os.ReadFile(latestFile())
	if v := string(b); versionRe.MatchString(v) && v != have {
		fmt.Fprintf(os.Stderr, "ccs: Claude Code %s is available (you have %s): ccs update\n", v, have)
	}
	if st, err := os.Stat(latestFile()); err != nil || time.Since(st.ModTime()) > 24*time.Hour {
		go func() {
			if v, err := latestClaude(); err == nil {
				saveLatest(v)
			}
		}()
	}
}
