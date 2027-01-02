package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// jobState is everything that the scheduler, the dashboard and the gate know
// about a manager's jobs: the accepted schedule, requests, pauses and runs. They
// run in different containers, so it is kept in files, and only this file knows
// their names.
//
// Claude can write to work and requests, so nothing here follows its links.
type jobState struct {
	work, requests, paused, accepted string
}

// jobStateIn finds a manager's folders under root, where its container ("") and
// the dashboard mount them.
func jobStateIn(root string) jobState {
	return jobState{root + workMount, root + requestsMount, root + pausedMount, root + scheduleMount}
}

// schedule returns what the gate last accepted.
func (s jobState) schedule() (text string, jobs []job, err error) {
	b, err := os.ReadFile(filepath.Join(s.accepted, "schedule.toml"))
	if err != nil {
		return "", nil, err
	}
	jobs, err = parseSchedule(string(b))
	return string(b), jobs, err
}

func (s jobState) accept(schedule string) error {
	os.Remove(filepath.Join(s.accepted, "rejected"))
	return replaceFile(filepath.Join(s.accepted, "schedule.toml"), schedule, 0o600)
}

// reject keeps the accepted schedule and says why there is no newer one.
func (s jobState) reject(reason string) error {
	return replaceFile(filepath.Join(s.accepted, "rejected"), reason, 0o600)
}

// rejection is "" if the schedule is fine.
func (s jobState) rejection() string {
	b, _ := os.ReadFile(filepath.Join(s.accepted, "rejected"))
	return string(b)
}

// request asks for a run as soon as the job isn't running.
func (s jobState) request(job string) error { return touch(filepath.Join(s.requests, job)) }

// takeRequest reports whether there was a request, and removes it.
func (s jobState) takeRequest(job string) bool {
	return os.Remove(filepath.Join(s.requests, job)) == nil
}

func (s jobState) pause(job string) error { return touch(filepath.Join(s.paused, job)) }

func (s jobState) resume(job string) error {
	if err := os.Remove(filepath.Join(s.paused, job)); !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (s jobState) isPaused(job string) bool {
	_, err := os.Lstat(filepath.Join(s.paused, job))
	return err == nil
}

// touch creates an empty file and doesn't follow a link that Claude left there.
func touch(file string) error {
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if os.IsExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return f.Close()
}

// A run's log is work/logs/JOB/TIME-RESULT.log. Its name sorts by time.
const (
	logTime  = "20060102-150405"
	keepRuns = 50 // per job

	runGoing  = "running"
	runOK     = "ok"
	runFailed = "failed"
)

var logRe = regexp.MustCompile(`^([0-9]{8}-[0-9]{6})-(` + runGoing + `|` + runOK + `|` + runFailed + `)\.log$`)

// jobRun is one run of a job.
type jobRun struct {
	Log    string // for log
	Start  time.Time
	Result string // running, ok or failed
}

// openRun is a run that is still going on. Claude's output goes to it.
type openRun struct {
	*os.File
	dir, start string
}

func (s jobState) startRun(job string) (*openRun, error) {
	r := &openRun{dir: filepath.Join(s.work, "logs", job), start: time.Now().Format(logTime)}
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return nil, err
	}
	var err error
	r.File, err = os.Create(r.name(runGoing))
	return r, err
}

func (r *openRun) name(result string) string {
	return filepath.Join(r.dir, r.start+"-"+result+".log")
}

// finish returns the output, and removes the job's oldest logs.
func (r *openRun) finish(success bool) (output string, err error) {
	r.Close()
	b, err := os.ReadFile(r.Name())
	if err != nil {
		return "", err
	}
	result := runFailed
	if success {
		result = runOK
	}
	if err := os.Rename(r.Name(), r.name(result)); err != nil {
		return "", err
	}
	if list, _ := filepath.Glob(filepath.Join(r.dir, "*.log")); len(list) > keepRuns {
		for _, l := range list[:len(list)-keepRuns] {
			os.Remove(l)
		}
	}
	return string(b), nil
}

// endInterrupted marks the runs that the last stop of the container cut off.
func (s jobState) endInterrupted() {
	list, _ := filepath.Glob(filepath.Join(s.work, "logs", "*", "*-"+runGoing+".log"))
	for _, l := range list {
		os.Rename(l, strings.TrimSuffix(l, runGoing+".log")+runFailed+".log")
	}
}

// runs returns the latest runs, newest first.
func (s jobState) runs(job string, most int) (out []jobRun) {
	r, err := os.OpenRoot(s.work)
	if err != nil {
		return nil
	}
	defer r.Close()
	f, err := r.Open(filepath.Join("logs", job))
	if err != nil {
		return nil
	}
	defer f.Close()
	names, _ := f.Readdirnames(-1)
	slices.Sort(names)
	slices.Reverse(names)
	for _, n := range names {
		if p := logRe.FindStringSubmatch(n); p != nil && len(out) < most {
			if t, err := time.ParseInLocation(logTime, p[1], time.Local); err == nil {
				out = append(out, jobRun{n, t, p[2]})
			}
		}
	}
	return
}

func (s jobState) log(job, name string) (string, error) {
	if !jobRe.MatchString(job) || !logRe.MatchString(name) {
		return "", fmt.Errorf("no log %s of %s", name, job)
	}
	return readIn(s.work, filepath.Join("logs", job, name))
}
