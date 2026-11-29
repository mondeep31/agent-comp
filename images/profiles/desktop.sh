# Desktop image: a virtual screen (Xvfb) with openbox and Chromium, for
# computer-use agents. Debian, because Ubuntu ships Chromium only as a snap.
# agentd runs the session from /etc/agent-comp/desktop when the guest boots
# with ac.display=WxH (acd adds it for images with a display).
# shellcheck shell=bash disable=SC2034
NAME="${NAME:-desktop}"
SUITE="${SUITE:-trixie}"
MIRROR="${MIRROR:-http://deb.debian.org/debian}"
COMPONENTS=main

PACKAGES=(
  # agentd and networking
  iproute2 iputils-ping ca-certificates netbase
  # a lean shell
  bash coreutils procps psmisc less file findutils grep sed gawk diffutils
  tar gzip xz-utils unzip jq nano curl git python3 sqlite3
  # the screen
  xvfb xkb-data x11-xkb-utils x11-utils xdotool openbox xterm
  # live view for people watching (agentd starts it on demand)
  x11vnc
  chromium chromium-sandbox
  fonts-dejavu-core fonts-liberation
  # Chinese, Japanese and Korean text, and emoji, so pages don't show boxes
  fonts-noto-cjk fonts-noto-color-emoji
)

write_sources() {
  rm -f "$root/etc/apt/sources.list"
  cat >"$root/etc/apt/sources.list.d/debian.sources" <<X
Types: deb
URIs: $MIRROR
Suites: $SUITE $SUITE-updates
Components: main
Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg

Types: deb
URIs: http://security.debian.org/debian-security
Suites: $SUITE-security
Components: main
Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg
X
}

post_install() {
  chroot "$root" useradd --create-home --uid 1000 --shell /bin/bash agent
  install -d -m 0755 "$root/etc/agent-comp/desktop"

  # The session: a window manager and a maximized browser. agentd restarts the
  # whole session if this script exits, so it waits on the browser.
  cat >"$root/etc/agent-comp/desktop/session" <<'X'
#!/bin/sh
openbox &
exec chromium \
  --no-first-run --no-default-browser-check --disable-background-networking \
  --disable-component-update --disable-sync --disable-features=Translate,MediaRouter \
  --disable-dev-shm-usage --disable-gpu --password-store=basic \
  --start-maximized --window-position=0,0 \
  --user-data-dir="$HOME/.config/chromium" about:blank
X
  # Ready once Chromium has a window and has handled input once. The first
  # keystrokes into a fresh Chromium are slow (the omnibox loads its
  # providers), so do that here, before the golden snapshot, and leave the
  # browser as it was: address bar reverted, focus back on the page.
  cat >"$root/etc/agent-comp/desktop/ready" <<'X'
#!/bin/sh
xdotool search --onlyvisible --class chromium >/dev/null || exit 1
[ -e /tmp/.agent-comp-warmed ] && exit 0
xdotool key --delay 100 ctrl+l type --delay 50 'warm'
sleep 1
xdotool key --delay 100 Escape Escape
xdotool mousemove 640 400 click 1 mousemove 0 0
sleep 1
touch /tmp/.agent-comp-warmed
X
  # Run by agentd when a clone of the golden snapshot takes its identity.
  # Every clone restores the same browser process with the same open tab,
  # whose renderer's JavaScript RNG state (Math.random) is identical across
  # clones; the kernel RNG is reseeded at restore, but that state is not. A
  # new tab gets a renderer started now, seeded from the fresh kernel pool;
  # closing the old one leaves the agent a single blank tab.
  cat >"$root/etc/agent-comp/desktop/reseed" <<'X'
#!/bin/sh
xdotool search --onlyvisible --class chromium >/dev/null || exit 0
xdotool key --delay 30 ctrl+t
sleep 0.3
xdotool key --delay 30 ctrl+1 ctrl+w
X
  chmod 0755 "$root/etc/agent-comp/desktop/session" "$root/etc/agent-comp/desktop/ready" \
    "$root/etc/agent-comp/desktop/reseed"

  # Managed policy: no sign-in prompts, update checks or background chatter.
  install -d -m 0755 "$root/etc/chromium/policies/managed"
  cat >"$root/etc/chromium/policies/managed/agent-comp.json" <<'X'
{
  "BrowserSignin": 0,
  "SyncDisabled": true,
  "PromotionalTabsEnabled": false,
  "DefaultBrowserSettingEnabled": false,
  "MetricsReportingEnabled": false,
  "BackgroundModeEnabled": false,
  "PasswordManagerEnabled": false,
  "TranslateEnabled": false,
  "HomepageLocation": "about:blank",
  "RestoreOnStartup": 5
}
X

  # openbox: no decorations to click past, every window maximized.
  install -d -m 0755 "$root/home/agent/.config/openbox"
  cat >"$root/home/agent/.config/openbox/rc.xml" <<'X'
<?xml version="1.0" encoding="UTF-8"?>
<openbox_config xmlns="http://openbox.org/3.4/rc">
  <desktops><number>1</number></desktops>
  <applications>
    <application class="*"><decor>no</decor><maximized>yes</maximized></application>
  </applications>
</openbox_config>
X
  chroot "$root" chown -R agent:agent /home/agent
}
