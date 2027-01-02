package main

import (
	"errors"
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
	if newImage {
		exec.Command("podman", "rmi", old).Run() // fails harmlessly while in use
	}
	return err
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
