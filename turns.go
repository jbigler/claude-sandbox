package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// Turns keep a manager within `workers` in manager.toml. Each worker takes one,
// and so does a job, which is also a Claude.

// workerHooks make Claude Code ask before it starts a worker.
const workerHooks = `{"hooks":{` +
	`"PreToolUse":[{"matcher":"Agent|Task","hooks":[{"type":"command","command":"ccs _worker ask"}]}],` +
	`"SubagentStart":[{"hooks":[{"type":"command","command":"ccs _worker start"}]}],` +
	`"SubagentStop":[{"hooks":[{"type":"command","command":"ccs _worker stop"}]}]}}`

var (
	turnDir = "/tmp/ccs-turn" // a file per turn: "job", "asked-ID" or "worker-ID"
	turnRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)
)

// turnLock makes counting and taking a turn one step.
func turnLock() (unlock func(), err error) {
	if err := os.MkdirAll(turnDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(turnDir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// workerTurns lists the turns of workers.
func workerTurns() (asked, started []string) {
	list, _ := os.ReadDir(turnDir)
	for _, e := range list {
		st, err := e.Info()
		if err != nil {
			continue
		}
		file, age := filepath.Join(turnDir, e.Name()), time.Since(st.ModTime())
		// An asked turn lapses, because Claude Code may still refuse the worker.
		if strings.HasPrefix(e.Name(), "asked-") && age < time.Minute {
			asked = append(asked, file)
		}
		// shortcut: a worker counts for an hour, in case its end was missed
		if strings.HasPrefix(e.Name(), "worker-") && age < time.Hour {
			started = append(started, file)
		}
	}
	return
}

func turnsTaken() int {
	asked, started := workerTurns()
	n := len(asked) + len(started)
	if _, err := os.Stat(filepath.Join(turnDir, "job")); err == nil {
		n++
	}
	return n
}

// workerHook is called by Claude Code. An error from "ask" refuses the worker.
func workerHook(event string, in io.Reader, workers int) error {
	var h struct {
		Agent string `json:"agent_id"`
		Call  string `json:"tool_use_id"`
	}
	if err := json.NewDecoder(in).Decode(&h); err != nil {
		return err
	}
	id := h.Agent
	if event == "ask" {
		id = h.Call
	}
	if !turnRe.MatchString(id) {
		return fmt.Errorf("bad id %q", id)
	}
	unlock, err := turnLock()
	if err != nil {
		return err
	}
	defer unlock()
	worker := filepath.Join(turnDir, "worker-"+id)
	switch event {
	case "ask":
		if turnsTaken() >= workers {
			return fmt.Errorf("Not started: this manager may run %d at a time, counting workers, reviewers and a scheduled job. Wait for one to finish, or run `sleep 120` in the background and try again.", workers)
		}
		return os.WriteFile(filepath.Join(turnDir, "asked-"+id), nil, 0o600)
	case "start":
		if asked, _ := workerTurns(); len(asked) > 0 {
			os.Remove(asked[0]) // it is this one or another that will start; only the number counts
		}
		return os.WriteFile(worker, nil, 0o600)
	case "stop":
		// It may stop twice, if another hook lets it continue.
		if err := os.Remove(worker); !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return fmt.Errorf("unknown event %q", event)
}

// jobTurn holds back new workers and waits until one turn is free.
func jobTurn(ctx context.Context, workers int) (done func(), err error) {
	file := filepath.Join(turnDir, "job")
	done = func() { os.Remove(file) }
	unlock, err := turnLock()
	if err != nil {
		return done, err
	}
	err = os.WriteFile(file, nil, 0o600)
	unlock()
	for err == nil && turnsTaken() > workers {
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return done, err
}

// clearWorkers is for when their Claude has ended.
func clearWorkers() error {
	asked, started := workerTurns()
	var err error
	for _, f := range append(asked, started...) {
		err = errors.Join(err, os.Remove(f))
	}
	return err
}
