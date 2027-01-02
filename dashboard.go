package main

import (
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The dashboard shows every manager. It reads files that Claude writes, so it
// treats them as untrusted, and it can only leave requests: run, pause, resume.

type dashboard struct {
	dir   string   // has a folder per manager
	hosts []string // allowed Host names besides the loopback ones
	page  *template.Template
}

type jobView struct {
	job
	Next   time.Time
	Paused bool
	Runs   []jobRun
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
		state := d.jobs(m.Name)
		m.Error = state.rejection()
		_, jobs, _ := state.schedule() // none yet if the gate hasn't started
		for _, j := range jobs {
			m.Jobs = append(m.Jobs, jobView{j, j.sched.Next(now), state.isPaused(j.Name), state.runs(j.Name, 10)})
		}
		out = append(out, m)
	}
	return
}

func (d *dashboard) jobs(manager string) jobState { return jobStateIn(filepath.Join(d.dir, manager)) }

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
		if !d.known(m) {
			http.NotFound(w, r)
			return
		}
		text, err := d.jobs(m).log(j, f)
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
		state := d.jobs(m)
		var err error
		switch r.PathValue("action") {
		case "run":
			err = state.request(j)
		case "pause":
			err = state.pause(j)
		case "resume":
			err = state.resume(j)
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
	opts := append(limits("256m"),
		option{quadlet: fmt.Sprintf("PublishPort=127.0.0.1:%d:%d", dashboardPort, dashboardPort)},
		envVar("CCS_DASHBOARD_HOSTS", strings.Join(cfg.DashboardHosts, ",")))
	for _, m := range managers() {
		// A one-off run in a folder next to the managers could write a manager.toml there. Only
		// you can have made a quadlet.
		if _, err := os.Stat(quadletFile(m.container())); err != nil {
			continue
		}
		opts = append(opts, m.mounts(dashMount+"/"+string(m), func(f folder) mode { return f.dashboard })...)
	}
	text := quadlet("ccs-dashboard", managerImage, "ccs dashboard", "", "dashboard", opts)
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
	d := newDashboard(dashMount, strings.Split(os.Getenv("CCS_DASHBOARD_HOSTS"), ","))
	srv := &http.Server{Addr: fmt.Sprintf(":%d", dashboardPort), Handler: d.handler(), ReadHeaderTimeout: 10 * time.Second}
	return srv.ListenAndServe()
}
