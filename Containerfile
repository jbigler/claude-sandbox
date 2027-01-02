# ccs: Claude Code sandbox image. Built by `ccs update`; see README.md.
#
# Rarely changed layers come first, and each ARG sits right above the RUN that
# uses it, because an ARG invalidates every later RUN.

# --- the ccs binary: the host command, and the relay inside the container ----
FROM docker.io/library/golang:1-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ccs.fish ./
COPY templates ./templates
ARG SRC_DIR
RUN CGO_ENABLED=0 go vet ./... \
 && CGO_ENABLED=0 go test ./... \
 && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X 'main.srcDir=${SRC_DIR}'" -o /ccs .

# install.sh exports this stage to the host.
FROM scratch AS bin
COPY --from=build /ccs /ccs

# --- the sandbox -------------------------------------------------------------
FROM docker.io/library/debian:trixie-slim AS sandbox
ENV DEBIAN_FRONTEND=noninteractive LANG=C.UTF-8 LC_ALL=C.UTF-8

# build-essential, clang and the -dev packages are for native gems, wheels and
# crates. Claude Code has ripgrep built in.
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      ca-certificates curl git openssh-client tini unzip xz-utils \
      jq less procps file python3 python3-venv python3-pip \
      build-essential pkg-config cmake clang libclang-dev gdb \
      libssl-dev libyaml-dev libffi-dev zlib1g-dev libreadline-dev \
 && curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg \
      -o /usr/share/keyrings/githubcli.gpg \
 && chmod 0644 /usr/share/keyrings/githubcli.gpg \
 && echo "deb [arch=$(dpkg --print-architecture) signed-by=/usr/share/keyrings/githubcli.gpg] https://cli.github.com/packages stable main" \
      > /etc/apt/sources.list.d/github-cli.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends gh \
 && rm -rf /var/lib/apt/lists/*

# "packages" in config.toml.
ARG EXTRA_PACKAGES=""
RUN if [ -n "${EXTRA_PACKAGES}" ]; then \
      apt-get update \
      && apt-get install -y --no-install-recommends ${EXTRA_PACKAGES} \
      && rm -rf /var/lib/apt/lists/*; \
    fi

# uid 1000 is mapped to you on the host. Mount points must exist beforehand,
# or podman creates them as root.
RUN useradd --create-home --uid 1000 --user-group --shell /bin/bash claude \
 && install -d -o claude -g claude -m 0700 /home/claude/.claude \
 && install -d -o claude -g claude /home/claude/.cache /home/claude/.config \
      /home/claude/.local /home/claude/.local/bin /home/claude/.local/share \
      /home/claude/.local/share/mise /workspace

# GitHub over HTTPS with gh's token (GH_TOKEN), also for SSH-style remotes.
RUN git config --system credential.https://github.com.helper '!/usr/bin/gh auth git-credential' \
 && git config --system --add url.https://github.com/.insteadOf git@github.com: \
 && git config --system --add url.https://github.com/.insteadOf ssh://git@github.com/

ARG TARGETARCH
ARG NODE_VERSION
RUN set -eux; : "${NODE_VERSION:?}"; \
    case "${TARGETARCH:-amd64}" in amd64) a=x64 ;; arm64) a=arm64 ;; *) exit 1 ;; esac; \
    f="node-v${NODE_VERSION}-linux-${a}.tar.xz"; cd /tmp; \
    curl -fsSLO "https://nodejs.org/dist/v${NODE_VERSION}/${f}"; \
    curl -fsSL "https://nodejs.org/dist/v${NODE_VERSION}/SHASUMS256.txt" | grep " ${f}\$" | sha256sum -c -; \
    tar -xJf "${f}" -C /usr/local --strip-components=1 --no-same-owner; \
    rm -f "${f}" /usr/local/CHANGELOG.md /usr/local/README.md /usr/local/LICENSE; \
    node --version; npm --version

ARG MISE_VERSION
RUN set -eux; : "${MISE_VERSION:?}"; \
    case "${TARGETARCH:-amd64}" in amd64) a=x64 ;; arm64) a=arm64 ;; *) exit 1 ;; esac; \
    f="mise-v${MISE_VERSION}-linux-${a}"; cd /tmp; \
    base="https://github.com/jdx/mise/releases/download/v${MISE_VERSION}"; \
    curl -fsSLO "${base}/${f}"; \
    curl -fsSL "${base}/SHASUMS256.txt" | sed 's#  \./#  #' | grep " ${f}\$" | sha256sum -c -; \
    install -m 0755 "${f}" /usr/local/bin/mise; rm -f "${f}"; \
    mise --version

ARG CLAUDE_VERSION
RUN set -eux; : "${CLAUDE_VERSION:?}"; \
    case "${TARGETARCH:-amd64}" in amd64) p=linux-x64 ;; arm64) p=linux-arm64 ;; *) exit 1 ;; esac; \
    base="https://downloads.claude.ai/claude-code-releases/${CLAUDE_VERSION}"; \
    sum="$(curl -fsSL "${base}/manifest.json" | jq -er ".platforms[\"${p}\"].checksum")"; \
    curl -fsSL "${base}/${p}/claude" -o /tmp/claude; \
    echo "${sum}  /tmp/claude" | sha256sum -c -; \
    install -m 0755 /tmp/claude /usr/local/bin/claude; rm -f /tmp/claude; \
    claude --version
LABEL ccs.claude="${CLAUDE_VERSION}"

# CLAUDE_CONFIG_DIR also moves ~/.claude.json into the saved state folder.
# DISABLE_*: the image owns the claude binary.
# MISE_TRUSTED_CONFIG_PATHS: a project's mise.toml can only affect the sandbox.
# MISE_RUBY_COMPILE: precompiled Ruby from GitHub instead of a source build.
# RUSTUP_UPDATE_ROOT: keeps rustup on static.rust-lang.org.
ENV CLAUDE_CONFIG_DIR=/home/claude/.claude DISABLE_UPDATES=1 DISABLE_INSTALLATION_CHECKS=1 \
    SHELL=/bin/bash GIT_CONFIG_GLOBAL=/home/claude/.claude/gitconfig \
    HTTP_PROXY=http://127.0.0.1:3128 HTTPS_PROXY=http://127.0.0.1:3128 \
    http_proxy=http://127.0.0.1:3128 https_proxy=http://127.0.0.1:3128 \
    NO_PROXY=localhost,127.0.0.1,::1 no_proxy=localhost,127.0.0.1,::1 NODE_USE_ENV_PROXY=1 \
    MISE_DATA_DIR=/home/claude/.local/share/mise \
    MISE_GLOBAL_CONFIG_FILE=/home/claude/.local/share/mise/config.toml \
    MISE_TRUSTED_CONFIG_PATHS=/ MISE_YES=1 MISE_RUBY_COMPILE=false \
    MISE_IDIOMATIC_VERSION_FILE_ENABLE_TOOLS=ruby,rust,node,python \
    RUSTUP_HOME=/home/claude/.local/share/mise/rustup \
    CARGO_HOME=/home/claude/.local/share/mise/cargo \
    RUSTUP_UPDATE_ROOT=https://static.rust-lang.org/rustup \
    NPM_CONFIG_CACHE=/home/claude/.cache/npm NPM_CONFIG_PREFIX=/home/claude/.local \
    NPM_CONFIG_UPDATE_NOTIFIER=false \
    PATH=/home/claude/.local/share/mise/shims:/home/claude/.local/bin:/home/claude/.local/share/mise/cargo/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

# Debian's /etc/profile resets PATH in login shells; put ours back.
RUN echo "export PATH=\"${PATH}\"" > /etc/profile.d/ccs.sh

COPY --chmod=0755 entrypoint.sh /usr/local/bin/ccs-entrypoint
COPY --from=build /ccs /usr/local/bin/ccs
USER claude
WORKDIR /workspace
ENTRYPOINT ["/usr/local/bin/ccs-entrypoint"]
CMD ["claude"]
