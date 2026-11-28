# acbench: dev-nested-comp-agents-4g

Run 2026-11-28 17:27:39 to 17:38:59 (UTC).

| Host | |
| --- | --- |
| commit | 02f8786+bench |
| cpu | Intel(R) Xeon(R) CPU E5-2673 v4 @ 2.30GHz |
| cpus | 4 |
| firecracker | Firecracker v1.17.0 |
| go_arch | amd64 |
| go_os | linux |
| kernel | 6.8.0-151-generic |
| mem_total | 16577060 kB |
| virtualization | kvm |

| Suite | Metric | n | p50 | p95 | p99 | max | Notes |
| --- | --- | ---: | ---: | ---: | ---: | ---: | --- |
| create | create (client round trip) | 500 | 30.3 | 36.5 | 41.1 | 45.3 | POST /v1/sandboxes until the response, sandbox configured |
| create | create to first command | 500 | 75.5 | 86.9 | 94.8 | 131 | create, then exec `true`; what an agent waits for |
| create | server startup, warm pool | 500 | 28.0 | 34.0 | 39.0 | 43.0 | startup_ms reported by acd for pool hand-outs |
| exec | exec `true` over HTTP | 1000 | 4.06 | 7.98 | 8.32 | 51.0 | POST /exec round trip on a running sandbox |
| exec | exec `true` over WebSocket | 250 | 7.91 | 8.50 | 8.93 | 9.46 | dial, start, exit; includes the WebSocket handshake |
| files | upload 4 KiB | 250 | 4.01 | 4.24 | 4.83 | 11.3 | PUT /files |
| files | download 4 KiB | 250 | 3.98 | 4.19 | 4.50 | 19.3 | GET /files |
| files | upload 1024 KiB | 50 | 7.91 | 10.6 | 31.1 | 31.1 | PUT /files |
| files | download 1024 KiB | 50 | 13.0 | 16.9 | 24.2 | 24.2 | GET /files |
| fork | snapshot a running sandbox | 5 | 684 | 894 | 894 | 894 | memory and disk, 256 MiB guest; the guest pauses meanwhile |
| fork | fork from a snapshot | 100 | 91.8 | 100 | 108 | 552 | create with from_snapshot until the response |
| fork | fork to first command | 100 | 141 | 153 | 164 | 693 | fork, then exec `true` |
| parallel | 1 at once: each create | 10 | 34.6 | 39.2 | 39.2 | 39.2 | 10 rounds |
| parallel | 1 at once: whole batch to first command | 10 | 76.0 | 81.0 | 81.0 | 81.0 | 10 rounds, wall time |
| parallel | 2 at once: each create | 20 | 39.9 | 49.5 | 53.8 | 53.8 | 10 rounds |
| parallel | 2 at once: whole batch to first command | 10 | 89.6 | 104 | 104 | 104 | 10 rounds, wall time |
| parallel | 4 at once: each create | 40 | 50.0 | 61.2 | 74.5 | 74.5 | 10 rounds |
| parallel | 4 at once: whole batch to first command | 10 | 116 | 131 | 131 | 131 | 10 rounds, wall time |
| parallel | 8 at once: each create | 80 | 126 | 327 | 391 | 391 | 10 rounds |
| parallel | 8 at once: whole batch to first command | 10 | 375 | 449 | 449 | 449 | 10 rounds, wall time |
| parallel | 12 at once: each create | 120 | 418 | 592 | 613 | 621 | 10 rounds |
| parallel | 12 at once: whole batch to first command | 10 | 655 | 690 | 690 | 690 | 10 rounds, wall time |
| desktop | create (client round trip) | 20 | 229 | 266 | 6637 | 6637 | POST /v1/sandboxes until the response, sandbox configured |
| desktop | create to first command | 20 | 337 | 374 | 6958 | 6958 | create, then exec `true`; what an agent waits for |
| desktop | server startup, warm pool | 8 | 24.0 | 6636 | 6636 | 6636 | startup_ms reported by acd for pool hand-outs |
| desktop | server startup, cold restore | 12 | 231 | 245 | 245 | 245 | startup_ms when the pool was empty (restore from the golden snapshot) |
| desktop | screenshot 1280x800 JPEG | 250 | 54.5 | 90.8 | 133 | 347 | GET /screenshot |
| desktop | screenshot 1280x800 PNG | 50 | 41.7 | 46.0 | 50.0 | 50.0 | GET /screenshot |
| desktop | click with screenshot | 100 | 360 | 380 | 410 | 645 | left_click and a JPEG after the 300 ms settle (included) |
| desktop | type 12 characters | 100 | 13.9 | 16.1 | 16.4 | 23.7 | type action, no screenshot |
| desktop | live view: connect to first frame info | 20 | 108 | 1104 | 1109 | 1109 | WebSocket to RFB ServerInit (x11vnc already running after the first) |
| docker | container to first command | 100 | 895 | 1107 | 1366 | 6873 | docker run -d (256 MiB) + docker exec true, via the CLI |
| docker | docker exec `true` | 250 | 87.1 | 101 | 108 | 120 | on a running container, via the CLI |

| Suite | Measure | Value | Notes |
| --- | --- | ---: | --- |
| density | sandboxes held at once | 13.0 sandboxes | 256 MiB guests, each ran a command |
| density | host memory, all VMs (cgroup) | 1109 MiB | memory.current of /sys/fs/cgroup/agent-comp-bench with 13 sandboxes and the warm pool |
| density | host memory per added sandbox | 3.70 MiB | growth of the VMs' cgroup per sandbox (guest RAM is 256 MiB); snapshot pages are shared |

Latencies in milliseconds, nearest-rank percentiles. Raw samples: `results.json`.
