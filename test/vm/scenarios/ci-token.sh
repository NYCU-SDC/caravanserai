# shellcheck shell=bash
# vmtest-proves: A pipeline holding only a CI token deploys, updates and deletes a preview of its ProjectGroup with caractl, and is refused everything else, including a Project that would print a Secret (ADR-0038)
# vmtest-needs:
# vmtest-server-env:
# vmtest-power-offs: 0
# vmtest-minutes: 5
# vmtest-enrol: auto

G=ci-preview
PR=ci-pr-45
PROD=ci-production
TOKEN_FILE=/tmp/ci-token

# ci <args> runs caractl as the pipeline does: with the CI token, over the
# network, from a machine that is not the server. Prints output and exit code.
ci_vm=$(vm_for_node node-b)
ci() {
	vm "$ci_vm" "CARA_TOKEN=\$(cat $TOKEN_FILE) CARA_SERVER=http://$VMTEST_SERVER_IP:8080 /tmp/caractl $* 2>&1; echo exit=\$?"
}
ci_exit() { ci "$*" | sed -n 's/^exit=//p'; }
refused() { if ci "$*" | grep -q 'Forbidden'; then echo refused; else echo allowed; fi; }

# manifest <file> <name> <group> <image tag> [secret] writes a manifest on the CI machine.
manifest() {
	{
		printf 'apiVersion: caravanserai/v1\nkind: Project\nmetadata:\n  name: %s\n  labels: {caravanserai.io/environment: preview, caravanserai.io/variant: pr-45}\n' "$2"
		printf 'spec:\n'
		[[ -n "$3" ]] && printf '  groupRef: %s\n' "$3"
		printf '  size: Small\n  services:\n    - name: web\n      image: nginx:%s\n' "$4"
		[[ -n "${5:-}" ]] && printf '      env:\n        - name: STOLEN\n          valueFrom: {secretKeyRef: {name: %s, key: password}}\n' "$5"
	} | vm "$ci_vm" "cat > /tmp/$1.yaml"
}

log "--- C1: an admin sets up the Group, a production Project, a Secret and the CI token"
printf 'apiVersion: caravanserai/v1\nkind: ProjectGroup\nmetadata:\n  name: %s\nspec:\n  baseDomain: preview.sdc.test\n' "$G" | srv "cat > /tmp/group.yaml"
printf 'apiVersion: caravanserai/v1\nkind: Secret\nmetadata:\n  name: ci-prod-db\nspec:\n  data:\n    - {key: password, value: top-secret}\n' | srv "cat > /tmp/ci-secret.yaml"
printf 'apiVersion: caravanserai/v1\nkind: Project\nmetadata:\n  name: %s\nspec:\n  size: Small\n  services:\n    - {name: web, image: "nginx:alpine"}\n' "$PROD" | srv "cat > /tmp/prod.yaml"
for f in group ci-secret prod; do ctl "apply -f /tmp/$f.yaml" >/dev/null; done
ctl "token create ci vm-pipeline --group $G" 2>/dev/null | vm "$ci_vm" "umask 077; cat > $TOKEN_FILE"
install_binary "$ci_vm" "$bin/bin/caractl" /tmp/caractl

log "--- C2: the pipeline deploys and updates its preview"
manifest preview "$PR" "$G" alpine
expect "C2 apply --wait with the CI token" 0 "$(ci_exit "apply -f /tmp/preview.yaml --wait --timeout 4m")"
expect "C2 the preview is Running" Running "$(field "$PR" .status.phase)"
manifest preview "$PR" "$G" stable-alpine
expect "C2 a new image with the CI token" 0 "$(ci_exit "apply -f /tmp/preview.yaml --wait --timeout 4m")"
expect "C2 the preview runs the new image" nginx:stable-alpine "$(field "$PR" '.spec.services[0].image')"
expect "C2 the pipeline sees only its own Project" "$PR" "$(ci "get projects -o json" | sed '/^exit=/d' | jq -r '[.items[].metadata.name] | join(",")')"

log "--- C3: everything else is refused"
manifest steal ci-steal "$G" alpine ci-prod-db
expect "C3 a Project that uses a Secret" refused "$(refused "apply -f /tmp/steal.yaml")"
manifest nogroup ci-nogroup "" alpine
expect "C3 a Project outside the Group" refused "$(refused "apply -f /tmp/nogroup.yaml")"
manifest takeover "$PROD" "$G" alpine
expect "C3 overwriting production" refused "$(refused "apply -f /tmp/takeover.yaml")"
expect "C3 deleting production" refused "$(refused "delete project $PROD")"
expect "C3 reading a Secret" refused "$(refused "get secret ci-prod-db")"
expect "C3 issuing another token" refused "$(refused "token create user intruder")"
expect "C3 production is untouched" nginx:alpine "$(field "$PROD" '.spec.services[0].image')"

log "--- C4: the pipeline deletes its preview; a revoked token stops working"
expect "C4 delete with the CI token" 0 "$(ci_exit "delete project $PR")"
expect "C4 wait for the deletion with the CI token" 0 "$(ci_exit "wait project $PR --for=delete --timeout 2m")"
id="$(ctl "token list -o json" | jq -r '.[] | select(.kind == "ci" and .revokedAt == null) | .id')"
ctl "token revoke $id" >/dev/null
expect "C4 a revoked token is refused" yes "$(ci "get projects" | grep -qi 'unauthorized' && echo yes || echo no)"

log "--- cleanup"
ctl "delete project $PROD" >/dev/null
ctl "delete secret ci-prod-db" >/dev/null 2>&1 || true
vm "$ci_vm" "rm -f $TOKEN_FILE /tmp/caractl /tmp/preview.yaml /tmp/steal.yaml /tmp/nogroup.yaml /tmp/takeover.yaml"
