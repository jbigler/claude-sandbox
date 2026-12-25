#!/usr/bin/env bash
# Compile ccs in a container (no Go needed on the host) and install it with its
# fish completions. Extra arguments go to `podman build`. Also used by `ccs update`.
set -euo pipefail
src="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
bin="$HOME/.local/bin"
fish="${XDG_CONFIG_HOME:-$HOME/.config}/fish"
command -v podman >/dev/null || { echo "install.sh: podman is not installed" >&2; exit 1; }

tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
podman build "$@" --target bin --build-arg "SRC_DIR=$src" --output "type=local,dest=$tmp" "$src"
mkdir -p "$bin"
install -m 0755 "$tmp/ccs" "$bin/.ccs.new"
mv -f "$bin/.ccs.new" "$bin/ccs"   # atomic, and works while ccs is running
echo "installed $bin/ccs"
if [[ -d "$fish" ]]; then
  mkdir -p "$fish/completions"
  "$bin/ccs" _fish > "$fish/completions/ccs.fish"
  echo "installed $fish/completions/ccs.fish"
fi
case ":$PATH:" in *":$bin:"*) ;; *) echo "note: $bin is not on your PATH" >&2 ;; esac
