package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// proxyPort is where the relay listens inside the container.
const proxyPort = 3128

var defaultAllow = []string{
	// Claude Code (https://code.claude.com/docs/en/network-config)
	"api.anthropic.com", "claude.ai", "claude.com", "platform.claude.com",
	"code.claude.com", "downloads.claude.ai", "*.frame.claudeusercontent.com",
	// GitHub
	"github.com", "api.github.com", "uploads.github.com", "codeload.github.com",
	"*.githubusercontent.com",
	// npm, PyPI, RubyGems, crates.io
	"registry.npmjs.org", "pypi.org", "files.pythonhosted.org",
	"rubygems.org", "index.rubygems.org",
	"crates.io", "index.crates.io", "static.crates.io",
	// mise and the toolchains it installs
	"mise.jdx.dev", "mise-versions.jdx.dev", "tuf-repo-cdn.sigstore.dev",
	"nodejs.org", "static.rust-lang.org",
}

// quiet hosts are blocked like any other but left out of the end-of-session
// report: optional telemetry, and claude.ai connectors (off by default).
var quiet = []string{
	"http-intake.logs.us5.datadoghq.com", "browser-intake-us5-datadoghq.com",
	"mcp-proxy.anthropic.com",
}

// rule is one allowlist entry: host, *.host, or either with :port.
type rule struct {
	host string
	wild bool
	port int // 0: 80 and 443
}

var hostRe = regexp.MustCompile(`^[a-z0-9_]([a-z0-9_-]*[a-z0-9_])?(\.[a-z0-9_]([a-z0-9_-]*[a-z0-9_])?)*$`)

func validHost(h string) bool {
	if len(h) > 253 {
		return false
	}
	if a, err := netip.ParseAddr(h); err == nil {
		return a.Zone() == ""
	}
	return hostRe.MatchString(h)
}

func normalHost(h string) string { return strings.TrimSuffix(strings.ToLower(h), ".") }

func parsePort(s string) (int, error) {
	p, err := strconv.Atoi(s)
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("bad port %q", s)
	}
	return p, nil
}

func parseRule(s string) (rule, error) {
	var r rule
	host := s
	if _, err := netip.ParseAddr(s); err != nil && strings.Contains(s, ":") {
		h, p, err := net.SplitHostPort(s)
		if err != nil {
			return r, fmt.Errorf("bad domain %q", s)
		}
		if r.port, err = parsePort(p); err != nil {
			return r, err
		}
		host = h
	}
	host, r.wild = strings.CutPrefix(host, "*.")
	r.host = normalHost(host)
	if !validHost(r.host) || r.wild && !strings.Contains(r.host, ".") {
		return r, fmt.Errorf("bad domain %q (use example.com, *.example.com or host:port)", s)
	}
	return r, nil
}

func (r rule) String() string {
	h := r.host
	if r.wild {
		h = "*." + h
	}
	if r.port != 0 {
		return net.JoinHostPort(h, strconv.Itoa(r.port))
	}
	return h
}

func (r rule) match(host string, port int) bool {
	if r.port != port && !(r.port == 0 && (port == 80 || port == 443)) {
		return false
	}
	if r.wild {
		return strings.HasSuffix(host, "."+r.host)
	}
	return host == r.host
}

var specialNets = func() (out []netip.Prefix) {
	for _, s := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.88.99.0/24",
		"198.18.0.0/15", "240.0.0.0/4",
		"::/96", "64:ff9b::/96", "64:ff9b:1::/48", "2001::/32", "2002::/16", "fec0::/10",
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return
}()

// public reports whether ip is an ordinary internet address: not this host,
// the LAN, a VPN range, or an IPv6 form that embeds an IPv4 address.
func public(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	return !slices.ContainsFunc(specialNets, func(p netip.Prefix) bool { return p.Contains(ip) })
}

type blockedError struct{ msg string }

func (e *blockedError) Error() string { return e.msg }

type proxy struct {
	rules func() []rule // read per connection, so `ccs allow` applies live
	open  bool          // --open-network: any public host
	hint  string        // how to allow a domain

	mu      sync.Mutex
	blocked []string // "suggested command argument", unique
}

func (p *proxy) block(host string, port int, private bool) error {
	arg := host
	if private || port != 80 && port != 443 {
		arg = net.JoinHostPort(host, strconv.Itoa(port))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !slices.Contains(quiet, host) && len(p.blocked) < 30 && !slices.Contains(p.blocked, arg) {
		p.blocked = append(p.blocked, arg)
	}
	why := "is not allowed"
	if private {
		why = "is a private address"
	}
	hint := p.hint
	if hint == "" {
		hint = "To allow it, run on the host: ccs allow"
	}
	return &blockedError{fmt.Sprintf("ccs: %s %s. %s %s", host, why, hint, arg)}
}

// dial connects to addr if the rules allow it. It resolves the name itself and
// dials the checked IP, so DNS can't change the answer in between.
func (p *proxy) dial(ctx context.Context, _, addr string) (net.Conn, error) {
	host, portS, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, &blockedError{"ccs: bad address"}
	}
	port, err := parsePort(portS)
	host = normalHost(host)
	// validHost also keeps terminal escapes out of the report.
	if err != nil || !validHost(host) {
		return nil, &blockedError{"ccs: bad address"}
	}
	ok, privateOK := p.open, false
	for _, r := range p.rules() {
		if r.match(host, port) {
			ok = true
			privateOK = privateOK || r.port != 0 && !r.wild
		}
	}
	if !ok {
		return nil, p.block(host, port, false)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	private := false
	err = errors.New("no address")
	for _, ip := range ips {
		if !privateOK && !public(ip) {
			private = true
			continue
		}
		d := net.Dialer{Timeout: 10 * time.Second}
		var c net.Conn
		if c, err = d.DialContext(ctx, "tcp", netip.AddrPortFrom(ip.Unmap(), uint16(port)).String()); err == nil {
			return c, nil
		}
	}
	if private {
		return nil, p.block(host, port, true)
	}
	return nil, err
}

func fail(w http.ResponseWriter, err error) {
	code := http.StatusBadGateway
	if b := (*blockedError)(nil); errors.As(err, &b) {
		code = http.StatusForbidden
	}
	http.Error(w, err.Error(), code)
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		if r.URL.Scheme != "http" || r.URL.Host == "" {
			http.Error(w, "ccs: this is a proxy", http.StatusBadRequest)
			return
		}
		(&httputil.ReverseProxy{
			Rewrite:       func(*httputil.ProxyRequest) {},
			Transport:     &http.Transport{DialContext: p.dial, DisableKeepAlives: true, DisableCompression: true},
			FlushInterval: -1,
			ErrorLog:      log.New(io.Discard, "", 0),
			ErrorHandler:  func(w http.ResponseWriter, _ *http.Request, err error) { fail(w, err) },
		}).ServeHTTP(w, r)
		return
	}
	up, err := p.dial(r.Context(), "tcp", r.Host)
	if err != nil {
		fail(w, err)
		return
	}
	c, buf, err := w.(http.Hijacker).Hijack()
	if err != nil {
		up.Close()
		return
	}
	if _, err := io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		up.Close()
		c.Close()
		return
	}
	pipe(c, buf.Reader, up)
}

// pipe copies both ways between a and b until both directions end. ar reads
// from a and may hold bytes already buffered.
func pipe(a net.Conn, ar io.Reader, b net.Conn) {
	defer a.Close()
	defer b.Close()
	half := func(dst net.Conn, src io.Reader) {
		_, err := io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok && err == nil {
			cw.CloseWrite()
			return
		}
		a.Close()
		b.Close()
	}
	done := make(chan struct{})
	go func() { half(b, ar); close(done) }()
	half(a, b)
	<-done
}

// forward sends every connection accepted on l to network/addr.
func forward(l net.Listener, network, addr string) {
	for {
		c, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			time.Sleep(50 * time.Millisecond) // e.g. out of file descriptors
			continue
		}
		go func() {
			up, err := net.DialTimeout(network, addr, 10*time.Second)
			if err != nil {
				c.Close()
				return
			}
			pipe(c, c, up)
		}()
	}
}

// serve opens the host side in dir: <port>.sock for the proxy and each host port.
func serve(dir string, p *proxy, ports []int) error {
	listen := func(port int) (net.Listener, error) {
		return net.Listen("unix", filepath.Join(dir, strconv.Itoa(port)+".sock"))
	}
	l, err := listen(proxyPort)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: p, ErrorLog: log.New(io.Discard, "", 0), ReadHeaderTimeout: 30 * time.Second}
	go srv.Serve(l)
	for _, port := range ports {
		l, err := listen(port)
		if err != nil {
			return err
		}
		go forward(l, "tcp", net.JoinHostPort("localhost", strconv.Itoa(port)))
	}
	return nil
}

// relay is the container side: loopback port N -> dir/N.sock.
func relay(dir string) error {
	socks, _ := filepath.Glob(filepath.Join(dir, "*.sock"))
	n := 0
	for _, s := range socks {
		port, err := strconv.Atoi(strings.TrimSuffix(filepath.Base(s), ".sock"))
		if err != nil {
			continue // agent.sock
		}
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			fmt.Fprintf(os.Stderr, "ccs: port %d: %v\n", port, err)
			if port == proxyPort {
				return err
			}
			continue
		}
		go forward(l, "unix", s)
		if l6, err := net.Listen("tcp", fmt.Sprintf("[::1]:%d", port)); err == nil {
			go forward(l6, "unix", s)
		}
		n++
	}
	if n == 0 {
		return fmt.Errorf("no sockets in %s", dir)
	}
	select {}
}

// cleanDomain accepts a pasted URL as well as a rule, and normalises it.
func cleanDomain(s string) (string, error) {
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || u.Host == "" {
			return "", fmt.Errorf("bad URL %q", s)
		}
		s = u.Host
	}
	r, err := parseRule(s)
	return r.String(), err
}

func parseRules(list []string) (out []rule, err error) {
	for _, s := range list {
		r, e := parseRule(s)
		if e != nil {
			err = e
			continue
		}
		out = append(out, r)
	}
	return
}
