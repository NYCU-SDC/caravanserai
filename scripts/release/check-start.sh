#!/usr/bin/env bash
# Installs the packages on this machine, starts the services the way the README
# tells an operator to, joins the machine as a Node with one token, and runs a
# Project on it. check-install.sh checks the files; this checks that they work.
#
#   sudo scripts/release/check-start.sh <dir> <arch>
#
# It needs systemd and Docker, and it changes the machine: it is for a
# throwaway one, such as the release workflow's runner. Nothing is cleaned up.
set -euo pipefail
dir="$(cd "$1" && pwd)" arch=$2
cd /

fail() {
	echo "FAIL  $1" >&2
	journalctl -u cara-server -u cara-agent --no-pager -n 80 >&2 || true
	exit 1
}
ok() { echo "ok    $1"; }
wait_for() { # <seconds> <what> <command...>
	local limit=$1 what=$2; shift 2
	local end=$((SECONDS + limit))
	until "$@" >/dev/null 2>&1; do
		((SECONDS < end)) || fail "$what: not within ${limit}s"
		sleep 2
	done
	ok "$what"
}

if dpkg-query -W -f '${Status}\n' cara-server cara-agent 2>/dev/null | grep -q ' installed$'; then
	echo "cara is already installed here; refusing to touch it" >&2
	exit 2
fi
DEBIAN_FRONTEND=noninteractive apt-get install -y -qq \
	"$dir"/cara-server_*_"$arch".deb "$dir"/cara-agent_*_"$arch".deb "$dir"/caractl_*_"$arch".deb >/dev/null

docker run -d --name cara-check-postgres -p 127.0.0.1:5432:5432 \
	-e POSTGRES_USER=cara -e POSTGRES_PASSWORD=cara -e POSTGRES_DB=caravanserai postgres:16 >/dev/null
# Over TCP: the server that initializes the database listens only on the socket.
wait_for 60 "PostgreSQL answers" docker exec cara-check-postgres pg_isready -h 127.0.0.1 -U cara
echo 'DATABASE_URL=postgresql://cara:cara@127.0.0.1:5432/caravanserai?sslmode=disable' >>/etc/cara/server.env
systemctl enable --now cara-server
wait_for 60 "cara-server is healthy" curl -fsS http://127.0.0.1:8080/api/healthz

export CARA_TOKEN
CARA_TOKEN="$(cat /etc/cara/break-glass-token)"
# No overlay here, so the agent has to be told its address.
echo 'AGENT_ADVERTISE_IP=127.0.0.1' >>/etc/cara/agent.env
caractl node token create check-node 2>/dev/null |
	cara-agent join --server http://127.0.0.1:8080 --node check-node || fail "cara-agent join"
ok "the machine joined with one token"

manifest="$(mktemp)"
cat >"$manifest" <<'YAML'
apiVersion: caravanserai/v1
kind: Project
metadata:
  name: check-web
spec:
  services:
    - name: web
      image: nginx:1.27-alpine
YAML
caractl apply -f "$manifest" >/dev/null || fail "caractl apply"
running() { caractl get projects check-web -o json | jq -e '.status.phase == "Running"'; }
wait_for 120 "a Project runs on the Node" running

# A restart must find everything again: the settings, the identity, the Project.
before="$(docker ps -q --filter name=check-web)"
systemctl restart cara-server cara-agent
wait_for 60 "cara-server is healthy after a restart" curl -fsS http://127.0.0.1:8080/api/healthz
ready() { [[ "$(systemctl is-active cara-agent)" == active ]] && caractl node probe check-node; }
wait_for 60 "cara-server reaches the agent after a restart" ready
[[ -n "$before" && "$(docker ps -q --filter name=check-web)" == "$before" ]] || fail "the restart replaced the container"
ok "the restart left the container alone"
echo "all checks passed"
