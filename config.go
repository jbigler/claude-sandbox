package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"
)

// Config is ~/.config/ccs/config.toml. It is never mounted into a container.
type Config struct {
	Memory     string   `json:"memory,omitempty" toml:"memory,omitempty"`
	Packages   []string `json:"packages,omitempty" toml:"packages,omitempty"`
	SigningKey string   `json:"signing_key,omitempty" toml:"signing_key,omitempty"`
	Allow      []string `json:"allow,omitempty" toml:"allow,omitempty"`
	Ports      []int    `json:"ports,omitempty" toml:"ports,omitempty"`
	// Names the dashboard may be opened under, besides localhost.
	DashboardHosts []string            `json:"dashboard_hosts,omitempty" toml:"dashboard_hosts,omitempty"`
	ManagersDir    string              `json:"managers_dir,omitempty" toml:"managers_dir,omitempty"`
	Projects       map[string]*Project `json:"projects,omitempty" toml:"projects,omitempty"`
}

// Project settings apply to that folder and everything below it.
type Project struct {
	Packages []string `json:"packages,omitempty" toml:"packages,omitempty"`
	Allow    []string `json:"allow,omitempty" toml:"allow,omitempty"`
	Ports    []int    `json:"ports,omitempty" toml:"ports,omitempty"`
}

func home() string {
	h, err := os.UserHomeDir()
	if err != nil {
		die("%v", err)
	}
	return h
}

func xdg(env, fallback, name string) string {
	if d := os.Getenv(env); filepath.IsAbs(d) {
		return filepath.Join(d, name)
	}
	return filepath.Join(home(), fallback, name)
}

func configDir() string  { return xdg("XDG_CONFIG_HOME", ".config", "ccs") }
func stateDir() string   { return xdg("XDG_DATA_HOME", ".local/share", "ccs") }
func cacheDir() string   { return xdg("XDG_CACHE_HOME", ".cache", "ccs") }
func configFile() string { return filepath.Join(configDir(), "config.toml") }

func expand(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		return filepath.Join(home(), p[1:])
	}
	return filepath.Clean(p)
}

func contract(p string) string {
	if within(p, home()) {
		return "~" + strings.TrimPrefix(p, home())
	}
	return p
}

// within reports whether p is dir or below it.
func within(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

func decodeConfig(text string) (*Config, error) {
	c := &Config{}
	md, err := toml.Decode(text, c)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", configFile(), err)
	}
	if u := md.Undecoded(); len(u) > 0 { // a typo must not silently do nothing
		return nil, fmt.Errorf("%s: unknown setting %s", configFile(), u[0])
	}
	if c.ManagersDir != "" {
		dir := expand(c.ManagersDir)
		if !filepath.IsAbs(dir) || strings.Contains(dir, ":") {
			return nil, fmt.Errorf("%s: bad managers_dir %q (use a full path without ':')", configFile(), c.ManagersDir)
		}
		// Every one-off session can change stateDir, so a manager's login can't be there.
		for _, p := range []string{stateDir(), configDir()} {
			if d, p := real(dir), real(p); within(d, p) || within(p, d) {
				return nil, fmt.Errorf("%s: managers_dir %s overlaps %s, which ccs uses for itself", configFile(), c.ManagersDir, contract(p))
			}
		}
	}
	return c, nil
}

func readConfig() (string, error) {
	b, err := os.ReadFile(configFile())
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return string(b), err
}

func loadConfig() (*Config, error) {
	text, err := readConfig()
	if err != nil {
		return nil, err
	}
	return decodeConfig(text)
}

func lockConfig() (unlock func(), err error) {
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(configDir(), ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// writeConfig replaces the file atomically.
func writeConfig(text string) error {
	// Follow a symlink (dotfiles repos) so the rename doesn't replace it.
	dst := configFile()
	if r, err := filepath.EvalSymlinks(dst); err == nil {
		dst = r
	}
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// migrateJSON converts the config.json of earlier versions, once.
func migrateJSON() error {
	old := filepath.Join(configDir(), "config.json")
	if _, err := os.Stat(old); err != nil {
		return nil
	}
	unlock, err := lockConfig()
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := os.Stat(configFile()); err == nil {
		return nil // already converted
	}
	b, err := os.ReadFile(old)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	c := &Config{}
	if err := json.Unmarshal(b, c); err != nil {
		return fmt.Errorf("%s: %w", old, err)
	}
	var out strings.Builder
	enc := toml.NewEncoder(&out)
	enc.Indent = ""
	if err := enc.Encode(c); err != nil {
		return err
	}
	if err := writeConfig(out.String()); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "ccs: converted your config to %s (old file: config.json.bak)\n", configFile())
	return os.Rename(old, old+".bak")
}

// editConfig adds values to, or removes them from, one list: key is "allow",
// "packages" or "ports", for the project at dir, or for every project if dir is "".
func editConfig(dir, key string, values []any, remove bool) error {
	unlock, err := lockConfig()
	if err != nil {
		return err
	}
	defer unlock()
	text, err := readConfig()
	if err != nil {
		return err
	}
	for _, v := range values {
		c, err := decodeConfig(text)
		if err != nil {
			return err
		}
		allow, packages, ports, table := &c.Allow, &c.Packages, &c.Ports, []string(nil)
		if dir != "" {
			k, p := c.project(dir)
			allow, packages, ports, table = &p.Allow, &p.Packages, &p.Ports, []string{"projects", k}
		}
		var changed bool
		switch key {
		case "allow":
			changed = toggle(allow, v.(string), remove)
		case "packages":
			changed = toggle(packages, v.(string), remove)
		default:
			changed = toggle(ports, v.(int), remove)
		}
		if !changed {
			if remove {
				return fmt.Errorf("%v is not set here", v)
			}
			continue
		}
		// c is now what the file must mean. Edit the text, then prove it.
		text = editList(text, table, key, v, remove)
		if got, err := decodeConfig(text); err != nil || got.meaning() != c.meaning() {
			return fmt.Errorf("can't safely edit %s for you; please change %q there by hand", configFile(), key)
		}
	}
	return writeConfig(text)
}

// meaning is a canonical form for comparing: empty lists and projects count
// as absent.
func (c *Config) meaning() string {
	d := *c
	d.Projects = map[string]*Project{}
	for k, p := range c.Projects {
		if len(p.Allow)+len(p.Packages)+len(p.Ports) > 0 {
			d.Projects[k] = p
		}
	}
	b, _ := json.Marshal(d)
	return string(b)
}

// scope returns the project entries covering dir, outermost first.
func (c *Config) scope(dir string) []*Project {
	var keys []string
	for k := range c.Projects {
		if within(dir, expand(k)) {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b string) int { return len(expand(a)) - len(expand(b)) })
	var out []*Project
	for _, k := range keys {
		out = append(out, c.Projects[k])
	}
	return out
}

func (c *Config) allowFor(dir string) []string {
	out := slices.Clone(c.Allow)
	for _, p := range c.scope(dir) {
		out = append(out, p.Allow...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (c *Config) portsFor(dir string) []int {
	out := slices.Clone(c.Ports)
	for _, p := range c.scope(dir) {
		out = append(out, p.Ports...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// packagesFor returns only the project packages: the global ones are in the
// shared image.
func (c *Config) packagesFor(dir string) []string {
	var out []string
	for _, p := range c.scope(dir) {
		out = append(out, p.Packages...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// clearPackages empties the list of exactly dir, not those of its parents.
func clearPackages(dir string) error {
	c, err := loadConfig()
	if err != nil {
		return err
	}
	_, p := c.project(dir)
	slices.Sort(p.Packages)
	var values []any
	for _, v := range slices.Compact(p.Packages) {
		values = append(values, v)
	}
	if len(values) == 0 {
		return nil
	}
	return editConfig(dir, "packages", values, true)
}

// project returns the entry for exactly dir and its key, creating it if needed.
func (c *Config) project(dir string) (string, *Project) {
	for _, k := range slices.Sorted(maps.Keys(c.Projects)) {
		if expand(k) == dir {
			return k, c.Projects[k]
		}
	}
	if c.Projects == nil {
		c.Projects = map[string]*Project{}
	}
	k, p := contract(dir), &Project{}
	c.Projects[k] = p
	return k, p
}

// toggle adds v to list, or removes it, and reports whether that changed it.
func toggle[T comparable](list *[]T, v T, remove bool) bool {
	has := slices.Contains(*list, v)
	if has != remove {
		return false
	}
	if remove {
		*list = slices.DeleteFunc(*list, func(x T) bool { return x == v })
	} else {
		*list = append(*list, v)
	}
	return true
}
