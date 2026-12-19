#!/usr/bin/env bash
# bweb quickstart: a static site published to bstore and served by bweb, on
# one machine, with Docker.
#
# bstore's quickstart sandbox (a local regtest chain, two overlay hosts, two
# storage providers and the S3 gateway), the sample site in
# examples/static-site put with the AWS CLI, and bweb built from this
# checkout, reading through the gateway: first beside it over S3, then
# with the gateway inside bweb's own process. Everything listens on 127.0.0.1.
#
#   examples/quickstart/quickstart.sh            run, check, tear down
#   KEEP=1 examples/quickstart/quickstart.sh     leave it running
#   examples/quickstart/quickstart.sh down       tear down a kept run
#
# Needs: Linux (GNU sed), docker with compose v2, the AWS CLI v2, curl. About ten minutes the
# first time (images and 100 blocks of a local chain).
set -euo pipefail

BSTORE_VERSION=${BSTORE_VERSION:-0.48.2}   # the bstore release the sandbox runs
WEB_PORT=${WEB_PORT:-8480}                 # where bweb answers
export BSTORE_S3_PORT=${BSTORE_S3_PORT:-9000}
project=bweb-quickstart
web=bweb-quickstart-web
here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../.." && pwd)
work=${WORK:-${XDG_CACHE_HOME:-$HOME/.cache}/bweb-quickstart}
mkdir -p "$work"
cd "$work"

export BSTORE_IMAGE=ghcr.io/lightwebinc/bstore:$BSTORE_VERSION
export BSTORE_HOST_IMAGE=ghcr.io/lightwebinc/bstore-host:$BSTORE_VERSION
export BSTORE_PROVIDER_IMAGE=ghcr.io/lightwebinc/bstore-provider:$BSTORE_VERSION
export DEVCHAIN_IMAGE=ghcr.io/lightwebinc/bstore-devchain:$BSTORE_VERSION

dc() { docker compose -p "$project" "$@"; }
down() {
	docker rm -f "$web" >/dev/null 2>&1 || true
	[ -f compose.yaml ] && dc --profile cli down -v --remove-orphans >/dev/null 2>&1 || true
	echo "quickstart: removed"
}
if [ "${1:-}" = down ]; then down; exit 0; fi

step() { printf '\n== %s\n' "$*"; }
ok() { printf 'ok    %s\n' "$*"; }
die() { printf 'quickstart: %s\n' "$*" >&2; exit 1; }
for t in docker curl aws; do command -v "$t" >/dev/null || die "$t is required"; done
docker compose version >/dev/null 2>&1 || die "docker compose v2 is required"

finish() {
	rc=$?
	if [ "${KEEP:-0}" = 1 ] && [ $rc = 0 ]; then
		printf '\nLeft running. Try:\n  curl -H "Host: site.example" http://127.0.0.1:%s/\n  %s down\n' "$WEB_PORT" "$0"
		return
	fi
	[ $rc = 0 ] || { echo "quickstart: failed; the gateway's and bweb's last lines:" >&2; dc logs --no-color --tail 20 gateway >&2 || true; docker logs --tail 20 "$web" >&2 || true; }
	down
}
trap finish EXIT

step "1. the bstore sandbox (bstore $BSTORE_VERSION)"
curl -fsSL "https://raw.githubusercontent.com/lightwebinc/bstore/v$BSTORE_VERSION/deploy/quickstart/compose.yaml" -o compose.yaml
# A web node's gateway keeps what its reads fetch, and its read bounds are
# raised from the defaults a writing client needs (docs/operations.md).
sed -i.bak 's|        "entry_tree": 8|        "entry_tree": 8,\n        "keep_fetched": true,\n        "read_memory_ms": 1000,\n        "limits": {"requests_per_sec": 5000, "burst": 10000, "reads": 64}|' compose.yaml
grep -q '"keep_fetched": true' compose.yaml || die "the sandbox's gateway configuration has changed shape; update this script"
bs() { dc run --rm -T bstore "$@"; }
prov() { local p=$1; shift; dc run --rm -T --no-deps "$p" "$@"; }
INIT="-network regtest -node http://chain:8080 -settle rpc:http://chain:8080/rpc -headers http://chain:8080
 -hosts http://host-a:8080,http://host-b:8080 -providers https://provider-a:8095,https://provider-b:8095
 -ca /certs/ca.pem -fetch-private"
dc up -d chain >/dev/null
dc run --rm -T certs >/dev/null
# shellcheck disable=SC2086
bs init $INIT >/dev/null
bs fund -blocks 101 >/dev/null
rc=0; bs bucket new site >bucket.txt || rc=$?
[ "$rc" = 3 ] || die "bucket new: want exit 3 (no host yet), got $rc"
B=$(sed -n 's/^bucket *//p' bucket.txt) O=$(sed -n 's/^owner *//p' bucket.txt) I=$(sed -n 's/^id *//p' bucket.txt)
[ -n "$B" ] && [ -n "$O" ] && [ -n "$I" ] || die "bucket new printed no bucket"
{
	echo "BSTORE_BUCKETS=$B"; echo "BSTORE_SERVED=$B:$O:$I"; echo "BSTORE_OWNER=$O"; echo "BSTORE_ID=$I"
	echo "BSTORE_PAYEE_KEY=$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
} >.env
S3B=$(printf '%s' "$B" | tr _ -)
for p in provider-a provider-b; do
	prov "$p" init -data /var/lib/bstore-provider >/dev/null
	prov "$p" fund -config /etc/bstore/provider.json -blocks 1 >/dev/null
done
dc run --rm -T --no-deps gateway s3d init -config /etc/bstore/gateway.json >gw.txt
GW=$(sed -n 's/^identity gw \([0-9a-f]\{66\}\).*/\1/p' gw.txt)
[ -n "$GW" ] || die "s3d init printed no identity"
dc run --rm -T --no-deps gateway s3d fund -config /etc/bstore/gateway.json -identity gw -blocks 2 >/dev/null
bs fund -blocks 100 >/dev/null
dc up -d >/dev/null
for _ in $(seq 1 90); do
	[ "$(bs doctor 2>/dev/null | grep -c ' answers (')" = 4 ] && break
	sleep 2
done
[ "$(bs doctor 2>/dev/null | grep -c ' answers (')" = 4 ] || die "the hosts and providers did not come up"
bs sync >/dev/null
bs anchor -add-writer "$GW" >/dev/null
ok "bucket $S3B, its owner, two providers and the gateway"

step "2. publish examples/static-site with the AWS CLI"
s3() { AWS_ACCESS_KEY_ID=QUICKSTARTACCESSKEY AWS_SECRET_ACCESS_KEY=quickstart-secret-not-secret AWS_DEFAULT_REGION=us-east-1 \
	AWS_EC2_METADATA_DISABLED=true AWS_PAGER='' aws --endpoint-url "http://127.0.0.1:$BSTORE_S3_PORT" "$@"; }
s3 s3 cp --recursive "$repo/examples/static-site/" "s3://$S3B/" --only-show-errors
bs anchor >anchor.txt
grep -q '^minted 1 token' anchor.txt || die "anchor: $(cat anchor.txt)"
for _ in $(seq 1 30); do s3 s3api head-object --bucket "$S3B" --key index.html >/dev/null 2>&1 && break; sleep 2; done
ok "published and anchored: $(grep -o '[0-9]* change(s)' anchor.txt)"

step "3. bweb, built from this checkout, on the sandbox's network"
docker build -q -t bweb:quickstart "$repo" >/dev/null
sed "s/BUCKET/$S3B/; s/SITE_ID/$B/" "$here/bweb.json" >bweb.json
: >deny.txt
docker rm -f "$web" >/dev/null 2>&1 || true
docker run -d --name "$web" --network "${project}_default" -p "127.0.0.1:$WEB_PORT:8480" \
	-v "$work/bweb.json:/etc/bweb/bweb.json:ro" -v "$work/deny.txt:/etc/bweb/deny.txt:ro" bweb:quickstart >/dev/null
U=http://127.0.0.1:$WEB_PORT
for _ in $(seq 1 30); do curl -fsS -o /dev/null "$U/.well-known/bweb/health" 2>/dev/null && break; sleep 1; done
ok "bweb on $U"

step "4. read the site as any browser would"
get() { curl -s -m 20 -H 'Host: site.example' "$@"; }
want() { # what url status
	local code; code=$(get -o /dev/null -w '%{http_code}' "${@:3}" "$2")
	[ "$code" = "$1" ] || die "$2 answered $code, want $1"
	ok "$1  ${*:3} $2"
}
checks() {
	want 200 "$U/"
	want 200 "$U/about/"
	want 301 "$U/about"
	want 200 "$U/assets/style.css"
	want 404 "$U/no-such-page"
	want 206 "$U/assets/logo.svg" -H 'Range: bytes=0-63'
	etag=$(get -D - -o /dev/null "$U/" | tr -d '\r' | sed -n 's/^[Ee][Tt]ag: *//p')
	sha=$(sha256sum "$repo/examples/static-site/index.html" | cut -d' ' -f1)
	[ "$etag" = "\"$sha\"" ] || die "the ETag $etag is not the content hash $sha"
	ok "ETag is the SHA-256 of index.html"
	want 304 "$U/" -H "If-None-Match: $etag"
	[ "$(get "$U/assets/logo.svg" | sha256sum | cut -d' ' -f1)" = "$(sha256sum "$repo/examples/static-site/assets/logo.svg" | cut -d' ' -f1)" ] || die "logo.svg is not the file that was put"
	ok "logo.svg is the file that was put"
}
checks

step "5. the same site with the gateway inside bweb (store.gateway)"
# One process instead of two: the sandbox's gateway is stopped, and bweb
# opens a gateway on the same data directory itself and reads it by a call.
# The configuration is the sandbox gateway's, with a web node's read
# settings; S3 stays up (store.gateway_s3) so the site can still be put.
# bweb leases the gateway's identity under the sandbox gateway's host id
# (store.host_id): the lease names that id, not a container.
dc stop gateway >/dev/null
cat >gateway.json <<JSON
{
  "data": "/var/lib/bstore-s3d",
  "node": "http://chain:8080",
  "settle": "rpc:http://chain:8080/rpc",
  "headers": "http://chain:8080",
  "hosts": ["http://host-a:8080", "http://host-b:8080"],
  "quorum": 2,
  "providers": ["https://provider-a:8095", "https://provider-b:8095"],
  "ca": "/certs/ca.pem",
  "fetch_private": true,
  "identities": ["gw"],
  "listen": "0.0.0.0:9000",
  "access_keys": [{"id": "QUICKSTARTACCESSKEY", "secret": "quickstart-secret-not-secret", "identity": "gw"}],
  "buckets": [{"bucket": "$B", "owner": "$O", "id": "$I"}],
  "bounty": {"satoshis": 3000, "t": 2, "k": 2, "retention_seconds": 86400, "deadline_blocks": 600, "check_c": 30},
  "hold_ahead": 2,
  "piece_tree": 8,
  "entry_tree": 8,
  "keep_fetched": true,
  "read_memory_ms": 1000,
  "limits": {"reads": 64}
}
JSON
sed "s/BUCKET/$S3B/; s/SITE_ID/$B/" "$here/bweb-gateway.json" >bweb.json
docker rm -f "$web" >/dev/null
docker run -d --name "$web" --network "${project}_default" -p "127.0.0.1:$WEB_PORT:8480" -p "127.0.0.1:$BSTORE_S3_PORT:9000" \
	-v "$work/bweb.json:/etc/bweb/bweb.json:ro" -v "$work/deny.txt:/etc/bweb/deny.txt:ro" \
	-v "$work/gateway.json:/etc/bstore/gateway.json:ro" -v "${project}_gateway:/var/lib/bstore-s3d" -v "${project}_certs:/certs:ro" \
	bweb:quickstart >/dev/null
for _ in $(seq 1 30); do curl -fsS -o /dev/null "$U/.well-known/bweb/health" 2>/dev/null && break; sleep 1; done
# Read from a file: under pipefail, grep -q leaving at its first match fails
# the pipe when docker is still writing.
docker logs "$web" >web.log 2>&1
grep -q 'the gateway in this process' web.log || die "bweb did not open the gateway itself"
ok "bweb on $U, the gateway in its own process"
checks
# store.gateway_s3: the same process still answers S3, for the publisher.
s3 s3api head-object --bucket "$S3B" --key index.html >/dev/null || die "the gateway inside bweb does not answer S3"
ok "S3 on port $BSTORE_S3_PORT is answered by bweb's process"

echo
echo "quickstart: every check passed"
