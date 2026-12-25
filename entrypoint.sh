#!/bin/bash
# Container start: connect the loopback ports to the host sockets, install the
# project's toolchains, then run the command. Never root, no network.
set -euo pipefail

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
  *)      echo "ccs: unknown command $cmd" >&2; exit 2 ;;
esac
