# Operations

Running a web node: the bstore gateway and `bweb` on one host, behind the
operator's own front server. The gateway runs inside `bweb` (`store.gateway`,
the faster form: one process, the read is a call) or beside it as
`bstore s3d run`, read over S3 on loopback. The picture shows the second;
in the first the two boxes are one process and the S3 arrow is gone.

```mermaid
flowchart LR
  R(["Readers"]) -->|"HTTPS :443"| F["Front server<br/>Caddy, NGINX"]
  F -->|"HTTP, loopback :8480"| B["bweb"]
  B -->|"S3, loopback :9000"| G["bstore gateway<br/>keep_fetched"]
  G --> S[("Node's store")]
  G -->|"lookups"| H["Overlay hosts"]
  G -->|"blobs not held"| P["Providers"]
```

## 1. The gateway

A web node's gateway is a bstore gateway that reads. Its configuration is
bstore's ([bstore docs/s3.md](https://github.com/lightwebinc/bstore/blob/main/docs/s3.md)),
one file for either form; for a web node, set these. Beside `bweb`, run
bstore 0.34.2 or later: an earlier gateway refuses a bucket's reads from
fifteen seconds after its next token is sent until that token is in a
block. Inside `bweb` the gateway is the one `bweb` was built with.

To run it inside `bweb`: write the configuration, make its identity once
(`bstore s3d init -config /etc/bstore/s3d.json`), name the file in
`store.gateway`, and start only `bweb`, as a user that owns the gateway's
`data` directory. `listen`, `access_keys` and `limits.requests_per_sec`
belong to the S3 face and are not used unless `store.gateway_s3` is set;
the gateway's `metrics_listen` is served by `bweb`'s process.

| Setting | For a web node | Why |
| --- | --- | --- |
| `listen` | `127.0.0.1:9000` | only `bweb` reads it |
| `buckets` | the bucket (`bucket`, `owner`, `id`) of every site whose `bucket` is in `bweb`'s file. A site read from its record needs none on a `read_only` gateway inside `bweb` | the gateway serves only buckets it names; inside `bweb`, a `read_only` one also takes the bucket a served site's record names ([configuration.md](configuration.md#store)) |
| `identities`, `access_keys` | one identity and one key for `bweb` | the bucket owner never names this identity a writer, so the key can read and never write |
| `keep_fetched` | `true` | an object fetched from a provider is kept, and served from the node's store from the next read on |
| `read_memory_ms` | `1000` (bstore 0.34.0 and later) | the gateway remembers what a key was proven to name while the bucket's token is unchanged, and asks a host again at most this often. Without it every read asks a host and verifies the answer, which was most of a node's work. A site's new content is served at most this much later |
| `store_bytes` | what the node can give its store | bounds what is kept |
| `limits.requests_per_sec`, `limits.burst` | beside `bweb` only: the node's peak reads a second. bstore's default is 500 | every reader shares `bweb`'s one key; past the bound the gateway answers `503 SlowDown`. Inside `bweb` there is no key and no such bound |
| `limits.reads` | at least `store.max_reads` in `bweb` plus other clients | reads in flight the gateway takes before shedding |
| `read_only` | `true` on a gateway that takes no puts (bstore 0.37.0 and later) | a gateway that only reads: it needs no facade or provider of its own, refuses every write and never spends. Without it, name at least one of `providers` or `facade` |

A high read bound costs the gateway no memory. It remembers the signatures
of writes against replay, never of reads: a reading gateway held 50 MB
through 3.6 million reads in a test.

What one node served in a test, to size by. The host has 8 cores (16
threads) and two 10 Gb/s links; `bweb`, the gateway and its store (in
memory) share it; one site, objects already held, plain HTTP. Reads a
second, with the median answer time:

| Object | Connections | Gateway beside `bweb` | Gateway inside `bweb` |
| --- | --- | --- | --- |
| 1 KiB | 1 | 3,300 (0.3 ms) | 6,100 (0.2 ms) |
| 1 KiB | 64 | 27,700 (2.2 ms) | 79,000 (0.5 ms) |
| 1 KiB | 256 | 29,100 (8.7 ms) | 83,000 (2.3 ms) |
| 4 KiB page | 64 | 23,600 (2.6 ms) | 63,000 (0.6 ms) |
| 64 KiB | 64 | 11,200, 735 MB/s (5.5 ms) | 18,600, 1,220 MB/s: one link full (2.6 ms) |
| 1 MiB and larger | 16 | the links: 1,230 MB/s on one, 1,950 MB/s on two | the same, at about half the CPU |

Small objects are bound by the host's CPU, large ones by its links. Eight
sites, in one bucket or in eight, serve the same total as one. The first
read of an object the node does not hold fetches it from a provider: 60 to
70 ms for 16 MiB against 24 ms held. Two rules follow from the test:

- **A bond must hash on ports** (`layer3+4`). Hashed on addresses, every
  reader behind one address shares one link.
- **A cache in front lifts the CPU bound** for objects that repeat: the
  NGINX example answered 157,000 small reads a second with the node nearly
  idle.

## 2. bweb

Releases are named `vX.Y.Z`; set `V` to the one you install.

### Binary and systemd

```bash
V=0.19.0
curl -fsSLO https://github.com/lightwebinc/bweb/releases/download/v$V/bweb_${V}_linux_amd64.tar.gz
curl -fsSLO https://github.com/lightwebinc/bweb/releases/download/v$V/SHA256SUMS
sha256sum -c --ignore-missing SHA256SUMS
tar -xzf bweb_${V}_linux_amd64.tar.gz
sudo install -m 0755 bweb_${V}_linux_amd64/bweb /usr/local/bin/bweb

sudo useradd --system --no-create-home --shell /usr/sbin/nologin bweb
sudo install -d -m 0750 -g bweb /etc/bweb
sudo install -m 0640 -g bweb examples/config/single-site.json /etc/bweb/bweb.json   # then edit it
sudo install -m 0640 -g bweb examples/deny/deny.txt /etc/bweb/deny.txt              # bweb will not start without the file it names
sudo install -m 0640 -g bweb /dev/null /etc/bweb/secret
sudoedit /etc/bweb/secret                                                           # the access key's secret, one line

sudo install -m 0644 examples/systemd/bweb.service /etc/systemd/system/bweb.service
sudo systemctl daemon-reload && sudo systemctl enable --now bweb
journalctl -u bweb -n 5      # the start line names the sites, the listen address and the store
```

`bweb` checks its configuration whole at start and exits with the reason when
anything is missing, including a `deny_file` or `secret_file` it cannot read
([configuration.md](configuration.md#checks-at-start)).

The unit ([examples/systemd/bweb.service](../examples/systemd/bweb.service))
runs `bweb` as the system user `bweb`, with no capabilities and a read-only
file system.

### Container

```bash
docker run -d --name bweb --network host --user 65532:$(getent group bweb | cut -d: -f3) \
  -v /etc/bweb:/etc/bweb:ro ghcr.io/lightwebinc/bweb:$V
```

The image is distroless and runs as `nonroot` (uid 65532). Its entry point
reads `/etc/bweb/bweb.json`. With the file modes above (`0640`, group `bweb`)
it reads them only as a member of group `bweb`, hence `--user`.

A node with a `host` block holds its data directory's lease, which names the
host, and a node with `store.gateway` holds the leases of the gateway's
identities. A container is made again with a new host name, so set
`host.host_id` (and `store.host_id`, when the gateway's homes were leased
under another id) to a value that stays the same for this instance
([configuration.md](configuration.md#one-host-at-a-time)).

### The checker

A node whose DNS renderer (bdns) hands out addresses for a site runs
`bweb check` beside it ([check.md](check.md)): a second process, from a
file of its own with a `check` block, on a loopback address.

```bash
sudo install -m 0640 -g bweb /dev/null /etc/bweb/check-token
sudoedit /etc/bweb/check-token          # optional: a bearer token the renderer sends
bweb check -config /etc/bweb/check.json
curl -s -H "Authorization: Bearer $(sudo cat /etc/bweb/check-token)" \
  "http://127.0.0.1:9180/v1/check?site=<site id>&addr=192.0.2.10&port=80"
```

Run it under the same user and unit hardening as `bweb`, with
`ExecStart=/usr/local/bin/bweb check -config /etc/bweb/check.json`. Each
verdict costs the servers a few ordinary reads and this node's gateway the
same reads of its own; `check.max_checks` bounds how many run at once, and
its metrics say when requests wait for one.

## 3. The front server

`bweb` adds no TLS, caching or compression. The front server does, and passes
the `Host` header through unchanged.

| Front | Example |
| --- | --- |
| Caddy | [examples/caddy/Caddyfile](../examples/caddy/Caddyfile): automatic TLS, compression, health checks |
| NGINX | [examples/nginx/bweb.conf](../examples/nginx/bweb.conf): TLS, HTTP/3, a cache keyed on `Host` and path, `ETag` revalidation |

A cache in front is safe: every object's `ETag` is its content hash, so a
revalidation is exact, and a new site version is a new hash.

Both examples were run in front of a node with a certificate for the sites'
names and checked against the same requests sent straight to `bweb`: the
certificate, TLS 1.3 and 1.2, HTTP/1.1 and HTTP/2, a site chosen by name,
the `404` page, `ETag` and `304`, ranges, `HEAD`, a 16 MiB object whole,
compression, the site's header rules, a refused `POST`, the NGINX cache
and the redirect to `https`. The same checks pass over HTTP/3 through
both (Caddy serves it by default; the NGINX example turns it on). A front on the node's
own host shares its CPU: through Caddy the node above served 17,200 small
answers a second against 29,300 plain, and 990 MB/s against 1,230 for
1 MiB objects.

Health: `GET /.well-known/bweb/health` answers `200` on any host name. It says
`bweb` answers, not that its gateway or a site is whole; to check a site, read a
known small page of it.

## 4. Names

Point each site's name at the node with ordinary DNS records (`A`, `AAAA`, or a
`CNAME` to the node's name), and list the name in the site's `hosts`. Several
nodes serving one site: one record per node, or a load balancer or anycast
address in front of them.

A name can also come from a [bdns](https://github.com/lightwebinc/bdns)
zone: the zone's owner binds the name to the site, and each renderer
answers it only with servers that pass the checker on its own node
([the checker](#the-checker), [check.md](check.md)).

A site's record may redirect a path to an `https` URL on any host: the
site's owner decides it, as a link on the site would. The node checks the
`Location` it writes (a path stays on the site; no `//` or `/\` start;
the added part of the path stays percent-encoded), not where a target
points.

## 5. The deny list

The node's operator decides what it serves. The deny list is how it refuses,
with `451`, without a restart:

| To refuse | Add | Where to find the value |
| --- | --- | --- |
| a whole site | `site:<id>` | the site's `id` in the configuration |
| one object, wherever it appears | `sha256:<hex>` | the `ETag` of the object, without quotes |
| one object by its closure | `root:<hex>` | the gateway's `x-amz-meta-bstore-root` header for it |

```bash
etag=$(curl -sI -H 'Host: docs.example.com' http://127.0.0.1:8480/bad.html | sed -n 's/^[Ee][Tt]ag: *"\(.*\)"\r$/\1/p')
echo "sha256:$etag   # report 41, 2026-11-23" | sudo tee -a /etc/bweb/deny.txt
```

A `sha256:` entry follows the content, not the name: the same bytes under any
key or site are refused. Keep a reason on each entry; the file is the node's
record of what it refused and why. `owner:<key>` refuses every site of a
publisher and `host:<name>` a name; refusals are counted in
`bweb_refused_total{by}`.

### Reports

With the `operator` block ([configuration.md](configuration.md#the-abuse-desk))
the node takes signed reports at `/.well-known/bweb/report` and names its
contact at `/.well-known/bweb/operator`. A reporter you recognize (its key in
`operator.recognized`) is acted on at once; anyone else's report waits.

```bash
bweb abuse keygen -out /etc/bweb/operator.key       # once: the key that signs your decisions
bweb whois -engine http://127.0.0.1:8280 https://www.example.com/page.html
                                                    # what a reported URL is: site, owner, hash, root, deny entries
bweb abuse queue -config /etc/bweb/bweb.json        # what waits
bweb abuse act -config /etc/bweb/bweb.json -report ID -note "checked, phishing kit"
bweb abuse act -config /etc/bweb/bweb.json -report ID -decline -note "not ours to judge"
bweb abuse log -config /etc/bweb/bweb.json          # every decision, signatures checked
```

The procedure, in order: read the report and its evidence; find what it
names (`Bweb-Site` and `ETag` on the answer name the site and the object);
decide under your policy; act or decline with a note; answer the reporter
from your contact. Recognize a reporter only when you would act on its
reports without reading them, as a trusted flagger. A report is the
reporter's claim under its key; a refusal is yours under your key.

## 6. Logs

`bweb` logs to standard error: its start line (version, sites, listen address,
store), refusals and failures of the store at most once a second with a count,
and reads cut short. There is no access log: the front server keeps one.

## Metrics

With `metrics_listen` set, `bweb` serves Prometheus metrics at `/metrics`,
with the Go runtime's and the process's own (`go_*`, `process_*`).

| Metric | What it tells you |
| --- | --- |
| `bweb_requests_total{site,code}` | answers by site and status. `503` rising is the store refusing or timing out; `451` is the deny list; `499` is a reader that left before any answer (never sent) |
| `bweb_request_seconds{site}` | a request from arrival to the last byte written |
| `bweb_first_byte_seconds{site}` | a request from arrival to its status line: the store's share of the latency |
| `bweb_response_bytes_total{site}` | body bytes written |
| `bweb_requests_in_flight` | requests being answered now |
| `bweb_store_slots`, `bweb_store_slots_in_use` | the bound on reads in flight to the gateway (`store.max_reads`) and how many are in flight. In use at the bound is saturation |
| `bweb_store_slot_wait_seconds` | the wait for a read slot. Anything above the first bucket means readers queue behind `store.max_reads` |
| `bweb_store_reads_total{result}` | reads of the gateway: `ok`, `not_found`, `busy` (no slot within `store.read_wait_ms`), `slow_down` (the gateway shed it), `canceled`, `error`. More than the requests: a missing path costs a read for its directory and one for the error document |
| `bweb_store_read_seconds` | a read from its slot to the gateway's answer headers (beside) or to the key proven and the object opened (inside) |
| `bweb_record_polls_total{result}`, `bweb_record_sites_served` | reads of site records from the engine, and how many record sites are served |
| `bweb_refused_total{by}` | `451` answers by the kind of deny entry that matched: `site`, `owner`, `host`, `object` |
| `bweb_advertisements_total{event}` | advertisements `minted`, `mined`, `published`, `dropped` |
| `bweb_remittances_total{result}` | a race's remittances at the settle route: `taken`, `held`, `refused`, `busy`, `limited` |
| `bweb_wallet_satoshis`, `bweb_wallet_outputs` | the host wallet's coin |
| `bweb_build_info{version}` | the running build |

`bweb check` serves the store's metrics and its own (`bweb_check_*`,
[check.md](check.md#5-metrics)) at its file's `metrics_listen`.

`pprof_listen` serves CPU profiles and traces to anyone who can reach it:
keep it on loopback or a private address.

Where to look first when reads slow down: `bweb_store_slots_in_use` against
`bweb_store_slots`, then `bweb_store_reads_total{result="busy"}` and
`{result="slow_down"}`. The first says `bweb` is the bound, the second that
the gateway is.

## 7. Upgrades

Serving holds no state. A node that advertises keeps its wallet and its
records under `host.data`, and an abuse desk its reports and log under
`operator.dir`; both are read again at start. Install the new binary and
restart it; reads in flight get 20 seconds to finish. Read the [changelog](../CHANGELOG.md) first: until
1.0, a minor release may change the configuration.

## Troubleshooting

| Symptom | Likely cause | Check |
| --- | --- | --- |
| The node does not start: `homelock: the home ... is leased to the host ...` | the data directory (or, with `store.gateway`, a gateway identity's home) is used from another host, or a container was made again without `host.host_id` (`store.host_id`) | set `store.host_id` to the host id the gateway's homes were leased under; if nothing there uses it any more, run one command with `-take-lease` ([configuration.md](configuration.md#one-host-at-a-time)) |
| Every request `404` | the `Host` is not in any site's `hosts`, or the site is not `public` | `curl -H 'Host: <name>' ...`; the start line's site count |
| `503` with `Retry-After: 1` under load | the gateway's `limits.reads`, its `limits.requests_per_sec` (beside `bweb` only), or `bweb`'s `max_reads` | the gateway's log names the bound in its `SlowDown` answer; `bweb`'s log line carries it too |
| `503` with `Retry-After: 5` | the gateway refused the object, is down, or refused `bweb`'s request (a wrong access key or secret answers `403`, which ends here too) | `bweb`'s log names the store's status; the gateway's log for the key |
| `503` "No provider served the object's bytes" right after a publish | the token was mined before the providers' advertisements; the node does not hold the bytes yet | wait one block; a node that is also a provider holds them already |
| `503` "The gateway's header source did not answer" | the gateway's header source (a bridge or a header service) is unreachable or overloaded | the gateway's `headers` setting; its log |
| A new version is not served | the owner has not anchored it, or the token is not mined yet | `bstore anchor` on the owner's side |
| The deny list has no effect | the file is not the one in `deny_file`, or an entry's value has quotes | the start line; the entry format |
| The gateway does not start: "a facade, a provider or a local provider is required" | the gateway is not `read_only` and names none | set `read_only` on a gateway that only reads (bstore 0.37.0 and later), or `providers` |
