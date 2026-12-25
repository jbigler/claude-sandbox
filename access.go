package main

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
)

// entry is one configured domain or port, as written. err says why it is bad.
type entry struct {
	text string
	err  error
}

// access is what the sandbox of one folder can reach.
type access struct {
	domains, ports []entry // sorted, without the built-in domains
	rules          []rule  // the good domains and the built-in ones
	hostPorts      []int   // the good ports
}

// access merges the config entries covering dir with a run's own allow and
// ports. Those must be valid already, so any bad entry is from the config.
func (c *Config) access(dir string, allow []string, ports []int) access {
	var a access
	a.rules, _ = parseRules(defaultAllow)
	domains := append(c.allowFor(dir), allow...)
	slices.Sort(domains)
	for _, d := range slices.Compact(domains) {
		r, err := parseRule(d)
		if err == nil {
			a.rules = append(a.rules, r)
		}
		a.domains = append(a.domains, entry{d, err})
	}
	ports = append(c.portsFor(dir), ports...)
	slices.Sort(ports)
	for _, p := range slices.Compact(ports) {
		err := checkPort(p)
		if err == nil {
			a.hostPorts = append(a.hostPorts, p)
		}
		a.ports = append(a.ports, entry{strconv.Itoa(p), err})
	}
	return a
}

// err reports the first bad entry.
func (a access) err() error {
	for _, e := range slices.Concat(a.domains, a.ports) {
		if e.err != nil {
			return fmt.Errorf("%s: %w", configFile(), e.err)
		}
	}
	return nil
}

// liveRules follows the config during a session, so `ccs allow` applies at
// once. While the config can't be used, the last good rules stay in force.
type liveRules struct {
	dir   string
	allow []string

	mu     sync.Mutex
	good   []rule
	broken error // the latest reason the config couldn't be used
}

func (l *liveRules) get() []rule {
	l.mu.Lock()
	defer l.mu.Unlock()
	c, err := loadConfig()
	if err == nil {
		a := c.access(l.dir, l.allow, nil)
		// A bad port doesn't matter here: ports are only read at the start.
		a.ports = nil
		if err = a.err(); err == nil {
			l.good = a.rules
		}
	}
	if err != nil {
		l.broken = err
	}
	return l.good
}

func (l *liveRules) report() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.broken != nil {
		fmt.Fprintln(os.Stderr, "ccs: the config had an error during this session, so the last good rules were kept:", l.broken)
	}
}
