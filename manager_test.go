package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	if err := m.createFiles([]string{"me/app"}, true); err != nil {
		t.Fatal(err)
	}
	c, err := m.config()
	if err != nil || !slices.Equal(c.Projects, []string{"me/app"}) || !c.Telegram || c.Memory != "3g" {
		t.Fatalf("%+v %v", c, err)
	}
	b, _ := os.ReadFile(m.path("work", "schedule.toml"))
	if jobs, err := parseSchedule(string(b)); err != nil || len(jobs) != 1 || !jobs[0].Send {
		t.Errorf("%+v %v", jobs, err)
	}
	if b, _ := os.ReadFile(m.path("claude", "settings.json")); !json.Valid(b) {
		t.Error("bad settings.json")
	}
	if !slices.Equal(managers(), []manager{m}) {
		t.Error(managers())
	}
	write(t, m.path("work", "tasks.md"), "mine")
	m.createFiles(nil, true)
	if b, _ := os.ReadFile(m.path("work", "tasks.md")); string(b) != "mine" {
		t.Error("overwrote a file")
	}
	// A one-off session must not be able to open a manager's login.
	if checkDir(m.path("claude")) == nil || checkDir(managersDir()) == nil {
		t.Error("ccs can open a manager's folder")
	}
	for _, bad := range []string{`projects = ["../x"]`, `projects = ["a/.."]`, `projects = ["-x/y"]`, `allow = ["a b"]`, `quiet = "x"`, `memory = "3g --privileged"`, `typo = 1`} {
		write(t, m.path("config", "manager.toml"), bad)
		if _, err := m.config(); err == nil {
			t.Error("accepted", bad)
		}
	}
}

func TestManagerUnits(t *testing.T) {
	setHome(t)
	m := manager("work")
	secrets := []secret{{env: "GH_TOKEN", id: "ccs.m.work.GH_TOKEN"}, {env: "SLACK_WEBHOOK_URL", id: "ccs.m.work.SLACK_WEBHOOK_URL"}, {env: "TELEGRAM_BOT_TOKEN", id: "ccs.m.work.TELEGRAM_BOT_TOKEN"}}
	c := &managerConfig{Memory: "3g", Telegram: true}
	claude := quadlet("x", "", "", "manager", m.options(c, secrets, false))
	gate := quadlet("x", "", "", "gate", m.gateOptions(secrets))
	for _, want := range []string{"Network=none\n", "DropCapability=all\n", "NoNewPrivileges=true\n", "/config:/manager:ro\n", "/sock:/run/ccs:ro\n",
		"/claude/settings.json:/home/claude/.claude/settings.json:ro\n", "/claude/agents:/home/claude/.claude/agents:ro\n", "/claude/plugins:/home/claude/.claude/plugins:ro\n",
		"/telegram.json:/telegram/access.json:ro\n", "Secret=ccs.m.work.GH_TOKEN,type=env,target=GH_TOKEN\n", "--memory=3g\n"} {
		if !strings.Contains(claude, want) {
			t.Errorf("missing %q in\n%s", want, claude)
		}
	}
	if strings.Contains(claude, "SLACK") || strings.Contains(claude, ":/gate") {
		t.Error("Claude can reach what belongs to the gate")
	}
	if strings.Contains(gate, "GH_TOKEN") || strings.Contains(gate, "/claude") || strings.Contains(gate, "Network=none") || !strings.Contains(gate, "/work:/work:ro\n") {
		t.Error(gate)
	}
	setup := quadlet("x", "", "", "", m.options(c, secrets, true))
	if strings.Contains(setup, "settings.json") || !strings.Contains(setup, "Network=none") {
		t.Error(setup)
	}
	if s := quadlet("x", "", "", "", []option{{quadlet: "Volume=/a%h:/b"}}); !strings.Contains(s, "Volume=/a%%h:/b") {
		t.Error("systemd would expand %h")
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
		{one, "# note\n" + one, ""}, {"", one, `New job "a" (0 7 * * *): p`}, {one, "", `Removed job "a"`},
		{one, one + "check=\"curl x\"\n", "Changed job \"a\" (0 7 * * *): p\nRuns this command first: curl x"},
	} {
		if got := scheduleChanges(c.before, c.after); got != c.want {
			t.Errorf("%q, want %q", got, c.want)
		}
	}
	if got := scheduleChanges(one, "x"); !strings.Contains(got, "has an error") {
		t.Error(got)
	}
}

func TestScheduler(t *testing.T) {
	d := t.TempDir()
	s := &scheduler{work: d, requests: t.TempDir(), next: map[string]time.Time{}, queue: make(chan job, 9)}
	file := filepath.Join(d, "schedule.toml")
	write(t, file, "[[job]]\nname=\"a\"\ncron=\"0 7 * * *\"\nprompt=\"p\"\n")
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
	write(t, file, "broken")
	runs("2027-01-05 07:00", 1) // the last good schedule stays
	write(t, s.requests+"/a.run", "")
	runs("2027-01-05 08:00", 1)
	runs("2027-01-05 08:01", 0)
	write(t, s.requests+"/a.paused", "")
	runs("2027-01-06 07:00", 0)
	write(t, s.requests+"/a.run", "")
	runs("2027-01-06 08:00", 1)
	os.Remove(s.requests + "/a.paused")
	s.waiting.add("a")
	runs("2027-01-07 07:00", 0) // the previous run isn't done
}

func TestQueueReportsOnce(t *testing.T) {
	var got []string
	s := &scheduler{queue: make(chan job, 9), notify: func(m string) { got = append(got, m) }}
	s.run = func(_ context.Context, _ string, j job) (string, error) {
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

func TestRunJob(t *testing.T) {
	bin, work := t.TempDir(), t.TempDir()
	write(t, bin+"/claude", "#!/bin/sh\ncat\necho \"token=$TELEGRAM_BOT_TOKEN\"\n[ ! -e fail ]\n")
	os.Chmod(bin+"/claude", 0o700)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("TELEGRAM_BOT_TOKEN", "secret")
	run := func(j job) (string, error) { j.Name = "a"; return runJob(context.Background(), work, j) }
	if out, err := run(job{Prompt: "hi"}); err != nil || out != "hitoken=\n" {
		t.Errorf("%q %v", out, err)
	}
	if out, err := run(job{Prompt: "hi", Check: "true"}); err != nil || out != "" {
		t.Errorf("ran without a reason: %q %v", out, err)
	}
	if out, err := run(job{Prompt: "hi", Check: "echo news"}); err != nil || !strings.Contains(out, "news") {
		t.Errorf("%q %v", out, err)
	}
	if _, err := run(job{Prompt: "hi", Check: "exit 3"}); err == nil {
		t.Error("a failed check was ignored")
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
	g := &gate{rules: &gateRules{file: conf}, work: d + "/work", state: d + "/state", outbox: d + "/outbox",
		send: func(s string) error { sent = append(sent, s); return nil }}
	for _, x := range []string{g.work, g.state + "/queue", g.outbox} {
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
	if len(sent) != 2 || !strings.Contains(sent[0], `New job "evil"`) || sent[1] != "hello" {
		t.Errorf("%q", sent)
	}
	if l, _ := os.ReadDir(g.outbox); len(l) != 1 {
		t.Error("left over:", l)
	}
	write(t, g.outbox+"/6.txt", "later")
	g.send = func(string) error { return errors.New("offline") }
	if g.deliver(at("2027-01-05 12:00")) == nil {
		t.Error("hid an error")
	}
	if _, err := os.Stat(g.outbox + "/6.txt"); err != nil {
		t.Error("lost a message")
	}
}

func TestTelegram(t *testing.T) {
	var texts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		switch {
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
	if err := sendTelegram("tok", "7", strings.Repeat("é", 4500)); err != nil || len(texts) != 3 {
		t.Error(len(texts), err)
	}
	srv.Close()
	if err := sendTelegram("SECRET", "7", "x"); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Error("the token is in the error:", err)
	}
}

func TestDashboard(t *testing.T) {
	d := t.TempDir()
	write(t, d+"/home/work/tasks.md", "<script>alert(1)</script>")
	write(t, d+"/home/work/schedule.toml", "[[job]]\nname=\"a\"\ncron=\"0 7 * * *\"\nprompt=\"p\"\n")
	write(t, d+"/home/work/logs/a/20270104-070000-ok.log", "fine")
	write(t, d+"/home/work/"+heartbeat, "")
	write(t, d+"/secret", "s3cret")
	os.Symlink(d+"/secret", d+"/home/work/notes.md")
	os.Symlink(d+"/secret", d+"/home/work/logs/a/20270104-080000-ok.log")
	os.Mkdir(d+"/home/requests", 0o700)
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
	has := func(f string) bool { _, err := os.Stat(d + "/home/requests/" + f); return err == nil }
	for _, c := range []struct {
		action, file string
		want         bool
	}{{"run", "a.run", true}, {"pause", "a.paused", true}, {"pause", "a.paused", true}, {"resume", "a.paused", false}} {
		if w := do("POST", "/job/home/a/"+c.action); w.Code != 303 || has(c.file) != c.want {
			t.Error(c.action, w.Code)
		}
	}
	if do("POST", "/job/nobody/a/run").Code != 404 || do("POST", "/job/home/a/delete").Code != 404 || do("GET", "/job/home/a/run").Code == 303 {
		t.Error("accepted a bad request")
	}
}

func TestLiveArgs(t *testing.T) {
	got := strings.Join(liveArgs("home", &managerConfig{Telegram: true, RemoteControl: true}, true), " ")
	if got != "--agent manager --remote-control home --channels plugin:telegram@claude-plugins-official --continue" {
		t.Error(got)
	}
}

func TestSetupKeepsItsOldName(t *testing.T) {
	for _, name := range []string{"setup", "manage"} {
		if s, err := parseSession([]string{name}, "/p"); err != nil || s.dir != "" || len(s.args) != 0 {
			t.Errorf("%s: %+v %v", name, s, err)
		}
	}
}
