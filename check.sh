#!/usr/bin/env bash
# Checks the real container: isolation, the proxy, and that common tools work
# through it. Needs `ccs` installed; saves nothing to your config.
#   ./check.sh          about a minute after the image is built
#   ./check.sh --full   also installs Ruby and Rust with mise (slower)
set -uo pipefail
t="$(mktemp -d)"; srv=
trap '[[ -n "$srv" ]] && kill "$srv"; rm -rf "$t"' EXIT
mkdir -p "$t/app" "$t/lang" "$t/www"; echo from-host > "$t/www/index.html"

python3 -u -m http.server 0 --bind 127.0.0.1 -d "$t/www" > "$t/www.log" 2>&1 & srv=$!
port=
for _ in {1..50}; do
  port=$(sed -n 's/.* port \([0-9]*\).*/\1/p' "$t/www.log" | head -1); [[ -n "$port" ]] && break; sleep 0.1
done
[[ -n "$port" ]] || { echo "FAIL  could not start a test server on the host"; exit 1; }

cat > "$t/app/in.sh" <<'EOF'
port=$1
ok()   { if out=$(timeout 90 bash -c "$2" 2>&1); then echo "ok    $1"; else echo "FAIL  $1: $(tail -n 2 <<<"$out" | tr '\n' ' ')"; fi; }
no()   { if timeout 20 bash -c "$2" >/dev/null 2>&1; then echo "FAIL  $1"; else echo "ok    $1"; fi; }
{
ok "runs as uid 1000"                  '[ $(id -u) = 1000 ]' &
ok "has no capabilities"               'grep -q "CapBnd:.0000000000000000" /proc/self/status' &
ok "has only a loopback interface"     '[ "$(ls /sys/class/net)" = lo ]' &
no "direct connections fail"           'curl -sS -m 5 --noproxy "*" https://1.1.1.1' &
no "a domain not allowed is blocked"   'curl -sSf -m 10 https://example.com' &
no "a host port not opened is blocked" 'curl -sSf -m 5 http://127.0.0.1:9' &
no "settings.json is read-only"        'echo >> ~/.claude/settings.json' &
no "git config is read-only"           'git config --global x.y z' &
no "hooks can't be added"              'touch ~/.claude/hooks/x' &
no "sockets can't be removed"          'rm -f /run/ccs/3128.sock' &
no "plugins can't be added"            'touch ~/.claude/plugins/x' &
ok "plugin data is writable"           'mkdir ~/.claude/plugins/data/x' &
ok "the login folder is writable"      'touch ~/.claude/.check && rm ~/.claude/.check' &
ok "the project is writable"           'touch written' &
ok "an opened host port works"         "curl -sSf http://127.0.0.1:$port | grep -q from-host" &
ok "the Claude API is reachable"       'curl -sS -o /dev/null https://api.anthropic.com' &
ok "claude starts"                     'claude --version' &
ok "git over HTTPS"                    'git ls-remote -q https://github.com/octocat/Hello-World HEAD' &
ok "git SSH remotes become HTTPS"      'git ls-remote -q git@github.com:octocat/Hello-World HEAD' &
ok "npm"                               'npm view is-number version' &
ok "pip"                               'pip download -q --no-deps -d /tmp/pip six' &
ok "node fetch"                        'node -e "fetch(\"https://registry.npmjs.org/is-number\").then(r=>process.exit(r.ok?0:1),()=>process.exit(1))"' &
ok "mise"                              'mise latest node' &
wait
}
EOF
cat > "$t/lang/in.sh" <<'EOF'
ok() { if out=$(bash -c "$2" 2>&1); then echo "ok    $1"; else echo "FAIL  $1: $(tail -n 2 <<<"$out" | tr '\n' ' ')"; fi; }
ok "ruby from .ruby-version, and gem"  'ruby -v && gem install --no-document --install-dir /tmp/gems rake'
ok "bundler"                           'cd /tmp && printf "source \"https://rubygems.org\"\ngem \"rake\"\n" > Gemfile && BUNDLE_PATH=/tmp/b bundle install'
ok "rust from rust-toolchain.toml, and cargo" 'cargo init -q --name x /tmp/x && cd /tmp/x && cargo add -q itoa && cargo build -q'
EOF
echo 3.4 > "$t/lang/.ruby-version"
printf '[toolchain]\nchannel = "stable"\nprofile = "minimal"\n' > "$t/lang/rust-toolchain.toml"

command -v ccs >/dev/null || { echo "FAIL  ccs is not on your PATH; run ./install.sh"; exit 1; }
(cd "$t/app" && ccs --port "$port" shell ./in.sh "$port" </dev/null) > "$t/app.out" 2> "$t/app.err" & a=$!
if [[ "${1:-}" == --full ]]; then
  (cd "$t/lang" && ccs shell ./in.sh </dev/null) > "$t/lang.out" 2> "$t/lang.err"
fi
wait "$a"
(cd "$t/app" && ccs shell -c 'exit 7' </dev/null) 2>/dev/null
[[ $? -eq 7 ]] && echo "ok    exit codes come through" >> "$t/app.out" || echo "FAIL  exit codes are lost" >> "$t/app.out"
grep -q 'ccs allow example.com' "$t/app.err" && echo "ok    blocked domains are reported" >> "$t/app.out" \
  || echo "FAIL  blocked domains are not reported" >> "$t/app.out"
[[ -O "$t/app/written" ]] && echo "ok    new files belong to you" >> "$t/app.out" || echo "FAIL  new files don't belong to you" >> "$t/app.out"

cat "$t"/*.out
want=26; [[ "${1:-}" == --full ]] && want=29
got=$(cat "$t"/*.out | grep -c '^ok ')
if [[ "$got" -ne "$want" ]]; then
  echo; echo "$got of $want checks passed. Messages from ccs:"; cat "$t"/*.err; exit 1
fi
echo; echo "all $want checks passed"
