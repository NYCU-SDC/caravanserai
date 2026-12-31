---
name: add-resource-kind
description: Add a new resource kind (like Node, Project, Secret, ProjectGroup) to the API, store and caractl.
---

# Add a resource kind

Copy ProjectGroup, the newest and smallest kind. `git show --stat 61c19bd` lists all 31 files it took; use that list as your checklist and look at each file before writing yours.

1. **Types**: `api/v1/projectgroup_types.go` and `api/v1/projectgroup_validation.go`. Give every field `json` and `yaml` tags and a doc comment, because `caractl explain` prints the comments. Validation belongs here, so that server and CLI share it.
2. **Schema**: add the kind to `cmd/schemagen/main.go`, then run `make schemas`.
3. **Store**: an interface in `internal/store/interface.go`, embedded in `Store`; the implementation in a file of its own, like `internal/store/postgres/projectgroup.go`. Kinds share the `resources` table, so CRUD alone needs no migration. A rule the database has to guarantee, such as uniqueness across Projects, does: see migration 010 and `internal/store/postgres/project_hosts.go`.
4. **Handler**: a package like `internal/server/handler/projectgroup`, registered in `cmd/cara-server/main.go`.
5. **Authorization**: decide who may call the routes, in `internal/server/authz`. An agent's token must not reach a route it does not need.
6. **caractl**: a client file and a command file like `internal/cli/client_projectgroup.go` and `internal/cli/cmd_projectgroup.go`, then connect the kind to apply, get, describe, delete, explain and output.
7. **Controller**, only if something has to happen in the background: see rules 5 and 7 in `docs/architecture.md`.
8. **Example and README**: a manifest in `examples/`, and the routes in the README.
9. **Tests**: validation as unit tests; CRUD, conflicts and the CLI in `test/integration/`, like `test/integration/projectgroup_test.go` and `test/integration/projectgroup_cli_test.go`.

Done when the checks in `AGENTS.md` pass and every caractl verb (apply, get, describe, delete, explain) works on the new kind against a running server; the `run-cara` skill starts one.
