# ccs

Run [Claude Code](https://code.claude.com/docs) in a rootless Podman container
that sees only the current folder and reaches only the domains and host ports
you allow.

## Install

Needs Linux, rootless Podman and `git`. Go is not needed.

```sh
git clone https://github.com/jbigler/claude-sandbox.git ~/.local/src/claude-sandbox
cd ~/.local/src/claude-sandbox
./install.sh         # compiles ccs in a container; installs ~/.local/bin/ccs and fish completions
ccs manage           # first run builds the image; then log in and choose settings
./check.sh           # optional: test the real container (--full adds Ruby and Rust)
```

To log in, open the printed URL in your browser and paste the code back. Keep
this folder: `ccs update` builds from it. If you move it, run `install.sh` again.

To upgrade ccs itself, pull first; `ccs update` doesn't:

```sh
cd ~/.local/src/claude-sandbox && git pull && ccs update
```

## Use

```sh
cd ~/code/my-app
ccs                              # Claude Code, in auto mode
ccs -c                           # claude's own options work as usual
ccs -p "summarise this" < in     # so do pipes
ccs shell                        # bash in the same sandbox
ccs manage                       # change settings, CLAUDE.md, plugins, skills
ccs status                       # what this folder can reach
ccs update                       # latest Claude Code, Node and mise; --full also refreshes Debian
```

Put ccs's own flags before Claude's: `ccs --skip-permissions -c`. The others are
`--allow`, `--port` and `--open-network` (every public host); all last for one run.

Each run is a new container. What lasts: the project, the login, history and
settings, and what mise, npm, pip and similar tools download. Background
sessions end with the container.

### Domains

Anything not allowed is blocked, and listed when the session ends.

```sh
ccs allow api.stripe.com         # this folder and below; applies to running sessions
ccs allow '*.example.com'        # subdomains only
ccs allow db.lan:5432            # one port; the only way to reach a private address
ccs allow --global example.com
ccs allow --remove api.stripe.com
```

A domain without a port means ports 80 and 443. The built-in list (`ccs status`
shows it) covers Claude, GitHub, npm, PyPI, RubyGems, crates.io and mise.

Only programs that use the `HTTPS_PROXY` setting have network access. Most
do; SSH and database clients usually don't.

WebSearch works anywhere, because it runs on Anthropic's servers. WebFetch only
reaches allowed domains. claude.ai connectors (Gmail, Drive, …) are off: to use
them, `ccs allow --global mcp-proxy.anthropic.com`.

### Debian packages

```sh
ccs package add libpq-dev postgresql-client   # this folder and below
ccs package clear                             # remove all of this folder's
```

The next session installs them into an image for this project, so that start is
slower and needs a network connection. So is the first one after `ccs update`.
To remove a single package, or to add one for every project, edit
[the config](#files).

### MCP servers and other services on this machine

```sh
ccs port 8000                    # 127.0.0.1:8000 in the sandbox is 127.0.0.1:8000 here
ccs mcp add -s user --transport http NAME http://127.0.0.1:8000/mcp
```

The server runs outside the sandbox with your permissions, so open only ports
you trust Claude with. MCP servers that are a command run inside the sandbox.

Blender: install `blender-mcp` on this machine and run
`blender-mcp --transport http --port 8000` while you use it. Its URL is
`http://127.0.0.1:8000/`. It has no login and accepts requests from websites
open in your browser, so stop it afterwards.

### Secrets

```sh
ccs secret set GH_TOKEN              # asks for the value; every project gets it
ccs secret set GH_TOKEN --project    # only this folder and below
ccs secret list
ccs secret rm GH_TOKEN
```

They are Podman secrets (stored unencrypted, readable only by you) and become
environment variables, which Claude can read. For GitHub, use a fine-grained
token limited to chosen repositories, with read/write access to Contents and
Pull requests. `gh` and `git push` use it automatically.

### Git

The sandbox has its own Git config, used by every project. It starts with your
name and email; add the rest of what you want in `ccs manage`, or here:

```sh
git config --file ~/.local/share/ccs/gitconfig pull.rebase true
```

Your host `~/.gitconfig` isn't read again. For another email in one project, run
`git config user.email …` in it.

### Languages

Node and Python are in the image. Others install on start when the project asks
for them (`.ruby-version`, `rust-toolchain.toml`, `mise.toml`, …) and are kept.
To start over: `podman volume rm ccs-mise ccs-cache`.

## Files

| What | Where |
| --- | --- |
| Config; never visible in the sandbox | `~/.config/ccs/config.toml` |
| Claude login, history, settings (its `~/.claude`) | `~/.local/share/ccs/` |

Your host `~/.claude` is not used. Settings, `CLAUDE.md`, Git config, plugins, skills,
agents, commands, rules and hooks are read-only outside `ccs manage`, so one
project can't plant code that runs in the others. Plugins can write to
`plugins/data`, but it starts empty each session and isn't saved.

```toml
memory = "8g"
packages = ["shellcheck"]   # every project
signing_key = "~/.ssh/claude_signing"
allow = ["example.com"]     # every project

[projects."~/code/my-app"]  # this folder and below
allow = ["api.stripe.com"]
ports = [8000]
packages = ["libpq-dev"]
```

Edit it freely: `ccs allow`, `ccs port` and `ccs package` change only their own entry and keep
your comments. Removing an entry also removes the comment on its line.

- `packages`: extra Debian packages. After changing the list for every project,
  run `ccs update`; a project's own list applies from the next session.
- `signing_key`: signs Claude's commits. Make one with `ssh-keygen -t ed25519`
  and add it to GitHub as a *signing* key. Only an agent socket enters the
  sandbox, never the key.

## How it is isolated

```
claude → 127.0.0.1:3128 in the container → unix socket → ccs on the host → allowed domain
```

- The container has no network. The mounted sockets are the only way out.
- It never runs as root and has no capabilities.
- ccs resolves names itself and refuses private addresses, unless you allowed
  that exact `host:port`.

What it does not protect:

- **The project.** Claude can change all of it, including `.git/hooks` and
  scripts you later run on the host.
- **Its login and your secrets.** Claude can read them, and could send data to
  an allowed domain. GitHub and package registries accept uploads.
- **Projects from each other, fully.** History, toolchains and user-scope MCP
  servers are shared and writable.
- **Domain fronting.** ccs sees the requested hostname, not the encrypted
  request, so another site on the same CDN may be reachable.

## Problems

- **`403` or "blocked":** see the list at the end of the session, or the
  message itself, for the `ccs allow` command.
- **A session won't start because of a config entry:** `ccs status` marks the
  bad ones. Running sessions keep the last good rules until you fix the file.
- **A settings or plugin change isn't saved:** make it in `ccs manage`.
- **`--skip-permissions` asks for confirmation each time:** accept it once in
  `ccs --skip-permissions manage`.
- **A toolchain fails to install:** run `mise install` in `ccs shell`.
