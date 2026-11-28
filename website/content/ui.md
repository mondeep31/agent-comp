# Watching agents

`acctl ui` opens a local web page with a live view of every sandbox your API key owns. You can see what your agents are doing without touching their computers.

```sh
export AC_URL=https://computers.example.com
# AC_API_KEY comes from your secret manager or a private shell session.
acctl ui
```

acctl prints a one-time link and opens it in your browser. Use `-no-open` to only print it, and `-addr 127.0.0.1:PORT` to pick the port.

## What you see

- **Grid:** every sandbox for your key, newest first. A sandbox with a screen (the `desktop` image) shows a thumbnail that refreshes about once a second. A headless sandbox shows its state, shape and expiry.
- **Detail:** click a card for a larger screen, refreshed about twice a second, plus the sandbox's state, shape, timestamps and metadata.
- **Activity:** the detail view streams what the agent does, newest first: each command with its exit code and duration, files read and written, every click, keypress and typed text, and pauses and resumes. When the agent clicks, a marker flashes on the screen where it clicked. Click a past screen action to see where it happened. Each grid card shows the latest event.

The same log is available in a terminal: `acctl events ID`, or `acctl events -f ID` to keep following.

Watching is passive. The UI takes screenshots with `observe=1` (see [Screen in the API](api.html#screen)), so watching never resumes a paused sandbox and never counts as activity. An agent's idle sandbox still pauses on schedule while you watch. A paused sandbox shows its last frame with a "paused" label.

Coming next: smooth live video, with the option to take over the mouse and keyboard.

The activity log records commands and typed text, so it can contain secrets an agent types. Operators can set `activity.redact_text` to keep only the length of typed text; see [Configuration](configuration.html#activity-log).

## How it stays private

- **Your key stays in acctl.** The browser talks only to acctl on loopback. acctl forwards `/api/*` to acd with your API key added, so the key never reaches the page.
- **Loopback only.** acctl refuses to listen on any other address and answers only requests addressed to `127.0.0.1`, `[::1]` or `localhost`. That blocks DNS-rebinding attacks from other websites.
- **A session per run.** The printed link carries a random token, which acctl swaps for an `HttpOnly`, `SameSite=Strict` cookie. API calls without that cookie, or from another origin, are refused. Every `acctl ui` run starts a new session.
- **Strict page policy.** The page loads no third-party code and runs under a strict Content-Security-Policy. Sandbox metadata is shown as plain text, never as HTML.

The UI shows exactly what your key can see. Other keys' sandboxes stay invisible, as they are in the API.
