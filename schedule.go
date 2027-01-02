package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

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

// key changes when the job's next run has to be worked out again.
func (j job) key() string { return j.Name + " " + j.Cron }

const summaryPrompt = "Write the user's morning summary in at most 15 short lines: what was finished since yesterday, open pull requests, tasks that are blocked or need a decision, and activities due today. If /manager/manager.toml has a calendar, run `calendar list --days 1` and include today's appointments, to-dos that are due or late, and any PROBLEM. Say so if there is nothing."

// summaryJob is the job for `summary` in manager.toml, as schedule.toml text.
func summaryJob(at string) string {
	t, err := time.Parse("15:04", at)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("\n[[job]] # from manager.toml\nname = \"summary\"\ncron = \"%d %d * * *\"\nprompt = %q\nsend = true\n", t.Minute(), t.Hour(), summaryPrompt)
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
func scheduleChanges(a, b []job) string {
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
		text := fmt.Sprintf("New job %q (%s): %s", j.Name, j.Cron, j.Prompt)
		if j.Check != "" {
			text += "\nRuns this command first: " + j.Check
		}
		if !j.Send {
			text += "\nIt doesn't send you its answer."
		}
		if ok {
			text = fmt.Sprintf("Changed job %q", j.Name)
			for _, f := range []struct{ name, was, now string }{
				{"cron", was.Cron, j.Cron}, {"check", was.Check, j.Check}, {"prompt", was.Prompt, j.Prompt},
				{"send", fmt.Sprint(was.Send), fmt.Sprint(j.Send)},
			} {
				if f.was != f.now {
					text += fmt.Sprintf("\n%s was: %s\n%s is now: %s", f.name, f.was, f.name, f.now)
				}
			}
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
