---
name: run-cara
description: Run cara locally and check a change in the real programs. Use to start or stop the server and agent, deploy an example Project, or reproduce a bug that tests do not show.
---

# Run cara locally

The agent drives the Docker daemon it is given and removes `cara`-labelled containers it does not recognise. If this machine already runs a cara-agent, or `docker ps -a --filter label=cara.project` lists anything, use a script in `scripts/e2e/` instead: those bring their own Docker.

Run everything from the repository root, in one shell.

## Start

```bash
make build
make dev-up     # PostgreSQL, Headscale and MinIO; creates .env on first use

run=$(mktemp -d /tmp/cara-dev.XXXXXX); echo "$run"
(umask 077 && openssl rand -base64 32 > "$run/admin-token")
export CARA_TOKEN="$(cat "$run/admin-token")"

BREAK_GLASS_TOKEN_FILE="$run/admin-token" \
DATABASE_URL="postgresql://postgres:password@localhost:5432/caravanserai?sslmode=disable" \
  ./bin/cara-server > "$run/server.log" 2>&1 & server=$!
curl -sf --retry 20 --retry-delay 1 --retry-connrefused http://localhost:8080/api/healthz

(umask 077 && ./bin/caractl node token create dev-node > "$run/join-token")
cat > "$run/agent.yaml" <<EOF
server_url: http://localhost:8080
node_name: dev-node
advertise_ip: 127.0.0.1
data_root: $run/data
join_token_file: $run/join-token
EOF
./bin/cara-agent --config "$run/agent.yaml" > "$run/agent.log" 2>&1 & agent=$!
./bin/caractl wait node dev-node --for=phase=Ready --timeout 90s
```

Started means the last command exits 0. A new Node can stay `NotReady` for about half a minute, until its first heartbeat.

- Set `data_root` in the file. The `AGENT_DATA_ROOT` environment variable is not read, and the default, `/var/lib/cara`, needs root.
- Values in `.env` win over the shell's. If `.env` sets `DATABASE_URL`, change it there.
- A port is taken: set `POSTGRES_PORT`, `MINIO_PORT` or `MINIO_CONSOLE_PORT` in `.env`, and use the same PostgreSQL port in `DATABASE_URL`. The server needs 8080, the agent 9090 and 8081, Headscale 8082.

## Check

```bash
./bin/caractl apply -f examples/nginx-project.yaml
./bin/caractl wait project nginx-demo --for=phase=Running --timeout 90s
docker ps --filter label=cara.project=nginx-demo
./bin/caractl logs nginx-demo/web

./bin/caractl delete project nginx-demo
./bin/caractl wait project nginx-demo --for=delete --timeout 60s
docker ps -aq --filter label=cara.project=nginx-demo      # prints nothing
docker network ls -q --filter name=cara-nginx-demo        # prints nothing
```

Then do the same with a manifest that uses what you changed. The change is checked when you have seen its effect in `caractl` or Docker, and deletion leaves nothing behind.

When a Project does not reach `Running`, `./bin/caractl describe project <name>` gives the reason, and `$run/agent.log` the detail.

## Stop

```bash
kill $agent $server
make dev-down      # keeps the database; make dev-reset wipes it
rm -rf "$run"
```

After switching to a branch with other migrations, run `make dev-reset`.
