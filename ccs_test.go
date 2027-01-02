package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRules(t *testing.T) {
	for _, c := range []struct {
		rule, host string
		port       int
		want       bool
	}{
		{"example.com", "example.com", 443, true},
		{"example.com", "example.com", 80, true},
		{"example.com", "example.com", 22, false},
		{"example.com", "a.example.com", 443, false},
		{"example.com", "notexample.com", 443, false},
		{"example.com", "example.com.evil.net", 443, false},
		{"*.example.com", "a.b.example.com", 443, true},
		{"*.example.com", "example.com", 443, false},
		{"*.example.com", "evilexample.com", 443, false},
		{"db.lan:5432", "db.lan", 5432, true},
		{"db.lan:5432", "db.lan", 443, false},
	} {
		r, err := parseRule(c.rule)
		if err != nil {
			t.Fatal(err)
		}
		if got := r.match(c.host, c.port); got != c.want {
			t.Errorf("%s vs %s:%d = %v", c.rule, c.host, c.port, got)
		}
	}
	for _, bad := range []string{"", "*", "*.com", "a b", "a.com/x", "a..com", "x:0", "x:ssh", "*.*.com", "a\x1b[2J"} {
		if _, err := parseRule(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if d, err := cleanDomain("https://API.Example.com/path"); err != nil || d != "api.example.com" {
		t.Error(d, err)
	}
	if _, err := parseRules(defaultAllow); err != nil {
		t.Error(err)
	}
}

func TestPublic(t *testing.T) {
	for ip, want := range map[string]bool{
		"8.8.8.8": true, "2606:4700::1": true,
		"127.0.0.1": false, "10.0.0.1": false, "192.168.1.1": false, "172.16.0.1": false,
		"169.254.169.254": false, "100.100.1.1": false, "0.0.0.0": false, "255.255.255.255": false,
		"::1": false, "fe80::1": false, "fd00::1": false, "::ffff:127.0.0.1": false,
		"64:ff9b::7f00:1": false, "2002:7f00:1::": false, "224.0.0.1": false,
	} {
		if got := public(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s = %v", ip, got)
		}
	}
}

// proxyFor returns an HTTP client that sends everything through p.
func proxyFor(t *testing.T, p *proxy) *http.Client {
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	proxy := func(*http.Request) (*url.URL, error) { return u, nil } // also for loopback targets
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: proxy, DisableKeepAlives: true}}
}

// The unix sockets that link host and container: proxy and host port.
func TestSockets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "host") }))
	defer srv.Close()
	_, portS, _ := net.SplitHostPort(srv.Listener.Addr().String())
	port, _ := parsePort(portS)
	dir := t.TempDir()
	if err := serve(dir, &proxy{rules: func() []rule { return nil }}, []int{port}); errors.Is(err, syscall.EPERM) {
		t.Skip("unix sockets are forbidden here")
	} else if err != nil {
		t.Fatal(err)
	}
	for sock, want := range map[string]string{portS: "200 OK", "3128": "403 Forbidden"} {
		c, err := net.Dial("unix", filepath.Join(dir, sock+".sock"))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(c, "GET http://blocked.test/ HTTP/1.1\r\nHost: blocked.test\r\nConnection: close\r\n\r\n")
		if line, _ := bufio.NewReader(c).ReadString('\n'); !strings.Contains(line, want) {
			t.Errorf("%s: %q", sock, line)
		}
		c.Close()
	}
}

func TestProxy(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "%s %s", r.Host, b)
	})
	plain, tls := httptest.NewServer(h), httptest.NewTLSServer(h)
	defer plain.Close()
	defer tls.Close()
	var rules []rule
	p := &proxy{rules: func() []rule { return rules }}
	c := proxyFor(t, p)
	c.Transport.(*http.Transport).TLSClientConfig = tls.Client().Transport.(*http.Transport).TLSClientConfig

	get := func(u string) (int, string) {
		res, err := c.Post(u, "text/plain", strings.NewReader("hi"))
		if err != nil {
			return 0, err.Error()
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	pa, ta := plain.Listener.Addr().String(), tls.Listener.Addr().String()
	if code, body := get("http://" + pa); code != 403 || !strings.Contains(body, "ccs allow "+pa) {
		t.Errorf("not blocked: %d %s", code, body)
	}
	if code, body := get("https://" + ta); code != 0 || !strings.Contains(body, "Forbidden") {
		t.Errorf("CONNECT not blocked: %d %s", code, body)
	}
	if want := []string{pa, ta}; !slices.Equal(p.blocked, want) {
		t.Errorf("blocked = %q", p.blocked)
	}
	// Rules are read per connection: allowing takes effect without a restart.
	rules, _ = parseRules([]string{pa, ta})
	if code, body := get("http://" + pa); code != 200 || body != pa+" hi" {
		t.Errorf("plain: %d %s", code, body)
	}
	if code, body := get("https://" + ta); code != 200 || body != ta+" hi" {
		t.Errorf("tls: %d %s", code, body)
	}
	// Open mode still refuses private addresses.
	rules, p.open = nil, true
	if code, body := get("http://" + pa); code != 403 || !strings.Contains(body, "private") {
		t.Errorf("open mode reached loopback: %d %s", code, body)
	}
	// So does an allowed name without a port that resolves to one.
	p.open = false
	rules = []rule{{host: "localhost"}}
	if code, body := get("http://localhost"); code != 403 || !strings.Contains(body, "private") {
		t.Errorf("rebinding: %d %s", code, body)
	}
}

func TestBlockedReportIsSafe(t *testing.T) {
	p := &proxy{rules: func() []rule { return nil }}
	srv := httptest.NewServer(p)
	defer srv.Close()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(c, "CONNECT evil\x1b[2J.com:443 HTTP/1.1\r\nHost: x\r\n\r\n")
	bufio.NewReader(c).ReadString('\n')
	if len(p.blocked) != 0 {
		t.Errorf("recorded %q", p.blocked)
	}
}

func setHome(t *testing.T) string {
	h := real(t.TempDir())
	t.Setenv("HOME", h)
	for _, v := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(v, "")
	}
	return h
}

func TestConfig(t *testing.T) {
	h := setHome(t)
	app := filepath.Join(h, "code/app")
	edit := func(dir, d string, remove bool) error { return editConfig(dir, "allow", []any{d}, remove) }
	for _, e := range []error{edit("", "g.com", false), edit(app, "a.com", false), edit(app, "a.com", false),
		edit(filepath.Dir(app), "code.com", false)} {
		if e != nil {
			t.Fatal(e)
		}
	}
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := c.allowFor(filepath.Join(app, "sub")); !slices.Equal(got, []string{"a.com", "code.com", "g.com"}) {
		t.Error(got)
	}
	if got := c.allowFor(app + "2"); !slices.Equal(got, []string{"code.com", "g.com"}) {
		t.Error("sibling folder:", got)
	}
	if c.Projects["~/code/app"] == nil {
		t.Error("key not contracted")
	}
	if edit(app, "nope.com", true) == nil {
		t.Error("removed a missing domain")
	}
	if err := edit(app, "a.com", true); err != nil {
		t.Error(err)
	}
	if c, _ = loadConfig(); len(c.allowFor(app)) != 2 {
		t.Error("not removed")
	}
	os.WriteFile(configFile(), []byte("alow = []\n"), 0o600)
	if _, err := loadConfig(); err == nil {
		t.Error("typo accepted")
	}
}

func TestAccess(t *testing.T) {
	h := setHome(t)
	c, err := decodeConfig("allow = [\"g.com\", \"a b\"]\nports = [3128, 80]\n[projects.\"~/app\"]\nallow = [\"a.com\"]\nports = [70000]\n")
	if err != nil {
		t.Fatal(err)
	}
	a := c.access(h+"/app/sub", []string{"a.com", "flag.com"}, []int{80, 9000})
	show := func(list []entry) (out []string) {
		for _, e := range list {
			if e.err != nil {
				e.text = "BAD " + e.text
			}
			out = append(out, e.text)
		}
		return
	}
	if got := show(a.domains); !slices.Equal(got, []string{"BAD a b", "a.com", "flag.com", "g.com"}) {
		t.Errorf("domains: %q", got)
	}
	if got := show(a.ports); !slices.Equal(got, []string{"80", "BAD 3128", "9000", "BAD 70000"}) {
		t.Errorf("ports: %q", got)
	}
	if !slices.Equal(a.hostPorts, []int{80, 9000}) || len(a.rules) != len(defaultAllow)+3 {
		t.Errorf("%v %v", a.hostPorts, a.rules)
	}
	if a.err() == nil || (&Config{}).access(h, nil, nil).err() != nil {
		t.Error("err")
	}
	if _, err := parseSession([]string{"--port", "3128"}, "/p"); err == nil {
		t.Error("accepted ccs's own port")
	}
}

func TestLiveRulesKeepLastGood(t *testing.T) {
	app := setHome(t) + "/app"
	edit := func(d string, remove bool) {
		t.Helper()
		if err := editConfig(app, "allow", []any{d}, remove); err != nil {
			t.Fatal(err)
		}
	}
	edit("old.com", false)
	c, _ := loadConfig()
	l := &liveRules{dir: app, allow: []string{"flag.com"}, good: c.access(app, []string{"flag.com"}, nil).rules}
	want := func(when string, hosts ...string) {
		t.Helper()
		rules := l.get()
		for _, h := range []string{"old.com", "new.com", "flag.com", "github.com"} {
			ok := slices.ContainsFunc(rules, func(r rule) bool { return r.match(h, 443) })
			if ok != slices.Contains(hosts, h) {
				t.Errorf("%s: %s = %v", when, h, ok)
			}
		}
	}
	want("start", "old.com", "flag.com", "github.com")
	edit("old.com", true)
	edit("new.com", false)
	want("edited", "new.com", "flag.com", "github.com")
	if l.broken != nil {
		t.Error(l.broken)
	}
	for _, bad := range []string{"allow = [", "alow = []\n", "allow = [\"a b\"]\n"} {
		os.WriteFile(configFile(), []byte(bad), 0o600)
		l.broken = nil
		want(bad, "new.com", "flag.com", "github.com")
		if l.broken == nil {
			t.Errorf("%q not recorded", bad)
		}
	}
	os.WriteFile(configFile(), nil, 0o600)
	want("fixed", "flag.com", "github.com")
	if l.broken == nil {
		t.Error("forgot the error before the session ended")
	}
}

func TestCheckDir(t *testing.T) {
	h := setHome(t)
	for _, d := range []string{"/", "/etc", h, filepath.Dir(h), h + "/.config", h + "/.config/ccs", h + "/.local", h + "/.local/share/ccs/plugins"} {
		if checkDir(d) == nil {
			t.Error("allowed", d)
		}
	}
	if err := checkDir(h + "/code/app"); err != nil {
		t.Error(err)
	}
}

func TestStateSymlinkRefused(t *testing.T) {
	s := filepath.Join(setHome(t), "state")
	if err := prepareState(s); err != nil {
		t.Fatal(err)
	}
	os.Remove(s + "/hooks")
	os.Symlink("/etc", s+"/hooks")
	if prepareState(s) == nil {
		t.Error("accepted a symlinked shared folder")
	}
	os.Remove(s + "/hooks")
	if err := prepareState(s); err != nil {
		t.Fatal(err)
	}
	// Fails if prepareState didn't create it.
	if err := os.Remove(s + "/plugins/data"); err != nil {
		t.Fatal(err)
	}
	os.Symlink("/etc", s+"/plugins/data")
	if prepareState(s) == nil {
		t.Error("accepted a symlinked plugin data folder")
	}
}

func TestGitconfig(t *testing.T) {
	h := setHome(t)
	host, s := h+"/.gitconfig", filepath.Join(h, "state")
	t.Setenv("GIT_CONFIG_GLOBAL", host)
	os.WriteFile(host, []byte("[user]\n name = "+`A \"B\" C`+"\n email = a@b.c\n[alias]\n x = !evil\n"), 0o600)
	get := func(k string) string {
		out, _ := exec.Command("git", "config", "--file", s+"/gitconfig", "--get", k).Output()
		return strings.TrimSpace(string(out))
	}
	if err := prepareState(s); err != nil {
		t.Fatal(err)
	}
	if get("user.name") != `A "B" C` || get("user.email") != "a@b.c" || get("alias.x") != "" {
		t.Error("not seeded with just the identity")
	}
	os.WriteFile(s+"/gitconfig", []byte("[pull]\n rebase = true\n"), 0o600)
	if err := prepareState(s); err != nil || get("pull.rebase") != "true" || get("user.name") != "" {
		t.Error("overwrote an existing file", err)
	}
	key := h + "/k"
	os.WriteFile(key+".pub", []byte("ssh-ed25519 AAAA me\n"), 0o600)
	env, err := signingEnv(key)
	c := exec.Command("git", "config", "--get", "user.signingkey")
	c.Env = append(os.Environ(), env...)
	if out, _ := c.Output(); err != nil || string(out) != "key::ssh-ed25519 AAAA\n" {
		t.Errorf("signing: %q %v", out, err)
	}
}

func TestSessionArgs(t *testing.T) {
	line := func(args ...string) string {
		s, err := parseSession(args, "/p/my app")
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(s.podmanArgs(image, "/st", "/sock", "", []secret{{"T", "ccs.g.T", false}}, false, nil), " ")
	}
	normal := line("-p", "hi", "--allow", "x")
	for _, want := range []string{"--network none", "--http-proxy=false", "--cap-drop ALL", "-v /p/my app:/p/my app", ":/run/ccs:ro",
		"/st/settings.json:/home/claude/.claude/settings.json:ro", "/st/gitconfig:/home/claude/.claude/gitconfig:ro", "/st/hooks:/home/claude/.claude/hooks:ro",
		"/st/plugins:/home/claude/.claude/plugins:ro", "--tmpfs /home/claude/.claude/plugins/data:rw,",
		"--secret ccs.g.T,type=env,target=T", "--memory 8g"} {
		if !strings.Contains(normal, want) {
			t.Errorf("missing %q in %s", want, normal)
		}
	}
	if !strings.HasSuffix(normal, " claude -p hi --allow x") {
		t.Error(normal)
	}
	for _, m := range []string{line("manage"), line("plugin", "list")} {
		if strings.Contains(m, "/p/my app") || strings.Contains(m, "settings.json") || strings.Contains(m, "gitconfig") || strings.Contains(m, "--tmpfs") {
			t.Error("manage:", m)
		}
	}
	if s := line("--skip-permissions", "-c"); !strings.HasSuffix(s, " claude --dangerously-skip-permissions -c") {
		t.Error(s)
	}
	s, err := parseSession([]string{"--port=8000", "shell", "--allow", "a.com", "-c", "ls"}, "/p")
	if err != nil || !s.shell || !slices.Equal(s.ports, []int{8000}) || !slices.Equal(s.allow, []string{"a.com"}) || !slices.Equal(s.args, []string{"-c", "ls"}) {
		t.Errorf("%+v %v", s, err)
	}
}

func TestSecrets(t *testing.T) {
	all := []string{"ccs.g.A", "ccs.g.B", projectPrefix("/p") + "A", projectPrefix("/q") + "C", "other"}
	got := secretsFor("/p/sub", all)
	want := []secret{{"A", projectPrefix("/p") + "A", true}, {"B", "ccs.g.B", false}}
	if !slices.Equal(got, want) {
		t.Errorf("%+v", got)
	}
	if got := secretsFor("", all); len(got) != 2 || got[0].project {
		t.Errorf("manage: %+v", got)
	}
}

func TestEditKeepsComments(t *testing.T) {
	h := setHome(t)
	app := h + "/app"
	os.MkdirAll(configDir(), 0o700)
	const start = `# My ccs config
memory = "4g" # laptop

allow = ["g.com"] # everywhere

# Payments
[projects."~/app"]
allow = [
  # needed by the tests
  "a.com",   # why a
  "b#].com:1", # odd, but legal text
  'c.com' # no comma
]
ports = [8_000]

[projects."~/other"] # leave me
`
	// The odd entry checks the scanner; it is not a usable domain.
	os.WriteFile(configFile(), []byte(start), 0o600)
	do := func(dir, key string, v any, remove bool) {
		t.Helper()
		if err := editConfig(dir, key, []any{v}, remove); err != nil {
			t.Fatal(err)
		}
	}
	do(app, "allow", "new.com", false)
	do(app, "allow", "new.com", false) // already there: no change
	do(app, "allow", "a.com", true)
	do(app, "ports", 9009, false)
	do(app, "ports", 8000, true)
	do("", "allow", "h.com", false)
	do("", "allow", "g.com", true)
	do("", "ports", 7000, false)
	do(h+"/other", "allow", "o.com", false)
	do(h+"/third", "ports", 1, false)
	const want = `# My ccs config
memory = "4g" # laptop

allow = ["h.com"] # everywhere
ports = [7000]

# Payments
[projects."~/app"]
allow = [
  # needed by the tests
  "b#].com:1", # odd, but legal text
  'c.com', # no comma
  "new.com",
]
ports = [9009]

[projects."~/other"] # leave me
allow = ["o.com"]

[projects."~/third"]
ports = [1]
`
	b, _ := os.ReadFile(configFile())
	if string(b) != want {
		t.Errorf("got:\n%s", b)
	}
}

// Whatever the layout, an edit either means exactly what was asked or is refused.
func TestEditLayouts(t *testing.T) {
	h := setHome(t)
	os.MkdirAll(configDir(), 0o700)
	for _, c := range []struct {
		text string
		ok   bool
	}{
		{"", true},
		{"memory = \"1g\"", true}, // no final newline
		{"[projects.\"~/app\"]", true},
		{"[projects.\"~/app\"]\r\nallow = [\r\n  \"a.com\"\r\n]\r\n", true},
		{"[ projects . '~/app' ]\nallow=[]\n", true},
		{"[projects.\"~/app\"]\nallow = [ # none yet\n]\n", true},
		{"[projects.\"~/app\"]\nallow = [\"a.com\",]\n", true},
		{"[projects.\"~/app\"]\nallow = [\"a.com\", \"b.com\",\n \"c.com\"]\n", true},
		{"memory = \"\"\"\n[projects.\"~/app\"]\n\"\"\"\n", true},
		{"[projects]\n\"~/app\".allow = [\"a.com\"]\n", true},
		{"[projects]\n\"~/app\" = { allow = [\"a.com\"] }\n", false},
		{"projects = { \"~/app\" = { ports = [1] } }\n", false},
	} {
		os.WriteFile(configFile(), []byte(c.text), 0o600)
		before, err := loadConfig()
		if err != nil {
			t.Fatalf("%q: %v", c.text, err)
		}
		n := len(before.allowFor(h + "/app"))
		err = editConfig(h+"/app", "allow", []any{"z.com"}, false)
		after, _ := os.ReadFile(configFile())
		if !c.ok {
			if err == nil || string(after) != c.text {
				t.Errorf("%q: not refused cleanly: %v", c.text, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", c.text, err)
			continue
		}
		if err := editConfig(h+"/app", "allow", []any{"z.com"}, true); err != nil {
			t.Errorf("remove from %q: %v", after, err)
		}
		if c, err := loadConfig(); err != nil || len(c.allowFor(h+"/app")) != n || c.Memory != before.Memory {
			t.Errorf("%q changed: %v", after, err)
		}
	}
}

func TestProjectPackages(t *testing.T) {
	h := setHome(t)
	for dir, list := range map[string][]any{h + "/code": {"libpq-dev", "g++"}, h + "/code/app": {"gdal-bin", "g++"}} {
		if err := editConfig(dir, "packages", list, false); err != nil {
			t.Fatal(err)
		}
	}
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	got := c.packagesFor(h + "/code/app/sub")
	if !slices.Equal(got, []string{"g++", "gdal-bin", "libpq-dev"}) {
		t.Error(got)
	}
	if n := c.packagesFor(h + "/other"); len(n) != 0 {
		t.Error("other folder:", n)
	}
	if n := c.packagesFor(""); len(n) != 0 {
		t.Error("manage:", n)
	}
	for range 2 { // clearing an empty list is fine
		if err := clearPackages(h + "/code/app"); err != nil {
			t.Fatal(err)
		}
	}
	if c, _ := loadConfig(); !slices.Equal(c.packagesFor(h+"/code/app"), []string{"g++", "libpq-dev"}) {
		t.Error("clear must leave only the parent's:", c.packagesFor(h+"/code/app"))
	}
	if img, err := projectImage("id", nil); img != image || err != nil {
		t.Error(img, err)
	}
	if projectTag("a", got) == projectTag("b", got) || projectTag("a", got) == projectTag("a", got[1:]) {
		t.Error("tag must depend on the shared image and the packages")
	}
	for _, p := range []string{"libpq-dev", "g++", "libc6:arm64", "jq=1.7.1-3+b1"} {
		if err := checkPackage(p); err != nil {
			t.Error(err)
		}
	}
	for _, p := range []string{"", "-y", "jq-", "a b", "x;id", "$(id)", "a\nRUN"} {
		if checkPackage(p) == nil {
			t.Errorf("accepted %q", p)
		}
	}
}

func TestMigrateJSON(t *testing.T) {
	h := setHome(t)
	os.MkdirAll(configDir(), 0o700)
	old := configDir() + "/config.json"
	os.WriteFile(old, []byte(`{"memory":"4g","signing_key":"~/k","packages":["x"],"allow":["g.com"],"projects":{"~/app":{"allow":["*.a.com"],"ports":[80]}}}`), 0o600)
	for range 2 {
		if err := migrateJSON(); err != nil {
			t.Fatal(err)
		}
	}
	c, err := loadConfig()
	if err != nil || c.Memory != "4g" || c.SigningKey != "~/k" || !slices.Equal(c.Packages, []string{"x"}) ||
		!slices.Equal(c.allowFor(h+"/app"), []string{"*.a.com", "g.com"}) || !slices.Equal(c.portsFor(h+"/app"), []int{80}) {
		t.Errorf("%+v %v", c, err)
	}
	if _, err := os.Stat(old + ".bak"); err != nil {
		t.Error("no backup")
	}
}

// Random edits: every one must succeed, mean the right thing, and keep the comments.
func TestEditRandom(t *testing.T) {
	h := setHome(t)
	os.MkdirAll(configDir(), 0o700)
	os.WriteFile(configFile(), []byte("# top\nallow = [\n  # inside\n  \"keep.com\", \"k2.com\",\n]\n# mid\n[projects.\"~/a\"]\nallow = [\"x.com\"] # end\n"), 0o600)
	want := map[string][]string{"": {"keep.com", "k2.com"}, h + "/a": {"x.com"}, h + "/b": {}}
	rnd := rand.New(rand.NewPCG(1, 2))
	for i := range 1500 {
		dir := []string{"", h + "/a", h + "/b"}[rnd.IntN(3)]
		d := fmt.Sprintf("d%d.com", rnd.IntN(6))
		remove := slices.Contains(want[dir], d)
		if err := editConfig(dir, "allow", []any{d}, remove); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		if remove {
			want[dir] = slices.DeleteFunc(want[dir], func(x string) bool { return x == d })
		} else {
			want[dir] = append(want[dir], d)
		}
		c, err := loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		got := c.Allow
		if dir != "" {
			_, p := c.project(dir)
			got = p.Allow
		}
		if !slices.Equal(got, want[dir]) {
			t.Fatalf("step %d: got %v want %v", i, got, want[dir])
		}
	}
	b, _ := os.ReadFile(configFile())
	for _, c := range []string{"# top", "# inside", "# mid", "# end"} {
		if !strings.Contains(string(b), c) {
			t.Errorf("lost %q:\n%s", c, b)
		}
	}
}
