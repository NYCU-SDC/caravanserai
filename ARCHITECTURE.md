# Architecture

What lives where, and the rules that keep it working. For how to use cara, see the [README](README.md).

## The picture

```text
caractl ──HTTP──▶ cara-server ──SQL──▶ PostgreSQL
                    │     ▲
   signed requests  │     │  register, heartbeat, poll, report
 (logs, port-forward)     │
                    ▼     │
                  cara-agent ──▶ Docker on that Node
                        └──────▶ S3 (backups)
```

The server decides, the agent acts. The server never touches Docker; it writes the wanted state to PostgreSQL. Each agent polls for the Projects assigned to its Node, makes Docker match, and reports what it sees. A Node can be offline for a while without anything on it stopping.

The agent calls the server for everything except logs and port-forward, which the server requests from the agent. Agents accept only requests the server has signed.

## Packages

| Package | Owns |
|---|---|
| `api/v1` | Types shared by all three binaries, validation, and the phase transition table. Imports nothing from this module |
| `internal/store` | The store interfaces and their errors |
| `internal/store/postgres` | The only implementation, with its migrations |
| `internal/server/handler` | HTTP routes, one package per resource |
| `internal/server/auth`, `internal/server/authz` | Who is calling, and what they may do |
| `internal/server/controller` | Background loops: node health, scheduling, rescheduling, termination |
| `internal/server/adapter` | Implements the controllers' interfaces on top of the store. The rules for assigning, releasing and moving a Project are here |
| `internal/server/agentdialer` | The only way the server reaches an agent: finds the address, signs the request |
| `internal/server/leaderlease` | Leader lease in S3. Not wired into the server yet |
| `internal/agent` | The agent's main loop and its API client |
| `internal/agent/docker` | Everything that calls Docker |
| `internal/agent/volume`, `internal/agent/backup`, `internal/agent/restore` | Managed volume directories, their S3 backups, and putting them back |
| `internal/agent/pgbackrest`, `internal/agent/pgbackup` | Incremental PostgreSQL backups with pgBackRest |
| `internal/agent/proxy` | Ingress on the Node |
| `internal/agentauth`, `internal/agent/identity` | Signatures on server requests; the Node's own token |
| `internal/overlay`, `internal/headscale` | Joining the Headscale network, and administering it |
| `internal/cli` | caractl |
| `cmd` | Reads configuration and connects the parts |

Which package may import which is enforced by `internal/architecture_test.go`. In short: server, agent and CLI never import each other, and only the adapter knows the store is PostgreSQL.

## The life of a Project

```text
           scheduler              agent
 Pending ─────────────▶ Scheduled ─────▶ Running
    ▲                       │               │
    │   Node lost, or       ├──▶ Failed ◀───┤   agent
    └── recovery gave up ───┴───────┴───────┘

 any of these ──delete──▶ Terminating ──agent──▶ Terminated ──▶ gone
```

`api/v1/phase_transition.go` lists who may make each move. A move that is not listed is refused.

## Rules that are easy to break

1. **Ask the table before writing a phase.** Call `v1.PhaseTransitionAllowed` on the same snapshot you are about to change. A test checks this.
2. **Reports from an agent are fenced.** After a Project moves, its old agent may still be reporting. Use the store methods that take an `AssignmentRef` or a UID. `UpdateProject`, `UpdateProjectStatus`, `PatchProjectCondition` and `ClearProjectCondition` check nothing and remain only for old tests.
3. **Only the owner says something is gone.** A timeout never proves that containers stopped or data was removed. Terminating ends when the agent reports it.
4. **When unsure about data, stop.** The agent refuses to start a database it cannot restore rather than start it empty.
5. **A reconcile can run at any time, any number of times.** The event bus only makes it run sooner; periodic polling is what guarantees it runs.
6. **Reach agents through `agentdialer`.** A URL built by hand is unsigned and will be refused.
7. **Register a new controller twice**: in `cmd/cara-server/main.go` and in `test/integration/controllerhelper/suite.go`. Otherwise the tests and the real server run different sets.
