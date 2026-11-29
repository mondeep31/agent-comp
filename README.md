

# agent-comp

[![ci](https://github.com/mondeep31/agent-comp/actions/workflows/ci.yml/badge.svg)](https://github.com/mondeep31/agent-comp/actions/workflows/ci.yml)
[![docs](https://github.com/mondeep31/agent-comp/actions/workflows/docs.yml/badge.svg)](https://mondeep31.github.io/agent-comp/)
[![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![release](https://img.shields.io/github/v/release/mondeep31/agent-comp)](https://github.com/mondeep31/agent-comp/releases/latest)


https://github.com/user-attachments/assets/86eaf665-c322-421d-9cd1-d426c6a6c529



<sub>The demo (with sound): an agent gets a desktop computer, browses, saves a file, and a person takes control from `acctl ui`.</sub>

Computers for AI agents, in a snap. Each agent gets its own Firecracker microVM: a full Linux machine with hardware-level isolation, created from a memory snapshot in tens of milliseconds.

- `acd`: Go daemon. Runs the microVMs, the warm pool, networking, and the REST/WebSocket and MCP APIs.
- `acctl`: Go CLI for the API, the stdio MCP bridge, and `acctl ui`, a local web page for watching agents: live screens, an activity timeline, and a live view where a person can take control.
- `agentd`: Rust guest agent (PID 1 in every microVM). Serves exec, file, screen and live-view operations over vsock.

Agents connect over MCP or the HTTP/WebSocket API; a deployment of this repository serves the development instance at `https://agents.tryfleet.app`.

## Get it

From the [latest release](https://github.com/mondeep31/agent-comp/releases/latest):

- **Use a server:** download `acctl` for your machine (macOS or Linux, arm64 or x86_64), set `AC_URL` and `AC_API_KEY`, then `acctl create`, `acctl ui`, or `acctl mcp` for MCP clients. See the [quickstart](website/content/quickstart.md).
- **Run your own:** `agent-comp-<version>-linux-amd64.tar.gz` holds the server, the installer and the image builders, for any Linux x86_64 host with KVM. See [install from a release](docs/DEPLOY.md#from-a-release).
- **Connect Claude Code** to a server:
  `claude mcp add --transport http agent-comp https://<server>/v1/mcp --header "Authorization: Bearer $AC_API_KEY"`

Every release binary is tested end to end against a live server with [`scripts/test/client-e2e.sh`](scripts/test/client-e2e.sh). Changes: [`CHANGELOG.md`](CHANGELOG.md).

## Numbers

Measured with [`acbench`](cmd/acbench) through the public API: 4 vCPU and a
4 GiB memory cap, on a dev host that runs Firecracker under **nested**
virtualization. Bare metal should be faster.

| | p50 | p99 | Docker, same host |
| --- | ---: | ---: | ---: |
| New sandbox to its first command | **75.5 ms** | 94.8 ms | 895 ms |
| Run a command in a running sandbox | **4.06 ms** | 8.32 ms | 87.1 ms |
| Fork a running sandbox (memory and disk) | 91.8 ms | 108 ms | n/a |
| Host memory per extra idle sandbox | 3.7 MiB | | |

![agent-comp vs Docker](bench/results/2026-11-28-dev-nested-4g/vs-docker.svg)

Method, caveats, parallel scaling and raw samples: [`docs/BENCHMARKS.md`](docs/BENCHMARKS.md).
Reproduce on any KVM host: `sudo TAG=my-host scripts/host/bench.sh bench/results/my-run`.

Documentation: [agent-comp docs](https://mondeep31.github.io/agent-comp/).

Plan: [`docs/PLAN.md`](docs/PLAN.md). Measured numbers: [`docs/BENCHMARKS.md`](docs/BENCHMARKS.md). Agents working on this repo: read [`AGENTS.md`](AGENTS.md).

## Development

MicroVMs need Linux with KVM. Development happens on a Mac, and everything that touches KVM runs on the dev host over Tailscale (`ssh comp-agent`).

```bash
make help              # list targets
make remote-lint       # sync the tree to the dev host and lint Go, Rust and protobuf there
make remote-test       # unit tests on the dev host
make remote-build      # build acd, acctl and agentd on the dev host
make remote-integration  # KVM integration tests on the dev host
```

Host prerequisites (installed on `comp-agents`): Firecracker and jailer, Go, Rust with the `x86_64-unknown-linux-musl` target, `buf`, `protoc-gen-go`, `golangci-lint`, `protobuf-compiler`, `musl-tools`.

Regenerate protobuf code with `make remote-proto` and copy `gen/` back, or run `make proto` anywhere `buf` and `protoc-gen-go` are installed.

## License

Apache-2.0, see [`LICENSE`](LICENSE). The vendored noVNC viewer in
`internal/ui/static/vendor/novnc` keeps its own licences (MPL-2.0 for the
noVNC core, MIT for pako), and xterm.js 5.5.0 in
`internal/ui/static/vendor/xterm` keeps its MIT licence.
