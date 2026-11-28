# Your first computer

Use an existing acd service and the acctl CLI to create a sandbox, execute code, and clean up. Operators setting up the service for the first time should follow [Deployment](deploy.html).

## Before you start

You need a reachable API endpoint, a bearer key issued by its operator, and acctl built from this repository. The server needs Linux with KVM; the client does not boot VMs locally.

Download `acctl` for your machine from the [latest release](https://github.com/mondeep31/agent-comp/releases/latest) (`acctl-<version>-darwin-arm64.tar.gz` for an Apple Silicon Mac, `-linux-amd64` for Linux, and so on), or build it with `go build -o acctl ./cmd/acctl`.

```sh
tar -xzf acctl-*.tar.gz && mv acctl-*/acctl .
export AC_URL=https://agents.tryfleet.app   # or your own deployment
# Set AC_API_KEY through your secret manager or a private shell session.
```

On macOS, a file downloaded with a browser is quarantined because `acctl` isn't signed by Apple: run `xattr -d com.apple.quarantine acctl` once (files fetched with `curl` aren't affected).

`https://agents.tryfleet.app` is the project's development instance; its operator issues the keys. To run your own, follow [Deployment](deploy.html).

## Create and run

```sh
id=$(./acctl create -q)
./acctl sh "$id" 'echo hello from $(hostname)'
echo 'print(2+2)' | ./acctl put "$id" - /work/main.py
./acctl exec "$id" -- python3 /work/main.py
```

Each API key name owns its own resources. Other names cannot enumerate or access your sandbox. Ask the operator for a key of your own rather than sharing one, so your sandboxes, quotas and revocation stay separate.

## Watch it

```sh
./acctl ui
```

opens a local page with every sandbox your key owns, a live activity timeline, and, for desktop sandboxes, the screen, a smooth live view and the option to take control. See [Watching agents](ui.html).

## Clean up

```sh
./acctl rm "$id"
```

Sandboxes also stop when their TTL expires. Idle sandboxes pause and resume automatically when you next use them. A daemon restart or crash keeps sandboxes running, and a planned host reboot saves and restores them; a host crash does not, so keep important files elsewhere.

## Choose your next path

- [MCP integration](mcp.html): expose computers as tools to your agent.
- [API reference](api.html): create, execute, stream, transfer files, and fork snapshots.
- [Lifecycle](lifecycle.html): understand pause, expiry, snapshots, and restart behavior.
