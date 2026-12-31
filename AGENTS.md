# Caravanserai (cara)

A lightweight container platform for Docker Compose-style workloads on machines that sit in different networks and share no storage. One Go module, three binaries: `cara-server` (API and controllers), `cara-agent` (one per Node, drives Docker), `caractl` (CLI).

Before changing code, read [docs/architecture.md](docs/architecture.md): which package owns what, how a Project moves through its phases, and the rules that hold it together. [README.md](README.md) covers use: configuration, API routes, manifests.

## Check your change

```bash
make test               # unit tests, including the structure rules
make lint               # the golangci-lint version CI runs
make test-integration   # needs Docker; starts its own PostgreSQL
make schemas            # after changing api/v1; CI fails when schemas/ is stale
```

Some changes need more than that before they merge. Put the result in the PR.

| The change touches | Also run |
|---|---|
| containers, volumes, or what the agent does with them | the matching script in `scripts/e2e/` (one machine, disposable Docker) |
| agent start, restart or enrolment; recovery or relocation; backup or restore; authentication | the matching scenario in `test/vm/` (real hosts, see [its README](test/vm/README.md)), or say in the PR why none applies |
| the `cara-postgres` image | `make test-cara-postgres-image` and `scripts/e2e/postgres-differential.sh` |

`internal/architecture_test.go` fails when a package imports one it must not, when a Project's phase is written without asking the transition table, or when these documents name a file that does not exist. Fix the code or the document. Changing a rule is a design decision: explain it in the PR.

## Conventions the tools do not check

- Imports: standard library, then this module, then third party, separated by blank lines. `v1` is `api/v1`; `pgstore` is `internal/store/postgres`.
- Errors: wrap with lowercase context, `fmt.Errorf("postgres: get node %q: %w", name, err)`. Use a sentinel when callers only ask which error it is, and a type when they need its data. 5xx responses never carry internal detail.
- Logging: `*zap.Logger`, passed as the first constructor argument.
- Interfaces: a controller declares the narrow interface it needs next to its own code, and `internal/server/adapter` implements it. Handlers take the interfaces in `internal/store/interface.go`.
- Files: new code for a resource or topic gets its own file. `store.go`, `loop.go` and the project `handler.go` are already where everybody's PRs collide.
- Migrations: numbers are unique across open PRs, not only on `main`. Two files with the same number stop the server from starting.
- Comments say why, not what.

## Commits and pull requests

- Commits: `<type>: <what changes>`, with the ticket at the end when there is one, as in `fix: re-read a Scheduled Project before starting it (CARA-86)`. Types: feat, fix, refactor, test, docs, ci, chore.
- Branches: `<type>/<ticket>-<short-name>`.
- PRs follow `.github/PULL_REQUEST_TEMPLATE.md` and merge with a merge commit.
- Update or delete the documents a change makes untrue in the same PR.
- This repository is public: no real host names, addresses, accounts or tokens.

`ADR-NNNN` in comments refers to the maintainers' decision records, which are kept outside this repository. Ask the maintainer when the comment itself does not give the reason.
