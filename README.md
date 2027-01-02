# ccs

Run [Claude Code](https://code.claude.com/docs) in a rootless Podman container
that sees only the current folder and reaches only the domains and host ports
you allow. It can also run [managers](#managers): named Claudes that run all the
time, work through tasks and talk to you on Telegram.

## Install

Needs Linux, rootless Podman and `git`. Go is not needed.

```sh
git clone https://github.com/jbigler/claude-sandbox.git ~/.local/src/claude-sandbox
cd ~/.local/src/claude-sandbox
./install.sh         # compiles ccs in a container; installs ~/.local/bin/ccs and fish completions
ccs setup            # first run builds the image; then log in and choose settings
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
ccs setup                        # change settings, CLAUDE.md, plugins, skills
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
name and email; add the rest of what you want in `ccs setup`, or here:

```sh
git config --file ~/.local/share/ccs/gitconfig pull.rebase true
```

Your host `~/.gitconfig` isn't read again. For another email in one project, run
`git config user.email …` in it.

### Languages

Node and Python are in the image. Others install on start when the project asks
for them (`.ruby-version`, `rust-toolchain.toml`, `mise.toml`, …) and are kept.
To start over: `podman volume rm ccs-mise ccs-cache`.

## Managers

A manager is a Claude Code that never stops. It keeps a task list, hands tasks to
workers, runs scheduled jobs and tracks things for you. It can look after anything:
email, research, news about a topic, or code, for which it opens pull requests.
Describe its job in `claude/CLAUDE.md`. You can have several. Each has its own Claude login, secrets, projects,
instructions and bot, and can't see the others.

Needs systemd. The machine has to stay on: jobs that come due while it is off
are skipped.

```sh
ccs manager create home --project you/my-app --project you/other
ccs manager secret home set GH_TOKEN
ccs manager setup home           # pairs Telegram, then log in and type /exit
ccs manager start home           # from now on also at boot
```

Talk to it on Telegram, in the Claude app or at claude.ai/code (Remote Control),
or over SSH with `ccs manager attach home`. Ctrl-b then a number switches between
its screen, tasks, schedule, job logs and a shell; Ctrl-b d leaves.

From another computer with ccs, put `--host` and a name that `ssh` knows first:
`ccs manager --host laptop attach home`. Every `ccs manager` command works that
way, as the user you log in as there. `dashboard` starts it there, so its page
still needs an SSH tunnel.

`ccs manager help` lists the other commands. `ccs manager dashboard` starts a web
page with every manager's tasks, jobs and logs, at http://127.0.0.1:8470. It has
no login, so use an SSH tunnel or a private network such as Tailscale, never the
public internet. Add other names it is opened under to `config.toml`:
`dashboard_hosts = ["server.example.ts.net"]`.

It runs as Podman quadlets, `ccs-home` and `ccs-home-gate`, so tools such as
Arcane can show, start and stop it. ccs rewrites those files at every `start` and update;
change `manager.toml` instead.

| In `~/.local/share/ccs-managers/home` | |
| --- | --- |
| `config/manager.toml` | projects, extra domains, quiet hours, summary time, workers, packages, memory |
| `claude/CLAUDE.md`, `claude/agents/` | your instructions and its agents |
| `claude/gitconfig` | the name and email on its commits, not copied from yours |
| `work/` | tasks, activities, notes, schedule, logs and clones |
| `claude/` | its Claude login and history |

The manager can only change `work/` and its history, and Claude ignores settings,
instructions, agents and hooks it finds in `work/`. Workers are told to read a
project's `CLAUDE.md` themselves. Edit the others yourself,
then `ccs manager restart home`; extra domains and quiet hours apply at once. Include
the folder in your backups, and keep them private: it holds the login.

To keep the managers elsewhere, set `managers_dir = "/mnt/ssd/managers"` in
`config.toml`. If you already have some, stop them, move their folders there and
start them again. The disk has to be mounted when they start.

**GitHub.** ccs can't stop a token that may push from pushing to `main` or
merging; only GitHub can. The safest setup is a second GitHub account for the
manager, invited to just those repositories, with a rule on `main` that needs a
pull request and your approval. Such rules are free for public repositories and
need a paid plan for private ones. Without them, only its instructions hold it
back.

**Schedule.** Ask it ("every Monday at 9, …") or edit `work/schedule.toml`. You
get a message about every change, also to the scripts in `work/checks/`, sent by
the gate and not by Claude. A script can still call other files, so read those
messages.
The manager runs only the last valid schedule that the gate has seen, so a broken
file changes nothing. A job's `check` may end with exit code 1 and no output, as
`grep` does without a match; other errors count as a failure.

**Quiet hours.** Notifications from that time come together when quiet hours are
over and the summary is due. Telegram answers don't pass through the gate, so for
those only its instructions keep it quiet.

**Workers.** `ccs manager create` chooses how many workers fit this machine, and
gives the manager 1 GB plus 2 GB for each. It leaves half of the machine free and
counts your other managers, but every manager gets at least one worker, even if
that takes more than half. Choose yourself with `--workers 2`, or change
`workers` and `memory` in `manager.toml` later, for example after you move the
manager to another machine. A scheduled job counts as one: it waits up to an hour
for a free place, before new workers, and can't start workers itself. Each worker has its own Git worktree.

**Slack instead of Telegram.** Create it with `--no-telegram` and set the secret
`SLACK_WEBHOOK_URL`. Notifications go to Slack, and you answer with Remote Control.

**Tools and packages.** It can install tools with mise, and those stay after a
restart. Debian packages go in its `manager.toml`, as in `packages = ["libpq-dev"]`;
`ccs manager restart` then builds an image with them, for this manager only. It
doesn't use the packages you set for a folder with `ccs package`.

**Calendars.** It can use calendars on a CalDAV server such as Radicale. Add them to
`manager.toml`, each with its own user, and give each a password:

```toml
[[calendar]]
name = "own"                # appointments and to-dos that it may change
url = "https://dav.example.com/manager/own/"
user = "manager"
write = true

[[calendar]]
name = "personal"           # only to read
url = "https://dav.example.com/you/personal/"
user = "viewer"
```

```sh
ccs manager secret home set CALENDAR_OWN
ccs manager secret home set CALENDAR_PERSONAL
ccs manager restart home
```

Only the gate has the passwords and it changes nothing in a calendar without
`write = true`. Claude does read what is in them, also invitations from others. It
can't change repeating items. `localhost` is the gate itself here, so use the
server's name or address; `http://` sends the password unencrypted. Claude never
gets a secret whose name starts with `CALENDAR_`.

**MCP servers.** Allow the address, keep the token as a secret and use only its name:

```sh
ccs manager allow home notes.example.com:443     # a private address needs the port
ccs manager secret home set NOTES_TOKEN
ccs manager restart home
ccs manager shell home claude mcp add -s user --transport http notes \
  https://notes.example.com/mcp --header 'Authorization: Bearer ${NOTES_TOKEN}'
ccs manager restart home
```

Claude Code sends nothing for names of well-known credentials, such as `VAULT_TOKEN`
or `NPM_TOKEN`, so choose another name.

`ccs manager shell home` alone opens bash in there.

**Connectors.** To let it use the Gmail, Calendar, … of its own Claude account,
add `"mcp-proxy.anthropic.com"` to `allow`. Anyone can email you text that it then
reads.

**Updates.** Every Sunday at 4:00 ccs rebuilds the image and restarts running
managers, which continue their conversation. If the build fails, the old version
keeps running and you get a message.

On a Team or Enterprise plan, an owner has to allow channels (Telegram) and
Remote Control. All managers on one Claude account share its usage limits.

## Files

| What | Where |
| --- | --- |
| Config; never visible in the sandbox | `~/.config/ccs/config.toml` |
| Claude login, history, settings (its `~/.claude`) | `~/.local/share/ccs/` |

Your host `~/.claude` is not used. Settings, `CLAUDE.md`, Git config, plugins, skills,
agents, commands, rules and hooks are read-only outside `ccs setup`, so one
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
- A manager is isolated in the same way, but its proxy runs in a second
  container, the gate, which Claude can't change. The gate also has the Slack
  secret and reports changes to the schedule.
- ccs resolves names itself and refuses private addresses, unless you allowed
  that exact `host:port`.

What it does not protect:

- **The project.** Claude can change all of it, including `.git/hooks` and
  scripts you later run on the host.
- **Its login and your secrets.** Claude can read them, and could send data to
  an allowed domain. GitHub and package registries accept uploads.
- **Projects from each other, fully.** History, toolchains and user-scope MCP
  servers are shared and writable.
- **A manager's projects from each other.** They share one container. Give a
  sensitive project its own manager.
- **Domain fronting.** ccs sees the requested hostname, not the encrypted
  request, so another site on the same CDN may be reachable.

## Problems

- **`403` or "blocked":** see the list at the end of the session, or the
  message itself, for the `ccs allow` command.
- **A session won't start because of a config entry:** `ccs status` marks the
  bad ones. Running sessions keep the last good rules until you fix the file.
- **A settings or plugin change isn't saved:** make it in `ccs setup`.
- **`--skip-permissions` asks for confirmation each time:** accept it once in
  `ccs --skip-permissions setup`.
- **A toolchain fails to install:** run `mise install` in `ccs shell`.
