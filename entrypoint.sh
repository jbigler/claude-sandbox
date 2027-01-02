#!/bin/bash
# Container start: connect the loopback ports to the host sockets, install the
# project's toolchains, then run the command. Never root, no network.
set -euo pipefail

case "$1" in # these have their own network, so no relay
  gate)      exec /usr/bin/tini -- /usr/local/bin/ccs _gate ;;
  dashboard) exec /usr/bin/tini -- /usr/local/bin/ccs _dashboard ;;
esac

# A manager's sockets come from its gate, which starts at the same time.
for _ in {1..300}; do [[ -S /run/ccs/3128.sock ]] && break; sleep 0.1; done
/usr/local/bin/ccs _relay </dev/null &
for _ in {1..100}; do
  (: </dev/tcp/127.0.0.1/3128) 2>/dev/null && break
  sleep 0.05
done

# Only what the project asks for (mise.toml, .ruby-version, rust-toolchain.toml,
# ...); a no-op otherwise. Output goes to stderr to keep `ccs -p` clean.
/usr/local/bin/mise install --quiet </dev/null >&2 \
  || echo "ccs: some toolchains failed to install; run \`mise install\` in \`ccs shell\` to see why" >&2

cmd=$1; shift
case "$cmd" in
  claude) exec /usr/bin/tini -- /usr/local/bin/claude "$@" ;;
  bash)   exec /usr/bin/tini -- /bin/bash "$@" ;;
  manager) exec /usr/bin/tini -- /usr/local/bin/ccs _manager ;;
  setup)   exec /usr/bin/tini -- /usr/local/bin/ccs _live --once ;;
  *)      echo "ccs: unknown command $cmd" >&2; exit 2 ;;
esac
