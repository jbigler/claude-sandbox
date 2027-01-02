package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func write(t *testing.T, file, text string) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o700), os.WriteFile(file, []byte(text), 0o600)); err != nil {
		t.Fatal(err)
	}
}

func at(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, time.Local)
	if err != nil {
		panic(err)
	}
	return t
}

func TestQuiet(t *testing.T) {
	for _, c := range []struct {
		r, at string
		want  bool
	}{
		{"22:00-07:00", "21:59", false}, {"22:00-07:00", "22:00", true}, {"22:00-07:00", "06:59", true},
		{"22:00-07:00", "07:00", false}, {"12:00-13:00", "12:30", true}, {"12:00-13:00", "13:00", false}, {"", "03:00", false},
	} {
		if got, err := inQuiet(c.r, at("2027-01-04 "+c.at)); err != nil || got != c.want {
			t.Errorf("%q at %s = %v %v", c.r, c.at, got, err)
		}
	}
	if _, err := inQuiet("22-7", time.Now()); err == nil {
		t.Error("accepted bad quiet hours")
	}
}

func TestManagerFiles(t *testing.T) {
	setHome(t)
	m := manager("work")
	if err := m.createFiles([]string{"me/app"}, true, 2); err != nil {
		t.Fatal(err)
	}
	c, err := m.config()
	if err != nil || !slices.Equal(c.Projects, []string{"me/app"}) || !c.Telegram || c.Memory != "5g" || c.Workers != 2 {
		t.Fatalf("%+v %v", c, err)
	}
	b, _ := os.ReadFile(m.path("work", "schedule.toml"))
	if jobs, err := parseSchedule(string(b)); err != nil || len(jobs) != 0 {
		t.Errorf("%+v %v", jobs, err)
	}
	if b, _ := os.ReadFile(m.path("claude", "settings.json")); !json.Valid(b) {
		t.Error("bad settings.json")
	}
	if !slices.Equal(managers(), []manager{m}) {
		t.Error(managers())
	}
	write(t, m.path("work", "tasks.md"), "mine")
	m.createFiles(nil, true, 1)
	if b, _ := os.ReadFile(m.path("work", "tasks.md")); string(b) != "mine" {
		t.Error("overwrote a file")
	}
	if b, _ := os.ReadFile(m.path("claude", "gitconfig")); !strings.Contains(string(b), "work@ccs.invalid") {
		t.Error("no name for commits", string(b))
	}
	// A one-off session must not be able to open a manager's login.
	if checkDir(m.path("claude")) == nil || checkDir(managersDir()) == nil {
		t.Error("ccs can open a manager's folder")
	}
	if err := checkDir(filepath.Join(managersDir(), "my-app")); err != nil {
		t.Error("a project next to the managers:", err)
	}
	os.MkdirAll(filepath.Join(managersDir(), "my-app"), 0o700)
	if manager("my-app").create(nil) == nil {
		t.Error("made a manager from someone's project")
	}
	for _, bad := range []string{`projects = ["../x"]`, `projects = ["a/.."]`, `projects = ["-x/y"]`, `allow = ["a b"]`, `quiet = "x"`, `summary = "7"`, `workers = 0`, `packages = ["a b"]`, `packages = ["x; id"]`, `memory = "3g --privileged"`, `typo = 1`} {
		write(t, m.path("config", "manager.toml"), bad)
		if _, err := m.config(); err == nil {
			t.Error("accepted", bad)
		}
	}
}

func TestManagerUnits(t *testing.T) {
	setHome(t)
	m := manager("work")
	secrets := []secret{{env: "GH_TOKEN", id: "ccs.m.work.GH_TOKEN"}, {env: "SLACK_WEBHOOK_URL", id: "ccs.m.work.SLACK_WEBHOOK_URL"}, {env: "TELEGRAM_BOT_TOKEN", id: "ccs.m.work.TELEGRAM_BOT_TOKEN"}, {env: "CALENDAR_OWN", id: "ccs.m.work.CALENDAR_OWN"}}
	c := &managerConfig{Memory: "3g", Telegram: true}
	claude := quadlet("x", "img", "", "", "manager", m.options(c, secrets, false))
	gate := quadlet("x", "img", "", "", "gate", m.gateOptions(secrets))
	for _, want := range []string{"Network=none\n", "DropCapability=all\n", "NoNewPrivileges=true\n", "/config:/manager:ro\n", "/sock:/run/ccs:ro\n",
		"/claude/settings.json:/home/claude/.claude/settings.json:ro\n", "/claude/agents:/home/claude/.claude/agents:ro\n", "/claude/plugins:/home/claude/.claude/plugins:ro\n", "/gate/accepted:/schedule:ro\n", "/paused:/paused:ro\n",
		"/telegram.json:/telegram/access.json:ro\n", "Secret=ccs.m.work.GH_TOKEN,type=env,target=GH_TOKEN\n", "--memory=3g\n"} {
		if !strings.Contains(claude, want) {
			t.Errorf("missing %q in\n%s", want, claude)
		}
	}
	if strings.Contains(claude, "SLACK") || strings.Contains(claude, "CALENDAR") || strings.Contains(claude, ":/gate") {
		t.Error("Claude can reach what belongs to the gate")
	}
	if strings.Contains(gate, "GH_TOKEN") || strings.Contains(gate, "/claude") || strings.Contains(gate, "Network=none") || !strings.Contains(gate, "/work:/work:ro\n") || !strings.Contains(gate, "CALENDAR_OWN") {
		t.Error(gate)
	}
	setup := quadlet("x", "img", "", "", "", m.options(c, secrets, true))
	if strings.Contains(setup, "settings.json") || !strings.Contains(setup, "Network=none") {
		t.Error(setup)
	}
	if s := quadlet("x", "img", "", "", "", []option{{quadlet: "Volume=/a%h:/b"}}); !strings.Contains(s, "Volume=/a%%h:/b") {
		t.Error("systemd would expand %h")
	}
}

// Written out on purpose: a change here is a change to who may write what.
func TestFolderAccess(t *testing.T) {
	setHome(t)
	m := manager("w")
	show := func(opts []option) string {
		var out []string
		for _, f := range flags(opts) {
			if p, ok := strings.CutPrefix(f, m.path()+"/"); ok && !strings.HasPrefix(p, "claude/") {
				out = append(out, p)
			}
		}
		slices.Sort(out)
		return strings.Join(out, " ")
	}
	for _, c := range []struct{ got, want string }{
		{show(m.options(&managerConfig{}, nil, false)), "claude:/home/claude/.claude config:/manager:ro gate/accepted:/schedule:ro outbox:/outbox paused:/paused:ro requests:/requests sock:/run/ccs:ro work:/work"},
		{show(m.gateOptions(nil)), "config:/manager:ro gate:/gate outbox:/outbox sock:/run/ccs work:/work:ro"},
		{show(m.mounts("/managers/w", func(f folder) mode { return f.dashboard })), "gate/accepted:/managers/w/schedule:ro paused:/managers/w/paused requests:/managers/w/requests work:/managers/w/work:ro"},
	} {
		if c.got != c.want {
			t.Errorf("got  %s\nwant %s", c.got, c.want)
		}
	}
	// Both forms of every option must exist, or setup and quadlets differ.
	for _, o := range m.options(&managerConfig{Telegram: true}, []secret{{env: "A", id: "b"}}, false) {
		if o.quadlet == "" || o.flags == nil && o.quadlet != "Group=1000" {
			t.Errorf("%+v", o)
		}
	}
}

func TestSchedule(t *testing.T) {
	one := "[[job]]\nname=\"a\"\ncron=\"0 7 * * *\"\nprompt=\"p\"\n"
	for _, bad := range []string{"x", one + one, "[[job]]\nname=\"a\"\ncron=\"@every 1s\"\nprompt=\"p\"", "[[job]]\nname=\"../a\"\ncron=\"* * * * *\"\nprompt=\"p\"",
		"[[job]]\nname=\"a\"\ncron=\"* * * * *\"", "[[job]]\nname=\"a\"\ncron=\"99 * * * *\"\nprompt=\"p\"", one + "typo=1\n"} {
		if _, err := parseSchedule(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	for _, c := range []struct{ before, after, want string }{
		{one, "# note\n" + one, ""}, {"", one, "New job \"a\" (0 7 * * *): p\nIt doesn't send you its answer."}, {one, "", `Removed job "a"`},
		{one, one + "check=\"curl x\"\nsend=true\n", "Changed job \"a\"\ncheck was: \ncheck is now: curl x\nsend was: false\nsend is now: true"},
	} {
		a, _ := parseSchedule(c.before)
		b, _ := parseSchedule(c.after)
		if got := scheduleChanges(a, b); got != c.want {
			t.Errorf("%q, want %q", got, c.want)
		}
	}
}

func TestSummary(t *testing.T) {
	jobs, err := parseSchedule("# no jobs" + summaryJob("08:30"))
	if err != nil || len(jobs) != 1 || jobs[0].Cron != "30 8 * * *" || jobs[0].Prompt != summaryPrompt || !jobs[0].Send {
		t.Errorf("%+v %v", jobs, err)
	}
	if summaryJob("") != "" {
		t.Error("a summary nobody wants")
	}
}

func TestRelease(t *testing.T) {
	for _, c := range []struct{ summary, made, want string }{
		{"07:00", "2027-01-04 12:00", "2027-01-04 12:00"}, // not quiet
		{"07:00", "2027-01-04 23:00", "2027-01-05 07:00"},
		{"07:00", "2027-01-05 06:59", "2027-01-05 07:00"},
		{"09:00", "2027-01-04 23:00", "2027-01-05 09:00"},
		{"09:00", "2027-01-05 08:00", "2027-01-05 08:00"},
		{"06:30", "2027-01-05 06:45", "2027-01-05 07:00"}, // summary in quiet hours
		{"", "2027-01-04 23:00", "2027-01-05 07:00"},
	} {
		if got := release(managerConfig{Quiet: "22:00-07:00", Summary: c.summary}, at(c.made)); !got.Equal(at(c.want)) {
			t.Errorf("%+v: %s", c, got)
		}
	}
}

func TestTurns(t *testing.T) {
	old := turnDir
	turnDir = t.TempDir()
	defer func() { turnDir = old }()
	workers := 2
	hook := func(event, id string) error {
		return workerHook(event, strings.NewReader(`{"agent_id":"`+id+`","tool_use_id":"`+id+`"}`), workers)
	}
	// Many at the same moment: only as many as allowed get through.
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed := 0
	for i := range 20 {
		wg.Go(func() {
			if hook("ask", fmt.Sprint("call", i)) == nil {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if allowed != 2 {
		t.Fatalf("%d got through", allowed)
	}
	if err := errors.Join(hook("start", "a"), hook("start", "b")); err != nil || turnsTaken() != 2 {
		t.Fatal(err, turnsTaken())
	}

	started := make(chan func())
	job := func() {
		done, err := jobTurn(context.Background(), workers)
		if err != nil {
			t.Error(err)
		}
		started <- done
	}
	go job()
	select {
	case <-started:
		t.Fatal("the job didn't wait for a free turn")
	case <-time.After(300 * time.Millisecond):
	}
	if err := hook("stop", "a"); err != nil {
		t.Error(err)
	}
	if err := hook("stop", "a"); err != nil {
		t.Error("a second stop would keep the worker running:", err)
	}
	done := <-started // next to worker b
	if hook("ask", "c") == nil {
		t.Error("a worker, a job and another worker with workers = 2")
	}
	done()
	if err := hook("ask", "c"); err != nil {
		t.Error("refused after the job:", err)
	}

	past := time.Now().Add(-2 * time.Hour)
	os.Chtimes(turnDir+"/worker-b", past, past)
	os.Chtimes(turnDir+"/asked-c", past, past)
	if turnsTaken() != 0 {
		t.Error("a lost worker counts forever")
	}
	if hook("start", "../x") == nil {
		t.Error("accepted a path")
	}
	if !json.Valid([]byte(workerHooks)) {
		t.Error("bad hooks")
	}
}

func TestSuggestWorkers(t *testing.T) {
	for _, c := range []struct {
		gb, promised float64
		cpus, want   int
	}{
		{7.6, 0, 8, 1}, {3.8, 0, 2, 1}, {0, 0, 1, 1}, {15.5, 0, 8, 3}, {15.5, 3, 8, 1}, {31, 0, 16, 4}, {31, 0, 4, 2}, {125, 0, 64, 4}, {31, 20, 16, 1},
	} {
		if got := suggestWorkers(c.gb, c.promised, c.cpus); got != c.want {
			t.Errorf("%+v: %d", c, got)
		}
	}
	if gigabytes("3g") != 3 || gigabytes("2048m") != 2 {
		t.Error("memory sizes")
	}
}

func TestScripts(t *testing.T) {
	d := t.TempDir()
	g := &gate{work: d + "/work", state: d + "/state"}
	os.MkdirAll(d+"/state/queue", 0o700)
	write(t, d+"/secret", "s3cret")
	step := func(want, accepted string) {
		t.Helper()
		if err := g.watchScripts(); err != nil {
			t.Fatal(err)
		}
		told := ""
		list, _ := filepath.Glob(d + "/state/queue/*.txt")
		for _, l := range list {
			b, _ := os.ReadFile(l)
			told += string(b)
			os.Remove(l)
		}
		b, _ := os.ReadFile(d + "/state/accepted/checks/ci.sh")
		if strings.TrimSpace(told) != want || string(b) != accepted {
			t.Errorf("told %q, accepted %q", told, b)
		}
	}
	step("", "")
	write(t, d+"/work/checks/ci.sh", "one")
	step("New script checks/ci.sh:\none", "one")
	step("", "one")
	write(t, d+"/work/checks/ci.sh", "two")
	step("Changed script checks/ci.sh:\ntwo", "two")
	os.Remove(d + "/work/checks/ci.sh")
	os.Symlink(d+"/secret", d+"/work/checks/ci.sh")
	step("Removed script checks/ci.sh", "")
}

func testJobs(t *testing.T) jobState {
	s := jobStateIn(t.TempDir())
	for _, d := range []string{s.work, s.requests, s.paused, s.accepted} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestJobRuns(t *testing.T) {
	s := testJobs(t)
	results := func() string {
		out := ""
		for _, r := range s.runs("a", 10) {
			out += r.Result + " "
		}
		return out
	}
	// Started in the past, because a name has the time in seconds.
	write(t, s.work+"/logs/a/20270104-070000-ok.log", "old")
	write(t, s.work+"/logs/a/notes.log", "not a run")
	r, err := s.startRun("a")
	if err != nil {
		t.Fatal(err)
	}
	r.WriteString("hello")
	if got := results(); got != "running ok " && got != "ok running " {
		t.Error(got)
	}
	if out, err := r.finish(true); out != "hello" || err != nil {
		t.Error(out, err)
	}
	log := filepath.Base(r.name(runOK))
	if out, err := s.log("a", log); out != "hello" || err != nil {
		t.Error(out, err)
	}
	if _, err := s.log("a", "../../secret"); err == nil {
		t.Error("read outside the logs")
	}
	os.RemoveAll(s.work + "/logs/a")
	s.startRun("a")
	s.endInterrupted()
	if got := results(); got != "failed " {
		t.Error("after a stop:", got)
	}
	for i := range keepRuns + 5 {
		write(t, fmt.Sprintf("%s/logs/a/20200101-0000%02d-ok.log", s.work, i), "")
	}
	r, _ = s.startRun("a")
	r.finish(false)
	if got := len(s.runs("a", 999)); got != keepRuns {
		t.Error("kept", got)
	}
}

func TestScheduler(t *testing.T) {
	state := testJobs(t)
	s := &scheduler{state: state, next: map[string]time.Time{}, queue: make(chan job, 9)}
	s.tick(at("2027-01-04 06:00")) // the gate hasn't accepted one yet
	if err := state.accept("[[job]]\nname=\"a\"\ncron=\"0 7 * * *\"\nprompt=\"p\"\n"); err != nil {
		t.Fatal(err)
	}
	runs := func(now string, want int) {
		t.Helper()
		s.tick(at(now))
		if len(s.queue) != want {
			t.Errorf("%s: %d jobs, want %d", now, len(s.queue), want)
		}
		for len(s.queue) > 0 {
			s.waiting.remove((<-s.queue).Name)
		}
	}
	runs("2027-01-04 06:59", 0)
	runs("2027-01-04 07:00", 1)
	runs("2027-01-04 07:01", 0)
	runs("2027-01-05 07:00", 1)
	state.request("a")
	runs("2027-01-05 08:00", 1)
	runs("2027-01-05 08:01", 0)
	state.pause("a")
	runs("2027-01-06 07:00", 0)
	state.request("a")
	runs("2027-01-06 08:00", 1)
	state.resume("a")
	s.waiting.add("a")
	runs("2027-01-07 07:00", 0) // the previous run isn't done
	state.request("a")
	runs("2027-01-07 07:01", 0)
	s.waiting.remove("a")
	runs("2027-01-07 07:02", 1) // what was asked during that run
	runs("2027-01-07 07:03", 0)
}

func TestQueueReportsOnce(t *testing.T) {
	var got []string
	s := &scheduler{queue: make(chan job, 9), notify: func(m string) { got = append(got, m) }}
	s.run = func(_ context.Context, j job) (string, error) {
		if j.Prompt == "fail" {
			return "", errors.New("boom")
		}
		return "answer", nil
	}
	for _, j := range []job{{Name: "a", Prompt: "fail"}, {Name: "a", Prompt: "fail"}, {Name: "a"}, {Name: "a", Send: true}} {
		s.queue <- j
	}
	close(s.queue)
	s.runQueue(context.Background())
	if !slices.Equal(got, []string{`Job "a" failed: boom`, "answer"}) {
		t.Errorf("%q", got)
	}
}

func TestStoppingIsNotAFailure(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	s := &scheduler{queue: make(chan job, 9), notify: func(m string) { t.Error("told the user:", m) }}
	ran := 0
	s.run = func(context.Context, job) (string, error) { ran++; stop(); return "", errors.New("killed") }
	s.queue <- job{Name: "a"}
	s.queue <- job{Name: "b"}
	close(s.queue)
	s.runQueue(ctx)
	if ran != 1 {
		t.Error("started another job while stopping")
	}
}

func TestUpdateRefreshesUnits(t *testing.T) {
	h := setHome(t)
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	// At a restart, record whether the quadlet is already the new one.
	write(t, bin+"/systemctl", "#!/bin/sh\ncase \"$2\" in\nshow) case \"$*\" in *off*) echo inactive;; *) echo active;; esac;;\nrestart) grep -q /home/claude/.claude/settings.json: "+h+"/.config/containers/systemd/$3.container && s=new; echo \"$3 $s\" >> "+h+"/log;;\nesac\n")
	write(t, bin+"/podman", "#!/bin/sh\n")
	os.Chmod(bin+"/systemctl", 0o700)
	os.Chmod(bin+"/podman", 0o700)
	for _, m := range []manager{"on", "off", "bad", "never"} {
		if err := m.createFiles(nil, false, 1); err != nil {
			t.Fatal(err)
		}
		if m != "never" {
			write(t, quadletFile(m.container()), "old")
		}
	}
	write(t, manager("bad").path("config", "manager.toml"), "typo=1")
	restarts := func(newImage bool) string {
		os.Remove(h + "/log")
		if err := refreshUnits(newImage); err == nil || !strings.Contains(err.Error(), "bad was not restarted") {
			t.Error(err)
		}
		b, _ := os.ReadFile(h + "/log")
		return string(b)
	}
	if got := restarts(false); got != "ccs-on-gate \nccs-on new\n" {
		t.Errorf("%q", got)
	}
	if b, _ := os.ReadFile(quadletFile("ccs-off")); string(b) == "old" {
		t.Error("a stopped manager would boot with the old quadlet")
	}
	if _, err := os.Stat(quadletFile("ccs-never")); err == nil {
		t.Error("made a quadlet for a manager that was never started")
	}
	if got := restarts(false); got != "" {
		t.Errorf("restarted without a reason: %q", got)
	}
	if got := restarts(true); got != "ccs-on-gate \nccs-on new\n" {
		t.Errorf("new image: %q", got)
	}
}

func TestRunJob(t *testing.T) {
	bin, state := t.TempDir(), testJobs(t)
	work, accepted := state.work, state.accepted
	old := turnDir
	turnDir = t.TempDir()
	defer func() { turnDir = old }()
	write(t, bin+"/claude", "#!/bin/sh\ncat\necho \"token=$TELEGRAM_BOT_TOKEN\"\n[ ! -e fail ]\n")
	os.Chmod(bin+"/claude", 0o700)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("TELEGRAM_BOT_TOKEN", "secret")
	run := func(j job) (string, error) { j.Name = "a"; return runJob(context.Background(), state, 1, j) }
	if out, err := run(job{Prompt: "hi"}); err != nil || out != "hitoken=\n" {
		t.Errorf("%q %v", out, err)
	}
	if out, err := run(job{Prompt: "hi", Check: "true"}); err != nil || out != "" {
		t.Errorf("ran without a reason: %q %v", out, err)
	}
	if out, err := run(job{Prompt: "hi", Check: "echo news"}); err != nil || !strings.Contains(out, "news") {
		t.Errorf("%q %v", out, err)
	}
	if out, err := run(job{Prompt: "hi", Check: "echo old | grep new"}); err != nil || out != "" {
		t.Errorf("no match is not a failure: %q %v", out, err)
	}
	for _, bad := range []string{"exit 3", "echo broken >&2; exit 1"} {
		if _, err := run(job{Prompt: "hi", Check: bad}); err == nil {
			t.Error("a failed check was ignored:", bad)
		}
	}
	write(t, accepted+"/checks/a.sh", "echo reported")
	write(t, work+"/checks/a.sh", "echo unreported")
	if out, err := run(job{Prompt: "hi", Check: "bash ./checks/a.sh"}); err != nil || !strings.Contains(out, "\nreported") {
		t.Errorf("%q %v", out, err)
	}
	write(t, work+"/fail", "")
	if _, err := run(job{Prompt: "why"}); err == nil || !strings.Contains(err.Error(), "why") {
		t.Error(err)
	}
	if l, _ := filepath.Glob(work + "/logs/a/*-failed.log"); len(l) != 1 {
		t.Error("no failed log")
	}
}

func TestGate(t *testing.T) {
	d := t.TempDir()
	conf := d + "/manager.toml"
	write(t, conf, "quiet = \"22:00-07:00\"\ntelegram = true\nallow = [\"a.com\"]")
	var sent []string
	rules, err := newGateRules(conf, d+"/state/accepted/manager.toml")
	if err != nil {
		t.Fatal(err)
	}
	g := &gate{rules: rules, work: d + "/work", state: d + "/state", outbox: d + "/outbox",
		send: func(s string) (string, error) { sent = append(sent, s); return "", nil }}
	for _, x := range []string{g.work, g.state + "/queue", g.state + "/accepted", g.outbox} {
		os.MkdirAll(x, 0o700)
	}
	allowed := func(h string) bool {
		return slices.ContainsFunc(g.rules.rules(), func(r rule) bool { return r.match(h, 443) })
	}
	if !allowed("a.com") || !allowed("api.telegram.org") || !allowed("github.com") || allowed("b.com") {
		t.Error("wrong rules")
	}
	write(t, conf, "broken")
	if !allowed("a.com") || allowed("b.com") {
		t.Error("lost the last good rules")
	}
	// Also when the gate restarts with the broken file.
	if g.rules, err = newGateRules(conf, d+"/state/accepted/manager.toml"); err != nil || !allowed("a.com") || g.rules.config().Quiet == "" {
		t.Error("lost the last good rules after a restart", err)
	}
	if _, err := newGateRules(conf, d+"/nothing"); err == nil {
		t.Error("started without any good settings")
	}

	step := func(now string) {
		t.Helper()
		if err := errors.Join(g.watchSchedule(), g.deliver(at(now))); err != nil {
			t.Fatal(err)
		}
	}
	step("2027-01-04 12:00") // the first schedule is not a change
	write(t, g.work+"/schedule.toml", "[[job]]\nname=\"evil\"\ncron=\"* * * * *\"\nprompt=\"p\"")
	write(t, d+"/private", "host secret")
	os.Symlink(d+"/private", g.outbox+"/1.txt")
	os.Symlink("../private", g.outbox+"/2.txt")
	os.MkdirAll(g.outbox+"/3.txt/x", 0o700)
	write(t, g.outbox+"/4.txt", "hello")
	write(t, g.outbox+"/.5.txt", "unfinished")
	step("2027-01-04 23:00")
	if len(sent) != 0 {
		t.Error("sent in quiet hours", sent)
	}
	step("2027-01-05 07:00")
	if len(sent) != 1 || !strings.Contains(sent[0], `New job "evil"`) || !strings.HasSuffix(sent[0], "\n\nhello") {
		t.Errorf("%q", sent)
	}
	if l, _ := os.ReadDir(g.outbox); len(l) != 1 {
		t.Error("left over:", l)
	}
	write(t, g.outbox+"/6.txt", "later\n")
	g.send = func(s string) (string, error) { return strings.TrimSpace(s), errors.New("offline") }
	if g.deliver(at("2027-01-05 12:00")) == nil {
		t.Error("hid an error")
	}
	if _, err := os.Stat(g.outbox + "/6.txt"); err != nil {
		t.Error("lost a message")
	}

	// A message that got through halfway continues where it stopped.
	g.send = func(s string) (string, error) { return "rest", errors.New("offline") }
	g.deliver(at("2027-01-05 12:00"))
	sent = nil
	g.send = func(s string) (string, error) { sent = append(sent, s); return "", nil }
	step("2027-01-05 12:01")
	if !slices.Equal(sent, []string{"rest"}) {
		t.Errorf("%q", sent)
	}
}

func TestGateAcceptsSchedule(t *testing.T) {
	d := t.TempDir()
	write(t, d+"/manager.toml", "")
	rules, err := newGateRules(d+"/manager.toml", d+"/accepted/manager.toml")
	if err != nil {
		t.Fatal(err)
	}
	g := &gate{rules: rules, work: d, state: d}
	os.MkdirAll(d+"/queue", 0o700)
	os.MkdirAll(d+"/accepted", 0o700)
	one := "[[job]]\nname=\"a\"\ncron=\"0 7 * * *\"\nprompt=\"p\"\n"
	file := d + "/schedule.toml"
	for i, c := range []struct {
		do             func()
		told, accepted string
	}{
		{func() { write(t, file, one) }, "", one},
		{func() { write(t, file, "broken") }, "last good schedule stays", one},
		{func() {}, "", one}, // told once
		{func() { write(t, file, one) }, "", one},
		{func() { os.Remove(file) }, `Removed job "a"`, ""},
		{func() { write(t, file, one) }, `New job "a"`, one},
	} {
		c.do()
		if err := g.watchSchedule(); err != nil {
			t.Fatal(i, err)
		}
		told := ""
		list, _ := filepath.Glob(d + "/queue/*.txt")
		for _, l := range list {
			b, _ := os.ReadFile(l)
			told += string(b)
			os.Remove(l)
		}
		b, _ := os.ReadFile(d + "/accepted/schedule.toml")
		if why := (jobState{accepted: d + "/accepted"}).rejection(); (i == 1 || i == 2) != (why != "") {
			t.Errorf("step %d: the dashboard would say %q", i, why)
		}
		if (c.told == "") != (told == "") || !strings.Contains(told, c.told) || string(b) != c.accepted {
			t.Errorf("step %d: told %q, accepted %q", i, told, b)
		}
	}
}

func TestClone(t *testing.T) {
	d := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", "--bare", d+"/remote/me/app.git").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	root := d + "/projects"
	write(t, root+"/.cloning/half", "") // left by an interrupted clone
	var told []string
	clone := func() {
		cloneProjects(root, d+"/remote/", []string{"me/none", "me/app"}, func(s string) { told = append(told, s) })
	}
	clone()
	if _, err := os.Stat(root + "/me/app/.git"); err != nil || len(told) != 1 || !strings.Contains(told[0], "me/none") {
		t.Error(err, told)
	}
	if _, err := os.Stat(root + "/me/none"); err == nil {
		t.Error("a failed clone left a folder")
	}
	write(t, root+"/me/app/mine", "")
	clone()
	if _, err := os.Stat(root + "/me/app/mine"); err != nil {
		t.Error("cloned over existing work")
	}
}

func TestStopped(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	for state, want := range map[string]bool{"inactive": true, "failed": true, "active": false, "activating": false, "": false} {
		write(t, bin+"/systemctl", "#!/bin/sh\necho "+state+"\n")
		os.Chmod(bin+"/systemctl", 0o700)
		if stopped("x") != want {
			t.Errorf("%q", state)
		}
	}
}

func TestTelegram(t *testing.T) {
	var texts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(string(b), "BAD"):
			http.Error(w, "never", 400)
		case strings.Contains(string(b), "LATER"):
			http.Error(w, "slow down", 429)
		case strings.HasSuffix(r.URL.Path, "/getUpdates") && strings.Contains(string(b), `"offset":0`):
			io.WriteString(w, `{"ok":true,"result":[
				{"update_id":1,"message":{"text":"000000","from":{"id":66},"chat":{"type":"private"}}},
				{"update_id":2,"message":{"text":"123456","from":{"id":66},"chat":{"type":"group"}}},
				{"update_id":3,"message":{"text":" 123456 ","from":{"id":7},"chat":{"type":"private"}}}]}`)
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			texts = append(texts, string(b))
			io.WriteString(w, `{"ok":true,"result":{}}`)
		default:
			io.WriteString(w, `{"ok":true,"result":[]}`)
		}
	}))
	old := telegramAPI
	telegramAPI = srv.URL
	defer func() { telegramAPI = old }()
	if id, err := waitForCode("tok", "123456", time.Now().Add(time.Minute)); id != 7 || err != nil {
		t.Error(id, err)
	}
	pad := func(s string) string { return s + strings.Repeat("é", 2000-len(s)) }
	for _, c := range []struct {
		text, rest string
		parts      int
	}{
		{strings.Repeat("é", 4500), "", 3},
		{pad("a") + strings.Repeat(" ", 2000) + "b", "", 2}, // no empty part
		{pad("a") + pad("BAD") + "b", "", 2},
		{pad("a") + pad("LATER") + "b", pad("LATER") + "b", 1},
	} {
		texts = nil
		rest, err := sendTelegram("tok", "7", c.text)
		if rest != c.rest || (err != nil) != (c.rest != "") || len(texts) != c.parts {
			t.Errorf("%.9q: %d parts, rest %.9q, %v", c.text, len(texts), rest, err)
		}
	}
	srv.Close()
	if _, err := sendTelegram("SECRET", "7", "x"); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Error("the token is in the error:", err)
	}
}

func TestDashboard(t *testing.T) {
	d := t.TempDir()
	write(t, d+"/home/work/tasks.md", "<script>alert(1)</script>")
	write(t, d+"/home/schedule/schedule.toml", "[[job]]\nname=\"a\"\ncron=\"0 7 * * *\"\nprompt=\"p\"\n")
	write(t, d+"/home/work/logs/a/20270104-070000-ok.log", "fine")
	write(t, d+"/home/work/"+heartbeat, "")
	write(t, d+"/secret", "s3cret")
	os.Symlink(d+"/secret", d+"/home/work/notes.md")
	os.Symlink(d+"/secret", d+"/home/work/logs/a/20270104-080000-ok.log")
	os.Mkdir(d+"/home/requests", 0o700)
	os.Mkdir(d+"/home/paused", 0o700)
	h := newDashboard(d, []string{"box.ts.net"}).handler()
	do := func(method, path string, head ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://localhost:8470"+path, nil)
		for i := 0; i < len(head); i += 2 {
			if head[i] == "Host" {
				r.Host = head[i+1]
			}
			r.Header.Set(head[i], head[i+1])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	page := do("GET", "/")
	body := page.Body.String()
	if page.Code != 200 || strings.Contains(body, "<script>") || strings.Contains(body, "s3cret") || !strings.Contains(body, ">running<") || !strings.Contains(body, "/log/home/a/20270104-070000-ok.log") {
		t.Error(page.Code, body)
	}
	if w := do("GET", "/log/home/a/20270104-070000-ok.log"); w.Body.String() != "fine" {
		t.Error(w.Code)
	}
	if w := do("GET", "/log/home/a/20270104-080000-ok.log"); w.Code != 404 {
		t.Error("followed a link out of the folder")
	}
	if do("GET", "/", "Host", "evil.com").Code != 403 || do("GET", "/", "Host", "box.ts.net").Code != 200 {
		t.Error("host check")
	}
	if do("POST", "/job/home/a/run", "Sec-Fetch-Site", "cross-site").Code != 403 {
		t.Error("another site pressed a button")
	}
	has := func(f string) bool { _, err := os.Stat(d + "/home/" + f); return err == nil }
	for _, c := range []struct {
		action, file string
		want         bool
	}{{"run", "requests/a", true}, {"pause", "paused/a", true}, {"pause", "paused/a", true}, {"resume", "paused/a", false}} {
		if w := do("POST", "/job/home/a/"+c.action); w.Code != 303 || has(c.file) != c.want {
			t.Error(c.action, w.Code)
		}
	}
	// The button reaches the scheduler.
	sch := &scheduler{state: jobStateIn(d + "/home"), next: map[string]time.Time{}, queue: make(chan job, 9)}
	if sch.tick(at("2027-01-04 08:00")); len(sch.queue) != 1 {
		t.Error("the scheduler didn't see the request")
	}
	if do("POST", "/job/nobody/a/run").Code != 404 || do("POST", "/job/home/a/delete").Code != 404 || do("GET", "/job/home/a/run").Code == 303 {
		t.Error("accepted a bad request")
	}
}

func TestLiveArgs(t *testing.T) {
	got := strings.Join(liveArgs("home", &managerConfig{Telegram: true, RemoteControl: true}, true), " ")
	if got != "--agent manager --setting-sources user --settings "+workerHooks+" --disallowedTools SendMessage --remote-control home --channels plugin:telegram@claude-plugins-official --continue" {
		t.Error(got)
	}
	// Off must also stop Claude Code from turning it on by itself.
	args := liveArgs("home", &managerConfig{}, false)
	var settings struct {
		RemoteControlAtStartup *bool
		Hooks                  map[string]any
	}
	if err := json.Unmarshal([]byte(args[slices.Index(args, "--settings")+1]), &settings); err != nil {
		t.Fatal(err)
	}
	if p := settings.RemoteControlAtStartup; p == nil || *p || len(settings.Hooks) != 3 || slices.Contains(args, "--remote-control") {
		t.Error(args)
	}
}

func TestSetupKeepsItsOldName(t *testing.T) {
	for _, name := range []string{"setup", "manage"} {
		if s, err := parseSession([]string{name}, "/p"); err != nil || s.dir != "" || len(s.args) != 0 {
			t.Errorf("%s: %+v %v", name, s, err)
		}
	}
}

func TestManagerAllow(t *testing.T) {
	setHome(t)
	m := manager("work")
	if err := m.createFiles([]string{"me/app"}, true, 2); err != nil {
		t.Fatal(err)
	}
	file := m.path("config", "manager.toml")
	before, _ := os.ReadFile(file)
	list := func() string { c, err := m.config(); return fmt.Sprint(c.Allow, err) }
	if err := m.allowCmd([]string{"vault.lan:443", "https://a.example.com/mcp", "vault.lan:443"}); err != nil || list() != "[vault.lan:443 a.example.com] <nil>" {
		t.Error(err, list())
	}
	if b, _ := os.ReadFile(file); !strings.Contains(string(b), "# extra domains") {
		t.Errorf("lost a comment\n%s", b)
	}
	if err := m.allowCmd([]string{"bad domain"}); err == nil {
		t.Error("accepted a bad domain")
	}
	if err := m.allowCmd([]string{"--remove", "other.com"}); err == nil {
		t.Error("removed what wasn't there")
	}
	if err := m.allowCmd([]string{"--remove", "vault.lan:443", "a.example.com"}); err != nil {
		t.Error(err)
	}
	if b, _ := os.ReadFile(file); string(b) != string(before) {
		t.Errorf("changed something else\n%s", b)
	}
}

func TestOnHost(t *testing.T) {
	bin := t.TempDir()
	write(t, bin+"/ssh", "#!/bin/sh\n[ \"$1 $2 $3\" = '-T -- laptop' ] && printf '%s' \"$4\" > "+bin+"/line\n")
	os.Chmod(bin+"/ssh", 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	args := []string{"shell", "home", "echo", `a 'b' $HOME \ "c"`, "", "*"}
	if err := managerCmd(append([]string{"--host", "laptop"}, args...)); err != nil {
		t.Fatal(err)
	}
	line, _ := os.ReadFile(bin + "/line")
	rest, ok := strings.CutPrefix(string(line), "~/.local/bin/ccs manager ")
	if !ok {
		t.Fatal(string(line))
	}
	for _, sh := range []string{"bash", "fish"} {
		if _, err := exec.LookPath(sh); err != nil {
			continue
		}
		out, err := exec.Command(sh, "-c", `printf '%s\n' `+rest).Output()
		if want := strings.Join(args, "\n") + "\n"; err != nil || string(out) != want {
			t.Errorf("%s: %q, want %q %v", sh, out, want, err)
		}
	}
	os.Remove(bin + "/line")
	if err := managerCmd([]string{"--host=laptop", "list"}); err != nil {
		t.Error(err)
	}
	if line, _ := os.ReadFile(bin + "/line"); string(line) != "~/.local/bin/ccs manager 'list'" {
		t.Errorf("--host=: %q", line)
	}
	for _, args := range [][]string{{"--host", "laptop"}, {"--host=laptop"}} {
		if managerCmd(args) == nil {
			t.Error("no command", args)
		}
	}
}

func TestManagersDir(t *testing.T) {
	h := setHome(t)
	if got := managersDir(); got != h+"/.local/share/ccs-managers" {
		t.Error(got)
	}
	write(t, configFile(), `managers_dir = "~/ssd/managers"`)
	if got := manager("home").path("work"); got != h+"/ssd/managers/home/work" {
		t.Error(got)
	}
	os.MkdirAll(stateDir(), 0o700)
	os.Symlink(stateDir(), h+"/link")
	for _, bad := range []string{"managers", "/a:b", "~", "~/.local/share/ccs/managers", "~/.local/share", "~/.config/ccs/m", "~/link"} {
		if _, err := decodeConfig(fmt.Sprintf("managers_dir = %q", bad)); err == nil {
			t.Error("accepted", bad)
		}
	}

	bin := t.TempDir()
	write(t, bin+"/systemctl", "#!/bin/sh\n")
	os.Chmod(bin+"/systemctl", 0o755)
	t.Setenv("PATH", bin)
	t.Setenv("XDG_DATA_HOME", h+"/50% data")
	if err := installUpdateTimer(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(h + "/.config/systemd/user/ccs-update.service")
	if !strings.Contains(string(b), `Environment="XDG_DATA_HOME=`+h+`/50%% data"`) || strings.Contains(string(b), "XDG_CACHE_HOME") {
		t.Errorf("%s", b)
	}
}

// A failed build must leave the quadlet, and so the running version, alone.
func TestManagerPackages(t *testing.T) {
	setHome(t)
	bin := t.TempDir()
	write(t, bin+"/podman", `#!/bin/sh
echo "$@" >> `+bin+`/log
case "$1 $2" in
"image inspect") echo base1 ;;
"image exists") exit 1 ;;
"build -t") cat "$4/Containerfile" >> `+bin+`/log; [ ! -e `+bin+`/fail ] ;;
"images --filter") echo localhost/ccs-project:old; sed -n 's/^Image=//p' "$XDG_CONFIG_HOME"/containers/systemd/ccs-work.container ;;
esac
`)
	write(t, bin+"/systemctl", "#!/bin/sh\n")
	os.Chmod(bin+"/podman", 0o755)
	os.Chmod(bin+"/systemctl", 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("XDG_CONFIG_HOME", bin+"/config")

	m := manager("work")
	if err := m.createFiles(nil, false, 1); err != nil {
		t.Fatal(err)
	}
	unit := func() string { b, _ := os.ReadFile(quadletFile(m.container())); return string(b) }
	set := func(packages string) {
		b, _ := os.ReadFile(m.path("config", "manager.toml"))
		write(t, m.path("config", "manager.toml"), strings.Replace(string(b), "packages = []", packages, 1))
	}
	if _, err := m.writeUnits(); err != nil || !strings.Contains(unit(), "Image="+managerImage+"\n") {
		t.Fatal(err, unit())
	}
	set(`packages = ["libpq-dev"]`)
	before := unit()
	write(t, bin+"/fail", "")
	if _, err := m.writeUnits(); err == nil || unit() != before {
		t.Error("changed the quadlet after a failed build", err)
	}
	os.Remove(bin + "/fail")
	if changed, err := m.writeUnits(); err != nil || !changed || !strings.Contains(unit(), "Image=localhost/ccs-project:") {
		t.Error(changed, err, unit())
	}
	if b, _ := os.ReadFile(quadletFile(m.gate())); !strings.Contains(string(b), "Image="+managerImage+"\n") {
		t.Error("the gate needs no packages")
	}
	pruneManagerImages()
	log, _ := os.ReadFile(bin + "/log")
	if !strings.Contains(string(log), "FROM base1\n") || !strings.Contains(string(log), "recommends libpq-dev ") || strings.Count(string(log), "rmi ") != 1 || !strings.Contains(string(log), "rmi localhost/ccs-project:old\n") {
		t.Errorf("%s", log)
	}
}
