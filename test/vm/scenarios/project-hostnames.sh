# shellcheck shell=bash
# vmtest-proves: A device on the Headscale overlay opens a Project at http://<hostname>/, the name follows the Project to another Node, hostnames outside the base domain are not published, a deleted Project's name is gone, and a ProjectGroup preview opens at its generated hostname until its TTL removes it (CARA-128, CARA-153)
# vmtest-needs:
# vmtest-server-env: GRACE_EXPIRED_RELEASE=true RUNNING_GRACE_PERIOD=1m
# vmtest-power-offs: 0
# vmtest-minutes: 15
# vmtest-enrol: auto

P=hostname-web
HOST=web.pr-45.sdc.test
OUTSIDE=www.example.com
RECORDS=/var/lib/cara-server/dns/extra-records.json
HS_DIR=/opt/cara-vmtest/headscale

va=$(vm_for_node node-a)

hs() { srv "sudo docker exec vt-headscale headscale $*"; }
overlay_ip() { api "/api/v1/nodes/$1" 2>/dev/null | jq -r '.status.network.overlayIP // ""'; }
has_overlay_ip() { [[ "$(overlay_ip "$1")" == 100.64.* ]]; }
phase_on() { [[ "$(field "$P" '.status.phase + "/" + .status.nodeRef')" == "Running/$1" ]]; }
# What the client device sees: the address it resolves, and the page it gets.
client() { srv "sudo docker exec vt-client $*" 2>/dev/null; }
resolved() { client "getent ahostsv4 $1" | awk 'NR == 1 {print $1}'; }
page() { client "wget -T 5 -qO- http://$1/"; }
opens_on() { [[ "$(resolved "$HOST")" == "$(overlay_ip "$1")" && "$(page "$HOST")" == hello-from-cara ]]; }
name_gone() { [[ -z "$(resolved "$HOST")" ]]; }
client_online() { client "tailscale status" | grep -q node-a; }

log "--- S1: a fresh Headscale that reads cara-server's records file"
srv "sudo install -d $HS_DIR && sudo mkdir -p ${RECORDS%/*} && echo '[]' | sudo tee $RECORDS >/dev/null"
git show "$sha:deploy/dev/headscale/config.yaml" |
	sed -e "s#^server_url:.*#server_url: http://$VMTEST_SERVER_IP:8082#" \
		-e "s#^  extra_records: \[\]#  extra_records_path: $RECORDS#" |
	srv "sudo tee $HS_DIR/config.yaml >/dev/null"
srv "sudo docker run -d --name vt-headscale --restart=always -p 8082:8080 -v $HS_DIR/config.yaml:/etc/headscale/config.yaml:ro -v ${RECORDS%/*}:${RECORDS%/*}:ro -v vt-headscale:/var/lib/headscale headscale/headscale:v0.29.2 serve >/dev/null"
headscale_up() { hs health >/dev/null 2>&1; }
wait_for 60 "Headscale healthy" headscale_up
hs "users create cara-node" >/dev/null
key="$(hs "preauthkeys create --user 1 --reusable --expiration 24h" | tr -d '[:space:]')"

log "--- S2: the packaged server and agents join the overlay"
join() {
	printf '%s\n' "$key" | vm "$1" "sudo sh -c 'umask 077; cat > /etc/cara/preauth.key'"
	printf 'HEADSCALE_URL=http://%s:8082\nHEADSCALE_PREAUTH_KEY_FILE=/etc/cara/preauth.key\n%s\n' "$VMTEST_SERVER_IP" "$3" |
		vm "$1" "sudo sh -c 'cat >> /etc/cara/$2.env' && sudo systemctl restart cara-$2"
}
join "$VMTEST_SERVER" server "DNS_RECORDS_FILE=$RECORDS
DNS_BASE_DOMAIN=sdc.test"
for n in node-a node-b; do join "$(vm_for_node "$n")" agent ""; done
for n in node-a node-b; do
	wait_for 120 "$n reports an overlay IP" has_overlay_ip "$n"
	expect "S2 $n has an overlay IP" yes "$(has_overlay_ip "$n" && echo yes || echo no)"
done
srv "sudo docker run -d --name vt-client --restart=always --cap-add NET_ADMIN --device /dev/net/tun -e TS_USERSPACE=false -e TS_ACCEPT_DNS=true -e TS_AUTHKEY=$key -e TS_HOSTNAME=vt-client -e TS_EXTRA_ARGS=--login-server=http://$VMTEST_SERVER_IP:8082 tailscale/tailscale:stable >/dev/null"
wait_for 90 "the client device is on the overlay" client_online

log "--- S3: the device opens the Project by name"
ctl "node set-tier node-a primary" >/dev/null
ctl "node set-tier node-b backup" >/dev/null
srv "cat > /tmp/$P.yaml" <<YAML
apiVersion: caravanserai/v1
kind: Project
metadata:
  name: $P
spec:
  size: Small
  services:
    - name: web
      image: busybox:1.36
      command: ["sh", "-c", "mkdir -p /www && echo hello-from-cara > /www/index.html && exec httpd -f -p 80 -h /www"]
  ingress:
    - name: web
      host: $HOST
      target: {service: web, port: 80}
      access: {scope: Internal}
    - name: outside
      host: $OUTSIDE
      target: {service: web, port: 80}
      access: {scope: Internal}
YAML
expect "S3 the name does not resolve before the Project exists" "" "$(resolved "$HOST")"
ctl "apply -f /tmp/$P.yaml" >/dev/null
wait_for 180 "$P Running on node-a" phase_on node-a
t0=$SECONDS
if wait_for 90 "the device opens http://$HOST/" opens_on node-a; then
	observe "S3 seconds from Running to the page opening" "$((SECONDS - t0))"
fi
expect "S3 the name resolves to node-a" "$(overlay_ip node-a)" "$(resolved "$HOST")"
expect "S3 the page opens on port 80" hello-from-cara "$(page "$HOST")"
expect "S3 only the name below the base domain is published" "$HOST" "$(srv "sudo cat $RECORDS" | jq -r '[.[].name] | join(",")')"

log "--- S4: the Project moves to node-b"
vm "$va" "sudo systemctl stop cara-agent"
t0=$SECONDS
wait_for 420 "$P Running on node-b" phase_on node-b
observe "S4 seconds from node-a stopping to Running on node-b" "$((SECONDS - t0))"
t0=$SECONDS
if wait_for 90 "the device opens http://$HOST/ on node-b" opens_on node-b; then
	observe "S4 seconds from Running on node-b to the page opening" "$((SECONDS - t0))"
fi
expect "S4 the same name resolves to node-b" "$(overlay_ip node-b)" "$(resolved "$HOST")"
expect "S4 the page opens from node-b" hello-from-cara "$(page "$HOST")"

log "--- S5: a cara-server and Headscale restart keeps the name"
srv "sudo systemctl stop cara-server && sudo docker restart vt-headscale >/dev/null"
wait_for 60 "Headscale healthy" headscale_up
expect "S5 the page opens while cara-server is down" hello-from-cara "$(page "$HOST")"
srv "sudo systemctl start cara-server"
server_up() { api /api/v1/nodes >/dev/null 2>&1; }
wait_for 60 "cara-server answers" server_up
wait_for 60 "the device opens http://$HOST/ after the restart" opens_on node-b
expect "S5 the page opens after the restart" hello-from-cara "$(page "$HOST")"

log "--- S6: deleting the Project removes the name"
vm "$va" "sudo systemctl start cara-agent"
ctl "delete project $P" >/dev/null
t0=$SECONDS
if wait_for 120 "the name is gone" name_gone; then
	observe "S6 seconds from delete to the name not resolving" "$((SECONDS - t0))"
fi
expect "S6 the name no longer resolves" "" "$(resolved "$HOST")"

log "--- S7: a ProjectGroup preview opens at its generated name, then expires"
PV=hostname-pr-99
PV_HOST=web.pr-99.preview.sdc.test
srv "cat > /tmp/$PV-group.yaml" <<YAML
apiVersion: caravanserai/v1
kind: ProjectGroup
metadata:
  name: hostname-preview
spec:
  baseDomain: preview.sdc.test
  lifecycle:
    ttlByEnvironment:
      preview: 2m
YAML
srv "cat > /tmp/$PV.yaml" <<YAML
apiVersion: caravanserai/v1
kind: Project
metadata:
  name: $PV
  labels:
    caravanserai.io/environment: preview
    caravanserai.io/variant: pr-99
spec:
  groupRef: hostname-preview
  size: Small
  services:
    - name: web
      image: busybox:1.36
      command: ["sh", "-c", "mkdir -p /www && echo hello-from-cara > /www/index.html && exec httpd -f -p 80 -h /www"]
  ingress:
    - name: web
      target: {service: web, port: 80}
YAML
preview_opens() { [[ "$(page "$PV_HOST")" == hello-from-cara ]]; }
preview_gone() { [[ -z "$(resolved "$PV_HOST")" ]] && ! project "$PV" >/dev/null; }
ctl "apply -f /tmp/$PV-group.yaml" >/dev/null
t0=$SECONDS
ctl "apply -f /tmp/$PV.yaml" >/dev/null
if wait_for 110 "the device opens http://$PV_HOST/" preview_opens; then
	observe "S7 seconds from apply to the preview opening" "$((SECONDS - t0))"
fi
expect "S7 the preview opens at the name the Group generates" hello-from-cara "$(page "$PV_HOST")"
if wait_for 240 "the preview and its name are gone" preview_gone; then
	observe "S7 seconds from apply to the 2m preview being gone" "$((SECONDS - t0))"
fi
expect "S7 the expired preview's name no longer resolves" "" "$(resolved "$PV_HOST")"
expect "S7 the expired preview has no container left" 0 \
	"$(for v in "${VMTEST_NODE_VMS[@]}"; do vm "$v" "sudo docker ps -aq --filter label=cara.project=$PV"; done | grep -c .)"
ctl "delete projectgroup hostname-preview" >/dev/null

log "--- cleanup"
srv "sudo docker logs vt-headscale" >"$VMTEST_OUT/logs/headscale.log" 2>&1
srv "sudo docker logs vt-client" >"$VMTEST_OUT/logs/client.log" 2>&1
srv "sudo docker rm -f vt-client vt-headscale >/dev/null 2>&1; sudo docker volume rm vt-headscale >/dev/null 2>&1" || true
