# Custom Gitea Actions worker image.
#
# Built once and configured into act_runner's labels (see ../README.md). It
# extends catthehacker/ubuntu:act-latest with:
#
#   1. Internal APT mirror (rewrites both deb822 and legacy sources files).
#   2. Go compiler from the mirror.
#   3. Environment variables pointing at the host-mounted /opt/tools toolchain
#      root (Android SDK / NDK / cmake / Flutter / NeuroPilot / JDK 17).
#   4. A `build` user (uid=1003, gid=100) — act_runner runs job steps as this
#      user so the bind-mounted /opt/tools matches host file ownership.
#
# /opt/tools is expected to be bind-mounted read-only from the host at runtime;
# the env vars below are no-ops without that mount.

FROM catthehacker/ubuntu:act-latest

# ---------------------------------------------------------------------------
# 1) APT mirror — point both formats at the internal Ubuntu mirror so every
# job that runs apt-get goes to the LAN, not archive.ubuntu.com.
# ---------------------------------------------------------------------------
RUN set -eux; \
    rm -f /etc/apt/sources.list.d/* /etc/apt/sources.list; \
    printf '%s\n' \
      'Types: deb' \
      'URIs: https://server.rainier.lango-tech.com/mirrors/ubuntu/' \
      'Suites: noble noble-updates noble-backports' \
      'Components: main restricted universe multiverse' \
      'Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg' \
      > /etc/apt/sources.list.d/ubuntu.sources

# ---------------------------------------------------------------------------
# 2) Go compiler (Ubuntu 24.04 ships golang-go ≈ 1.22 — fine for most uses;
# projects needing a newer Go can layer actions/setup-go on top).
# ---------------------------------------------------------------------------
RUN set -eux; \
    apt-get update; \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        golang-go ca-certificates; \
    rm -rf /var/lib/apt/lists/*

# ---------------------------------------------------------------------------
# 3) /opt/tools toolchain env. /opt/tools itself is bind-mounted at runtime;
# we just declare the well-known sub-paths so projects can rely on them.
# Notes:
#   - ANDROID_HOME = /opt/tools (top-level layout matches Android SDK root).
#   - We deliberately do NOT pin ANDROID_NDK_ROOT or a specific cmake — AGP
#     resolves both via ANDROID_HOME/ndk/<version> and ANDROID_HOME/cmake/<ver>
#     based on the project's gradle config, so pinning here would just lie
#     to projects that want a different version.
# ---------------------------------------------------------------------------
ENV JAVA_HOME=/opt/tools/jdk-17 \
    ANDROID_HOME=/opt/tools \
    ANDROID_SDK_ROOT=/opt/tools \
    FLUTTER_ROOT=/opt/tools/flutter
ENV PATH="$JAVA_HOME/bin:$FLUTTER_ROOT/bin:/opt/tools/cmdline-tools/latest/bin:/opt/tools/platform-tools:$PATH"

# ---------------------------------------------------------------------------
# 4) Build user. The runner mounts /opt/tools and other host paths via UID/GID
# rather than user names, so we match the host's `build` user (uid=1003,
# group `users`=100). All workspaces write as this user.
# ---------------------------------------------------------------------------
RUN set -eux; \
    if ! getent group 100 >/dev/null; then groupadd -g 100 users; fi; \
    if ! id -u build >/dev/null 2>&1; then \
        useradd -m -u 1003 -g 100 -s /bin/bash build; \
    fi; \
    mkdir -p /workspace; \
    chown 1003:100 /workspace

USER build
WORKDIR /workspace
