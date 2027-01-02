package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// installUpdateTimer runs `ccs update` every week.
func installUpdateTimer() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir := xdg("XDG_CONFIG_HOME", ".config", "systemd/user")
	text := fmt.Sprintf("[Unit]\nDescription=Update ccs and its managers\n\n[Service]\nType=oneshot\nExecStart=%q _weekly\n", exe)
	for _, v := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		if d := os.Getenv(v); d != "" { // systemd may not know it, and ccs would look elsewhere
			text += fmt.Sprintf("Environment=%q\n", v+"="+d)
		}
	}
	if err := writeUnit(filepath.Join(dir, "ccs-update.service"), strings.ReplaceAll(text, "%", "%%")); err != nil {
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
			queueMessage(m.path("gate", "queue"), "The weekly ccs update had a problem, so a manager may still run the old version. See: journalctl --user -u ccs-update")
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
	newImage := old != "" && old != id()
	err = refreshUnits(newImage)
	pruneManagerImages()
	if newImage {
		exec.Command("podman", "rmi", old).Run() // fails harmlessly while in use
	}
	return err
}

// image is the shared one, or one with this manager's packages added. Its name
// changes with both, so the quadlet keeps the old one if a build fails.
func (m manager) image(c *managerConfig) (string, error) {
	if len(c.Packages) == 0 {
		return managerImage, nil
	}
	id, err := exec.Command("podman", "image", "inspect", "-f", "{{.Id}}", managerImage).Output()
	if err != nil {
		return "", fmt.Errorf("no manager image: %w", err)
	}
	return packageImage(strings.TrimSpace(string(id)), c.Packages, "ccs.manager=1", m.path("config", "manager.toml"))
}

// pruneManagerImages removes those that no quadlet uses.
func pruneManagerImages() {
	units := ""
	files, _ := filepath.Glob(quadletFile("ccs-*"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return
		}
		units += string(b)
	}
	out, _ := exec.Command("podman", "images", "--filter", "label=ccs.manager", "--format", "{{.Repository}}:{{.Tag}}").Output()
	for _, img := range strings.Fields(string(out)) {
		if !strings.Contains(units, "Image="+img+"\n") {
			exec.Command("podman", "rmi", img).Run() // fails harmlessly while in use
		}
	}
}
