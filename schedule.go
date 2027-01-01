package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"
	"github.com/robfig/cron/v3"
)

var jobRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)

// job is one [[job]] in a manager's schedule.toml.
type job struct {
	Name   string `toml:"name"`
	Cron   string `toml:"cron"`
	Prompt string `toml:"prompt"`
	Check  string `toml:"check"` // run Claude only if this prints something
	Send   bool   `toml:"send"`  // send Claude's answer to the user

	sched cron.Schedule
}

func parseSchedule(text string) ([]job, error) {
	var s struct {
		Job []job `toml:"job"`
	}
	md, err := toml.Decode(text, &s)
	if err != nil {
		return nil, err
	}
	if u := md.Undecoded(); len(u) > 0 {
		return nil, fmt.Errorf("unknown setting %s", u[0])
	}
	seen := map[string]bool{}
	for i := range s.Job {
		j := &s.Job[i]
		if !jobRe.MatchString(j.Name) || seen[j.Name] {
			return nil, fmt.Errorf("bad or repeated job name %q", j.Name)
		}
		seen[j.Name] = true
		if strings.TrimSpace(j.Prompt) == "" {
			return nil, fmt.Errorf("job %s has no prompt", j.Name)
		}
		if len(strings.Fields(j.Cron)) != 5 { // also refuses "@every 1s"
			return nil, fmt.Errorf("job %s: cron %q needs 5 fields", j.Name, j.Cron)
		}
		if j.sched, err = cron.ParseStandard(j.Cron); err != nil {
			return nil, fmt.Errorf("job %s: %w", j.Name, err)
		}
	}
	return s.Job, nil
}

// scheduleChanges describes the difference for a message, or "" if only
// comments or layout changed.
func scheduleChanges(before, after string) string {
	a, _ := parseSchedule(before)
	b, err := parseSchedule(after)
	if err != nil {
		return "The schedule has an error, so the last good one stays in use: " + err.Error()
	}
	find := func(list []job, name string) (job, bool) {
		i := slices.IndexFunc(list, func(j job) bool { return j.Name == name })
		if i < 0 {
			return job{}, false
		}
		j := list[i]
		j.sched = nil // compare only what was written
		return j, true
	}
	var out []string
	for _, j := range b {
		now, _ := find(b, j.Name)
		was, ok := find(a, j.Name)
		if ok && was == now {
			continue
		}
		verb := "Changed"
		if !ok {
			verb = "New"
		}
		text := fmt.Sprintf("%s job %q (%s): %s", verb, j.Name, j.Cron, j.Prompt)
		if j.Check != "" {
			text += "\nRuns this command first: " + j.Check
		}
		out = append(out, text)
	}
	for _, j := range a {
		if _, ok := find(b, j.Name); !ok {
			out = append(out, fmt.Sprintf("Removed job %q", j.Name))
		}
	}
	return strings.Join(out, "\n\n")
}

// syncSet is a set of names that two goroutines share.
type syncSet struct {
	mu sync.Mutex
	m  map[string]bool
}

func (s *syncSet) add(k string) (added bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]bool{}
	}
	added = !s.m[k]
	s.m[k] = true
	return
}

func (s *syncSet) remove(k string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, k)
}
