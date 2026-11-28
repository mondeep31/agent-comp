# Watching agents

`acctl ui` opens a local web page with a live view of every sandbox your API key owns. You can see what your agents are doing without touching their computers.

```sh
export AC_URL=https://agents.tryfleet.app   # or your own deployment
# AC_API_KEY comes from your secret manager or a private shell session.
acctl ui
```

acctl prints a one-time link and opens it in your browser. Use `-no-open` to only print it, and `-addr 127.0.0.1:PORT` to pick the port.

## What you see

- **Test console:** **New desktop computer** and **New headless computer** create one and open it. In a computer's page, the **Command** box runs a shell command and shows its output and exit code, and **Delete computer** (click twice) removes it. That covers a full check of the platform without the CLI.

- **Grid:** every sandbox for your key, newest first. A sandbox with a screen (the `desktop` image) shows a thumbnail that refreshes about once a second. A headless sandbox shows its state, shape and expiry.
- **Detail:** click a card for a larger screen, refreshed about twice a second, plus the sandbox's state, shape, timestamps and metadata.
- **Activity:** the detail view streams what the agent does, newest first: each command with its exit code and duration, files read and written, every click, keypress and typed text, and pauses and resumes. When the agent clicks, a marker flashes on the screen where it clicked. Click a past screen action to see where it happened. Each grid card shows the latest event.

The same log is available in a terminal: `acctl events ID`, or `acctl events -f ID` to keep following.

## Live view and taking control

On a desktop sandbox, press **Live** to swap the refreshing screenshots for a smooth live stream (VNC, shown with the open-source noVNC viewer). Live starts view-only: your mouse and keyboard do nothing in the sandbox.

Press **Take control** to drive the computer yourself, for example to log in to a site, solve something the agent is stuck on, or show it what to do. While you are in control:

- A red banner says so, and the button turns into **Release control**.
- The agent's clicks and typing fail with a clear "a person is controlling this screen" error. Its screenshots keep working, so it can watch and retry once you are done.
- The timeline records when you took and released control.

Release control, switch Live off, close the tab or lose the connection, and control returns to the agent within 30 seconds. Only one person can control a screen at a time; others see that it is taken.

Live viewing doesn't keep a sandbox awake: an idle sandbox still pauses and the picture freezes. Being in control does count as activity.

Watching is passive. The UI takes screenshots with `observe=1` (see [Screen in the API](api.html#screen)), so watching never resumes a paused sandbox and never counts as activity. An agent's idle sandbox still pauses on schedule while you watch. A paused sandbox shows its last frame with a "paused" label.

The activity log records commands and typed text, so it can contain secrets an agent types. Operators can set `activity.redact_text` to keep only the length of typed text; see [Configuration](configuration.html#activity-log).

## How it stays private

- **Your key stays in acctl.** The browser talks only to acctl on loopback. acctl forwards `/api/*` to acd with your API key added, so the key never reaches the page.
- **Loopback only.** acctl refuses to listen on any other address and answers only requests addressed to `127.0.0.1`, `[::1]` or `localhost`. That blocks DNS-rebinding attacks from other websites.
- **A session per run.** The printed link carries a random token, which acctl swaps for an `HttpOnly`, `SameSite=Strict` cookie. API calls without that cookie, or from another origin, are refused. Every `acctl ui` run starts a new session.
- **Strict page policy.** The page loads code only from acctl itself (including the vendored noVNC library) and runs under a strict Content-Security-Policy. Sandbox metadata is shown as plain text, never as HTML.
- **View-only is enforced by acd.** A live view without control cannot send input even with a modified viewer; acd drops it.

The UI shows exactly what your key can see. Other keys' sandboxes stay invisible, as they are in the API.
