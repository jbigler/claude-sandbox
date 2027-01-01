package main

import (
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The dashboard shows every manager. It reads files that Claude writes, so it
// treats them as untrusted, and it can only leave requests: run, pause, resume.

var logRe = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-(ok|failed|running)\.log$`)

type dashboard struct {
	dir   string   // has NAME/work, /requests, /paused and /schedule
	hosts []string // allowed Host names besides the loopback ones
	page  *template.Template
}

type runView struct{ File, When, Result string }
type jobView struct {
	job
	Next   string
	Paused bool
	Runs   []runView
}
type managerView struct {
	Name                     string
	Running                  bool
	Tasks, Activities, Notes string
	Jobs                     []jobView
	Error                    string
}

func (d *dashboard) managers(now time.Time) (out []managerView) {
	dirs, _ := os.ReadDir(d.dir)
	for _, e := range dirs {
		m := managerView{Name: e.Name()}
		work := filepath.Join(d.dir, m.Name, "work")
		if st, err := os.Lstat(filepath.Join(work, heartbeat)); err == nil {
			m.Running = now.Sub(st.ModTime()) < 30*time.Second
		}
		m.Tasks, _ = readIn(work, "tasks.md")
		m.Activities, _ = readIn(work, "activities.md")
		m.Notes, _ = readIn(work, "notes.md")
		schedule := filepath.Join(d.dir, m.Name, "schedule")
		m.Error, _ = readIn(schedule, rejectedFile)
		accepted, _ := readIn(schedule, "schedule.toml")
		jobs, _ := parseSchedule(accepted) // checked by the gate
		for _, j := range jobs {
			v := jobView{job: j, Next: j.sched.Next(now).Format("Mon 2 Jan 15:04")}
			_, err := os.Lstat(filepath.Join(d.dir, m.Name, "paused", j.Name))
			v.Paused = err == nil
			v.Runs = runs(work, j.Name)
			m.Jobs = append(m.Jobs, v)
		}
		out = append(out, m)
	}
	return
}

func runs(work, job string) (out []runView) {
	r, err := os.OpenRoot(work)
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
		if logRe.MatchString(n) && len(out) < 10 {
			t, err := time.Parse("20060102-150405", n[:15])
			if err == nil {
				out = append(out, runView{n, t.Format("Mon 2 Jan 15:04"), strings.TrimSuffix(n[16:], ".log")})
			}
		}
	}
	return
}

// known reports whether name is a mounted manager, so a path can't be made up.
func (d *dashboard) known(name string) bool {
	st, err := os.Stat(filepath.Join(d.dir, name, "work"))
	return managerRe.MatchString(name) && err == nil && st.IsDir()
}

func (d *dashboard) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := d.page.Execute(w, d.managers(time.Now())); err != nil {
			fmt.Fprintln(os.Stderr, "ccs:", err)
		}
	})
	mux.HandleFunc("GET /log/{manager}/{job}/{file}", func(w http.ResponseWriter, r *http.Request) {
		m, j, f := r.PathValue("manager"), r.PathValue("job"), r.PathValue("file")
		if !d.known(m) || !jobRe.MatchString(j) || !logRe.MatchString(f) {
			http.NotFound(w, r)
			return
		}
		text, err := readIn(filepath.Join(d.dir, m, "work"), filepath.Join("logs", j, f))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, text)
	})
	mux.HandleFunc("POST /job/{manager}/{job}/{action}", func(w http.ResponseWriter, r *http.Request) {
		m, j := r.PathValue("manager"), r.PathValue("job")
		if !d.known(m) || !jobRe.MatchString(j) {
			http.NotFound(w, r)
			return
		}
		paused := filepath.Join(d.dir, m, "paused", j)
		var err error
		switch r.PathValue("action") {
		case "run":
			err = touch(filepath.Join(d.dir, m, "requests", j))
		case "pause":
			err = touch(paused)
		case "resume":
			if err = os.Remove(paused); os.IsNotExist(err) {
				err = nil
			}
		default:
			http.NotFound(w, r)
			return
		}
		if err != nil {
			http.Error(w, "couldn't save the request", http.StatusInternalServerError)
			fmt.Fprintln(os.Stderr, "ccs:", err)
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	// The first keeps other websites from pressing the buttons, the Host check
	// from reading the page through DNS rebinding.
	safe := http.NewCrossOriginProtection().Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if !slices.Contains(append([]string{"localhost", "127.0.0.1", "[::1]", "::1"}, d.hosts...), normalHost(host)) {
			http.Error(w, "unknown host name; add it to dashboard_hosts in ccs's config.toml", http.StatusForbidden)
			return
		}
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		safe.ServeHTTP(w, r)
	})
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

func newDashboard(dir string, hosts []string) *dashboard {
	return &dashboard{dir, hosts, template.Must(template.ParseFS(templates, "templates/dashboard.html"))}
}

// On the host: the dashboard's own quadlet.

// refreshDashboard rewrites the dashboard's unit, because it mounts each
// manager separately. With create false it only updates an existing one.
func refreshDashboard(create bool) error {
	file := quadletFile("ccs-dashboard")
	old, err := os.ReadFile(file)
	if err != nil && !create {
		return nil
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	opts := append(commonOptions("256m"),
		option{quadlet: fmt.Sprintf("PublishPort=127.0.0.1:%d:%d", dashboardPort, dashboardPort)},
		option{quadlet: "Environment=CCS_DASHBOARD_HOSTS=" + strings.Join(cfg.DashboardHosts, ",")})
	for _, m := range managers() {
		// A one-off run in ~/managers/x could write a manager.toml there. Only
		// you can have made a quadlet.
		if _, err := os.Stat(quadletFile(m.container())); err != nil {
			continue
		}
		at := "/managers/" + string(m)
		opts = append(opts, volume(m.path("work"), at+"/work:ro"), volume(m.path("requests"), at+"/requests"), volume(m.path("paused"), at+"/paused"),
			volume(m.path("gate", "accepted"), at+"/schedule:ro"))
	}
	text := quadlet("ccs-dashboard", "ccs dashboard", "", "dashboard", opts)
	if text == string(old) && !create {
		return nil
	}
	if err := writeUnit(file, text); err != nil {
		return err
	}
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	return systemctl("restart", "ccs-dashboard")
}

func dashboardCmd(args []string) error {
	switch {
	case len(args) == 0:
		if len(managers()) == 0 {
			return errors.New("no managers yet; make one first: ccs manager create NAME")
		}
		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		for _, h := range cfg.DashboardHosts {
			if !validHost(h) {
				return fmt.Errorf("bad dashboard_hosts entry %q", h)
			}
		}
		if err := ensureManagerImage(); err != nil {
			return err
		}
		if err := refreshDashboard(true); err != nil {
			return err
		}
		fmt.Printf("http://127.0.0.1:%d\nFrom another computer: ssh -L %[1]d:127.0.0.1:%[1]d THIS-HOST, then open the same address there.\n", dashboardPort)
		return nil
	case len(args) == 1 && args[0] == "stop":
		err := systemctl("stop", "ccs-dashboard")
		return errors.Join(err, os.Remove(quadletFile("ccs-dashboard")), systemctl("daemon-reload"))
	}
	return errors.New("usage: ccs manager dashboard [stop]")
}

func dashboardMain() error {
	d := newDashboard("/managers", strings.Split(os.Getenv("CCS_DASHBOARD_HOSTS"), ","))
	srv := &http.Server{Addr: fmt.Sprintf(":%d", dashboardPort), Handler: d.handler(), ReadHeaderTimeout: 10 * time.Second}
	return srv.ListenAndServe()
}
