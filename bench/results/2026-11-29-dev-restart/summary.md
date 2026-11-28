# acd restart under load

Host tag: `dev-nested-comp-agents`. 2026-11-28T21:39Z. VMs capped at 7168 MiB (cgroup agent-comp-restart).
Base sandboxes: 1 vCPU / 128 MiB; each run also has 2 desktop(s) at 1 GiB. Networking on.
checkpoint_s is SIGTERM until acd exited (every sandbox saved); start_s is start until /healthz answers, which happens after every sandbox is restored.

| Sandboxes | Guest memory saved | Concurrency | Checkpoint | Start with restore | MiB/s saved | All restored and working |
| ---: | ---: | ---: | ---: | ---: | ---: | --- |
| 8 + 2 | 3072 MiB | 1 | 16.4 s | 3.3 s | 187 | yes |
| 8 + 2 | 3072 MiB | 2 | 30.0 s | 1.5 s | 102 | yes |
| 8 + 2 | 3072 MiB | 4 | 11.9 s | 0.9 s | 258 | yes |
| 16 + 2 | 4096 MiB | 1 | 18.2 s | 4.6 s | 225 | yes |
| 16 + 2 | 4096 MiB | 2 | 18.6 s | 2.0 s | 220 | yes |
| 16 + 2 | 4096 MiB | 4 | 31.2 s | 1.4 s | 131 | yes |
| 30 + 2 | 5888 MiB | 1 | 28.0 s | 10.0 s | 210 | yes |
| 30 + 2 | 5888 MiB | 2 | 26.2 s | 5.2 s | 225 | yes |
| 30 + 2 | 5888 MiB | 4 | 38.8 s | 3.0 s | 152 | yes |
