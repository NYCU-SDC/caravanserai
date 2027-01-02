# shellcheck shell=bash
# vmtest-proves: A device that has only WireGuard opens a Project at http://<hostname>/ through one gateway that is on both WireGuard and the Headscale overlay, the name follows the Project to another Node, a name without a Project gives an error page instead of looping, and the gateway comes back by itself after a reboot
# vmtest-needs:
# vmtest-server-env: GRACE_EXPIRED_RELEASE=true RUNNING_GRACE_PERIOD=1m
# vmtest-power-offs: 0
# vmtest-minutes: 20
# vmtest-enrol: auto
#
# The gateway is the server VM: wg-quick, tailscaled and nginx as host services.
# The device is a container on node-a's VM. Its only route is to the server VM,
# so a page that opens there came through the gateway.

P=gateway-web
HOST=web.pr-45.sdc.test
DOMAIN=sdc.test
GW=10.99.0.1
RECORDS=/var/lib/cara-server/dns/extra-records.json
HS_DIR=/opt/cara-vmtest/headscale
S=$VMTEST_SERVER_IP

va=$(vm_for_node node-a)

hs() { srv "sudo docker exec vt-headscale headscale $*"; }
overlay_ip() { api "/api/v1/nodes/$1" 2>/dev/null | jq -r '.status.network.overlayIP // ""'; }
has_overlay_ip() { [[ "$(overlay_ip "$1")" == 100.64.* ]]; }
phase_on() { [[ "$(field "$P" '.status.phase + "/" + .status.nodeRef')" == "Running/$1" ]]; }
dev() { vm "$va" "sudo docker exec vt-device $*" 2>/dev/null; }
page() { dev "curl -s -m 8 http://$1/"; }
code() { dev "curl -s -m 8 -o /dev/null -w %{http_code} http://$1/"; }
# The Node that served the page, as the gateway saw it.
served_by() { dev "curl -s -m 8 -o /dev/null -D - http://$HOST/" | tr -d '\r' | awk -F': ' 'tolower($1) == "x-cara-upstream" {print $2}'; }
opens_on() { [[ "$(served_by)" == "$(overlay_ip "$1"):80" && "$(page "$HOST")" == hello-from-cara ]]; }
opens() { [[ "$(page "$HOST")" == hello-from-cara ]]; }
# The wildcard sends such a name back to the gateway, which must refuse it.
no_project() { [[ "$(code "$HOST")" == 404 ]]; }
yesno() { "$@" >/dev/null 2>&1 && echo yes || echo no; }

log "--- S1: Headscale, and a DNS server standing in for a public wildcard record"
# *.sdc.test always answers the gateway, whether or not a Project has the name.
# Headscale forwards names it does not publish to it, as it would to public DNS.
# -C /dev/null: the packaged config answers only the local subnet.
srv "sudo docker run -d --name vt-dns --restart=always -p $S:53:53/udp -p $S:53:53/tcp alpine:3.20 sh -c 'apk add -q dnsmasq && exec dnsmasq -k -C /dev/null --no-resolv --server=1.1.1.1 --address=/$DOMAIN/$GW' >/dev/null"
srv "sudo install -d $HS_DIR && sudo mkdir -p ${RECORDS%/*} && echo '[]' | sudo tee $RECORDS >/dev/null"
git show "$sha:deploy/dev/headscale/config.yaml" |
	sed -e "s#^server_url:.*#server_url: http://$S:8082#" \
		-e "s#^  extra_records: \[\]#  extra_records_path: $RECORDS#" \
		-e "s#^    global: \[\]#    global: [$S]#" \
		-e "s#^  override_local_dns: false#  override_local_dns: true#" |
	srv "sudo tee $HS_DIR/config.yaml >/dev/null"
observe "S1 Headscale's upstream DNS" "$(srv "sudo grep 'global:' $HS_DIR/config.yaml" | tr -s ' \n' ' ')"
srv "sudo docker run -d --name vt-headscale --restart=always -p 8082:8080 -v $HS_DIR/config.yaml:/etc/headscale/config.yaml:ro -v ${RECORDS%/*}:${RECORDS%/*}:ro -v vt-headscale:/var/lib/headscale headscale/headscale:v0.29.9 serve >/dev/null"
headscale_up() { hs health >/dev/null 2>&1; }
wait_for 60 "Headscale healthy" headscale_up
hs "users create cara-node" >/dev/null
key="$(hs "preauthkeys create --user 1 --reusable --expiration 24h" | tr -d '[:space:]')"

log "--- S2: the packaged server and agents join the overlay"
join() {
	printf '%s\n' "$key" | vm "$1" "sudo sh -c 'umask 077; cat > /etc/cara/preauth.key'"
	printf 'HEADSCALE_URL=http://%s:8082\nHEADSCALE_PREAUTH_KEY_FILE=/etc/cara/preauth.key\n%s\n' "$S" "$3" |
		vm "$1" "sudo sh -c 'cat >> /etc/cara/$2.env' && sudo systemctl restart cara-$2"
}
join "$VMTEST_SERVER" server "DNS_RECORDS_FILE=$RECORDS
DNS_BASE_DOMAIN=$DOMAIN"
for n in node-a node-b; do join "$(vm_for_node "$n")" agent ""; done
for n in node-a node-b; do
	wait_for 120 "$n reports an overlay IP" has_overlay_ip "$n"
	expect "S2 $n has an overlay IP" yes "$(yesno has_overlay_ip "$n")"
done
# A Node an earlier scenario revoked keeps its old address in cara-server, and
# the other Node may have been given the same one: the move below would pass
# without anything moving.
both_ready() { [[ "$(api /api/v1/nodes/node-a | jq -r .status.state)/$(api /api/v1/nodes/node-b | jq -r .status.state)" == Ready/Ready && "$(overlay_ip node-a)" != "$(overlay_ip node-b)" ]]; }
wait_for 60 "both Nodes Ready at different addresses" both_ready
expect "S2 both Nodes are Ready at different addresses" yes "$(yesno both_ready)"
both_ready || return 0

log "--- S3: the gateway joins WireGuard and the overlay"
srv "sudo sh -c 'apt-get update -qq; DEBIAN_FRONTEND=noninteractive apt-get install -y -qq wireguard-tools nginx bind9-dnsutils' >/dev/null 2>&1; curl -fsSL https://tailscale.com/install.sh | sudo sh >/dev/null 2>&1; command -v wg-quick nginx tailscale"
gw_key=$(srv "wg genkey"); dev_key=$(srv "wg genkey")
gw_pub=$(srv "echo $gw_key | wg pubkey"); dev_pub=$(srv "echo $dev_key | wg pubkey")
srv "sudo sh -c 'umask 077; cat > /etc/wireguard/wg0.conf'" <<WG
[Interface]
Address = $GW/24
ListenPort = 51820
PrivateKey = $gw_key

[Peer]
PublicKey = $dev_pub
AllowedIPs = 10.99.0.2/32
WG
# --accept-dns is needed: without it 100.100.100.100 knows none of the names
# Headscale publishes. It also routes the host's own DNS through tailscaled.
srv "sudo systemctl enable --now wg-quick@wg0 >/dev/null 2>&1; sudo tailscale up --login-server=http://$S:8082 --authkey=$key --hostname=vt-gateway --accept-dns=true"
srv "sudo tee /etc/nginx/sites-available/cara-gateway >/dev/null" <<'NGINX'
map $http_upgrade $cara_connection { default upgrade; '' ''; }

server {
    listen 10.99.0.1:80 default_server;
    return 404;
}

server {
    listen 10.99.0.1:80;
    server_name .sdc.test;

    # A name no Project has goes to public DNS, whose wildcard answers this
    # gateway. Without this the request would go round until nginx runs out of
    # connections.
    if ($http_x_cara_gateway) { return 404; }

    resolver 100.100.100.100 valid=5s ipv6=off;
    location / {
        proxy_pass http://$host;
        proxy_http_version 1.1;
        proxy_connect_timeout 5s;
        proxy_set_header Host $host;
        proxy_set_header X-Cara-Gateway 1;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $cara_connection;
        add_header X-Cara-Upstream $upstream_addr always;
    }
}
NGINX
# nginx cannot bind the WireGuard address before the interface exists.
srv "sudo mkdir -p /etc/systemd/system/nginx.service.d && printf '[Unit]\nWants=wg-quick@wg0.service\nAfter=wg-quick@wg0.service tailscaled.service\n' | sudo tee /etc/systemd/system/nginx.service.d/cara-gateway.conf >/dev/null; sudo rm -f /etc/nginx/sites-enabled/default; sudo ln -s /etc/nginx/sites-available/cara-gateway /etc/nginx/sites-enabled/; sudo systemctl daemon-reload; sudo nginx -t 2>&1 | tail -1; sudo systemctl enable nginx >/dev/null 2>&1; sudo systemctl restart nginx"
expect "S3 nginx runs" active "$(srv "systemctl is-active nginx")"
expect "S3 the gateway still resolves public names" yes "$(yesno srv "getent hosts ghcr.io")"

log "--- S4: a device with WireGuard and nothing else"
vm "$va" "sudo modprobe wireguard; sudo docker run -d --name vt-device --cap-add NET_ADMIN --dns $S alpine:3.20 sleep infinity >/dev/null; sudo docker exec --user root vt-device sh -c 'echo nameserver 1.1.1.1 > /etc/resolv.conf; apk add -q curl wireguard-tools-wg iproute2; echo nameserver $S > /etc/resolv.conf'"
vm "$va" "sudo docker exec -i vt-device sh -s" <<DEV
set -e
umask 077
echo "$dev_key" > /wg.key
gw=\$(ip route show default | awk '{print \$3}')
ip route add $S/32 via \$gw
ip route del default
ip link add wg0 type wireguard
wg set wg0 private-key /wg.key peer "$gw_pub" endpoint $S:51820 allowed-ips $GW/32 persistent-keepalive 25
ip addr add 10.99.0.2/32 dev wg0
ip link set wg0 up mtu 1380
ip route add $GW/32 dev wg0
DEV
observe "S4 the device's routes" "$(dev "ip route" | tr '\n' ';')"
expect "S4 the device reaches the gateway over WireGuard" yes "$(yesno dev "ping -c 2 -W 3 $GW")"
for n in node-a node-b; do
	expect "S4 the device cannot reach $n directly" no "$(yesno dev "curl -s -m 5 -o /dev/null http://$(overlay_ip "$n")/")"
done

resolves=$(dev "curl -s -m 8 -o /dev/null -w %{remote_ip} http://$HOST/")
expect "S4 the name resolves to the gateway" "$GW" "$resolves"
if [[ "$resolves" != "$GW" ]]; then
	log "nothing below can pass without that; stopping here"
	return 0
fi

log "--- S5: the device opens the Project by name"
ctl "node set-tier node-a primary" >/dev/null
ctl "node set-tier node-b backup" >/dev/null
expect "S5 a name no Project has gives an error page" yes "$(yesno no_project)"
observe "S5 status and seconds for that name" "$(dev "curl -s -m 20 -o /dev/null -w %{http_code}/%{time_total} http://$HOST/")"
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
      command: ["sh", "-c", "mkdir -p /www && echo hello-from-cara > /www/index.html && head -c 3000000 /dev/zero > /www/big && exec httpd -f -p 80 -h /www"]
  ingress:
    - name: web
      host: $HOST
      target: {service: web, port: 80}
      access: {scope: Internal}
YAML
ctl "apply -f /tmp/$P.yaml" >/dev/null
wait_for 180 "$P Running on node-a" phase_on node-a
expect "S5 the Project runs on node-a" yes "$(yesno phase_on node-a)"
t0=$SECONDS
observe "S5 what the gateway resolves the name to" "$(srv "dig +short @100.100.100.100 $HOST")"
wait_for 90 "the device opens http://$HOST/" opens_on node-a && observe "S5 seconds from Running to the page opening" "$((SECONDS - t0))"
expect "S5 the page opens" hello-from-cara "$(page "$HOST")"
expect "S5 it came from node-a" "$(overlay_ip node-a):80" "$(served_by)"
expect "S5 a 3 MB file arrives whole" 3000000 "$(dev "curl -s -m 30 http://$HOST/big -o /dev/null -w %{size_download}")"
expect "S5 a host outside the domain is refused" 404 "$(dev "curl -s -m 8 -o /dev/null -w %{http_code} -H 'Host: www.example.com' http://$GW/")"

log "--- S6: the Project moves to node-b"
vm "$va" "sudo systemctl stop cara-agent"
t0=$SECONDS
wait_for 420 "$P Running on node-b" phase_on node-b
t1=$SECONDS
wait_for 90 "the device opens http://$HOST/ from node-b" opens_on node-b && {
	observe "S6 seconds from Running on node-b to the page opening" "$((SECONDS - t1))"
	observe "S6 seconds from node-a stopping to the page opening" "$((SECONDS - t0))"
}
expect "S6 the Project runs on node-b" yes "$(yesno phase_on node-b)"
expect "S6 the same name opens" hello-from-cara "$(page "$HOST")"
expect "S6 it came from node-b" "$(overlay_ip node-b):80" "$(served_by)"

log "--- S7: cara-server and Headscale stop"
srv "sudo systemctl stop cara-server && sudo docker stop vt-headscale >/dev/null"
sleep 15
expect "S7 the page opens with both down" hello-from-cara "$(page "$HOST")"
srv "sudo docker start vt-headscale >/dev/null; sudo systemctl start cara-server"
wait_for 60 "Headscale healthy" headscale_up

log "--- S8: the gateway reboots"
boot=$(srv "cat /proc/sys/kernel/random/boot_id")
VMTEST_SSH_TIMEOUT=20 srv "sudo systemctl reboot" >/dev/null 2>&1
t0=$SECONDS
rebooted() { local b; b=$(VMTEST_SSH_TIMEOUT=15 srv "cat /proc/sys/kernel/random/boot_id" 2>/dev/null); [[ -n "$b" && "$b" != "$boot" ]]; }
wait_for 240 "the gateway VM is back" rebooted
expect "S8 the gateway VM rebooted" yes "$(yesno rebooted)"
wait_for 180 "the device opens http://$HOST/ after the reboot" opens && observe "S8 seconds from reboot to the page opening" "$((SECONDS - t0))"
expect "S8 the page opens with nobody touching the gateway" hello-from-cara "$(page "$HOST")"

log "--- S9: deleting the Project"
server_up() { api /api/v1/nodes >/dev/null 2>&1; }
wait_for 120 "cara-server answers" server_up
ctl "delete project $P" >/dev/null
t0=$SECONDS
wait_for 120 "the name gives an error page" no_project && observe "S9 seconds from delete to the error page" "$((SECONDS - t0))"
expect "S9 the deleted Project's name gives an error page" yes "$(yesno no_project)"
observe "S9 status and seconds for that name" "$(dev "curl -s -m 20 -o /dev/null -w %{http_code}/%{time_total} http://$HOST/")"
observe "S9 requests the gateway logged for that last one" "$(srv "sudo tail -4 /var/log/nginx/access.log" | awk '{print $1, $9}' | tr '\n' ';')"
observe "S9 what the gateway resolves the name to" "$(srv "getent hosts $HOST; resolvectl query --legend=no $HOST 2>&1 | head -1; dig +short @100.100.100.100 $HOST 2>/dev/null" | tr '\n' ';')"

log "--- cleanup"
srv "sudo cat /var/log/nginx/error.log /var/log/nginx/access.log" >"$VMTEST_OUT/logs/gateway-nginx.log" 2>&1
srv "sudo docker logs vt-headscale" >"$VMTEST_OUT/logs/headscale.log" 2>&1
srv "sudo journalctl -u nginx -u wg-quick@wg0 -u tailscaled --no-pager -b" >"$VMTEST_OUT/logs/gateway-services.log" 2>&1
vm "$va" "sudo docker rm -f vt-device >/dev/null 2>&1; sudo systemctl start cara-agent" || true
srv "sudo systemctl disable --now nginx wg-quick@wg0 >/dev/null 2>&1; sudo tailscale down; sudo docker rm -f vt-dns vt-headscale >/dev/null 2>&1; sudo docker volume rm vt-headscale >/dev/null 2>&1" || true
