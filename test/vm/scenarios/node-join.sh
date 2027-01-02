# shellcheck shell=bash
# vmtest-proves: "cara-agent join" turns a machine with only the package installed into a Ready Node on the overlay that serves a hostname and backs up a Managed volume, with no other settings; a refused or interrupted join changes nothing
# vmtest-needs: s3
# vmtest-server-env:
# vmtest-power-offs: 0
# vmtest-minutes: 12
# vmtest-enrol: manual

P=joined-demo
HOST=web.join.sdc.test
RECORDS=/var/lib/cara-server/dns/extra-records.json
HS_DIR=/opt/cara-vmtest/headscale
HS_URL=http://$VMTEST_SERVER_IP:8082
va=$(vm_for_node node-a)
vb=$(vm_for_node node-b)

hs() { srv "sudo docker exec vt-headscale headscale $*"; }
headscale_up() { hs health >/dev/null 2>&1; }
overlay_ip() { api "/api/v1/nodes/$1" 2>/dev/null | jq -r '.status.network.overlayIP // ""'; }
node_state() { api "/api/v1/nodes/$1" 2>/dev/null | jq -r '.status.state // "absent"'; }
settings() { vm "$1" "sudo grep -vE '^(#|$)' /etc/cara/agent.env"; }
token_for() { ctl "node token create $1" 2>/dev/null; }
# join <vm> <node> <token> runs the command an operator runs, with the token on
# standard input, and prints its output and exit code.
join() { printf '%s\n' "$3" | vm "$1" "sudo cara-agent join --server http://$VMTEST_SERVER_IP:8080 --node $2 2>&1; echo exit=\$?"; }
exit_of() { sed -n 's/^exit=//p' <<<"$1"; }
committed() { [[ -n "$(field "$P" '.status.recovery.committedBackup.backupID // ""')" ]]; }
running() { [[ "$(field "$P" .status.phase)" == Running ]]; }
page() { srv "sudo docker exec vt-client wget -T 5 -qO- http://$HOST/" 2>/dev/null; }
opens() { [[ "$(page)" == hello-from-cara ]]; }
client_online() { srv "sudo docker exec vt-client tailscale status" 2>/dev/null | grep -q node-a; }

# Put back at the end, so the scenarios after this one start from the harness's setup.
# The whole directory: the settings name files beside them.
SAVED=/opt/cara-vmtest/etc-cara-before-node-join
srv "sudo install -d ${SAVED%/*} && sudo cp -a /etc/cara $SAVED"
for v in "$va" "$vb"; do vm "$v" "sudo install -d ${SAVED%/*} && sudo cp -a /etc/cara $SAVED"; done

log "--- J1: cara-server gets Headscale and the Nodes' object store; the Nodes get nothing"
srv "sudo install -d $HS_DIR && sudo mkdir -p ${RECORDS%/*} && echo '[]' | sudo tee $RECORDS >/dev/null"
git show "$sha:deploy/dev/headscale/config.yaml" |
	sed -e "s#^server_url:.*#server_url: $HS_URL#" -e "s#^  extra_records: \[\]#  extra_records_path: $RECORDS#" |
	srv "sudo tee $HS_DIR/config.yaml >/dev/null"
srv "sudo docker run -d --name vt-headscale --restart=always -p 8082:8080 -v $HS_DIR/config.yaml:/etc/headscale/config.yaml:ro -v ${RECORDS%/*}:${RECORDS%/*}:ro -v vt-headscale:/var/lib/headscale headscale/headscale:v0.29.9 serve >/dev/null"
wait_for 60 "Headscale healthy" headscale_up
hs "users create vt-operator" >/dev/null
key="$(hs "preauthkeys create --user 1 --reusable --expiration 24h" | tr -d '[:space:]')"
api_key="$(hs "apikeys create --expiration 24h" | tail -1 | tr -d '[:space:]')"
printf '%s\n' "$key" | srv "sudo sh -c 'umask 077; cat > /etc/cara/preauth.key'"
srv "sudo sh -c 'cat >> /etc/cara/server.env' && sudo systemctl restart cara-server" <<ENV
HEADSCALE_URL=$HS_URL
HEADSCALE_PREAUTH_KEY_FILE=/etc/cara/preauth.key
HEADSCALE_API_URL=$HS_URL
HEADSCALE_API_KEY=$api_key
DNS_RECORDS_FILE=$RECORDS
DNS_BASE_DOMAIN=sdc.test
NODE_S3_ENDPOINT=https://$VMTEST_SERVER_IP:9000
NODE_S3_BUCKET=cara-test
NODE_S3_ACCESS_KEY=$VMTEST_S3_KEY
NODE_S3_SECRET_KEY=$VMTEST_S3_SECRET
NODE_S3_CA_FILE=/opt/cara-vmtest/minio-certs/ca.crt
ENV
server_up() { srv "curl -fsS http://127.0.0.1:8080/api/healthz" >/dev/null 2>&1; }
wait_for 90 "cara-server healthy" server_up
# Back to what the package installs: the harness filled the file in.
for v in "$va" "$vb"; do
	vm "$v" "sudo apt-get purge -y -qq cara-agent >/dev/null 2>&1; sudo rm -rf /etc/cara /var/lib/cara"
	install_package "$v" "$bin" cara-agent
done
expect "J1 a fresh install has no settings of its own" "JOIN_TOKEN_FILE=/etc/cara/join-token" "$(settings "$va")"

log "--- J2: Headscale is down: the join fails, changes nothing and keeps the token"
token="$(token_for node-a)"
srv "sudo docker stop vt-headscale >/dev/null"
out_a="$(join "$va" node-a "$token")"
expect "J2 the join fails" 1 "$(exit_of "$out_a")"
expect "J2 it says the token still works" yes "$(grep -q 'join token is still valid' <<<"$out_a" && echo yes || echo no)"
expect "J2 the settings are untouched" "JOIN_TOKEN_FILE=/etc/cara/join-token" "$(settings "$va")"
expect "J2 the service stays off" disabled "$(vm "$va" "systemctl is-enabled cara-agent" || true)"
srv "sudo docker start vt-headscale >/dev/null"
wait_for 60 "Headscale healthy" headscale_up

log "--- J3: the same token joins once Headscale is back"
t0=$SECONDS
out_a="$(join "$va" node-a "$token")"
observe "J3 seconds the join command took" "$((SECONDS - t0))"
expect "J3 the join succeeds" 0 "$(exit_of "$out_a")"
expect "J3 node-a is Ready" Ready "$(node_state node-a)"
expect "J3 node-a has an overlay address" yes "$([[ "$(overlay_ip node-a)" == 100.64.* ]] && echo yes || echo no)"
expect "J3 the output shows no secret" no "$(grep -qF -e "$token" -e "$VMTEST_S3_SECRET" <<<"$out_a" && echo yes || echo no)"
expect "J3 the settings file is private" "600 root" "$(vm "$va" "sudo stat -c '%a %U' /etc/cara/agent.env")"

log "--- J4: a used token and another Node's token are refused"
out_b="$(join "$vb" node-b "$token")"
expect "J4 node-a's used token on node-b" 1 "$(exit_of "$out_b")"
token="$(token_for node-a)"
out_b="$(join "$vb" node-b "$token")"
expect "J4 a token for node-a on node-b" 1 "$(exit_of "$out_b")"
expect "J4 it names the command for a new token" yes "$(grep -q 'caractl node token create node-b' <<<"$out_b" && echo yes || echo no)"
expect "J4 the settings are untouched" "JOIN_TOKEN_FILE=/etc/cara/join-token" "$(settings "$vb")"

log "--- J5: the joined Node serves a hostname and backs up a Managed volume"
srv "sudo docker run -d --name vt-client --restart=always --cap-add NET_ADMIN --device /dev/net/tun -e TS_USERSPACE=false -e TS_ACCEPT_DNS=true -e TS_AUTHKEY=$key -e TS_HOSTNAME=vt-client -e TS_EXTRA_ARGS=--login-server=$HS_URL tailscale/tailscale:stable >/dev/null"
wait_for 90 "the client device is on the overlay" client_online
srv "cat > /tmp/$P.yaml" <<YAML
apiVersion: caravanserai/v1
kind: Project
metadata:
  name: $P
spec:
  size: Small
  volumes:
    - {name: www, type: Managed}
  services:
    - name: web
      image: busybox:1.36
      command: ["sh", "-c", "echo hello-from-cara > /www/index.html && exec httpd -f -p 80 -h /www"]
      volumeMounts:
        - {name: www, mountPath: /www}
  backup: {interval: 1m}
  ingress:
    - name: web
      host: $HOST
      target: {service: web, port: 80}
      access: {scope: Internal}
YAML
ctl "apply -f /tmp/$P.yaml" >/dev/null
wait_for 180 "$P Running" running || true
wait_for 90 "the device opens http://$HOST/" opens || true
expect "J5 the page opens by hostname" hello-from-cara "$(page)"
wait_for 240 "$P has a committed backup" committed || true
expect "J5 the Managed volume is backed up" yes "$(committed && echo yes || echo no)"

log "--- J6: a revoked Node comes back with the same command"
ctl "node revoke node-a" >/dev/null
out_a="$(join "$va" node-a "$(token_for node-a)")"
expect "J6 the join succeeds again" 0 "$(exit_of "$out_a")"
expect "J6 node-a is Ready" Ready "$(node_state node-a)"
expect "J6 each setting is there once" "" "$(settings "$va" | cut -d= -f1 | sort | uniq -d)"

log "--- cleanup"
ctl "delete project $P" >/dev/null
deleted() { [[ -z "$(api "/api/v1/projects/$P" 2>/dev/null)" ]]; }
wait_for 120 "$P deleted" deleted
for node in node-a node-b; do
	v=$(vm_for_node "$node")
	ctl "node revoke $node" >/dev/null || true
	vm "$v" "sudo apt-get purge -y -qq cara-agent >/dev/null 2>&1; sudo rm -rf /etc/cara /var/lib/cara"
	install_package "$v" "$bin" cara-agent
	vm "$v" "sudo rm -rf /etc/cara && sudo mv $SAVED /etc/cara"
done
srv "sudo docker logs vt-headscale" >"$VMTEST_OUT/logs/headscale.log" 2>&1
srv "sudo docker rm -f vt-client vt-headscale >/dev/null 2>&1; sudo docker volume rm vt-headscale >/dev/null 2>&1" || true
srv "sudo rm -rf /etc/cara && sudo mv $SAVED /etc/cara && sudo systemctl restart cara-server"
wait_for 90 "cara-server healthy" server_up
