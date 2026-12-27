# The loopback checker

`bweb check` answers, on the node's own loopback, whether servers serve a
site. A program on the same node that decides which addresses to hand out
for a site asks it: bdns's renderer does, before it answers a member's
address and again once a record lifetime after (bdns `docs/render.md`,
which owns this contract).

Every verdict is this node's own: the serving challenge of
[spec.md](spec.md) section 7 (package `challenge`), run from here, against
the site's content as this node's bstore gateway proves it. A verdict from
another node is never taken.

```bash
bweb check -config /etc/bweb/check.json
```

## 1. Configuration

The checker reads the same JSON file as `bweb`, with a `check` block. A
checker's file needs no top-level `listen` and no sites; a file with both
runs `bweb` with `bweb -config` and the checker with `bweb check -config`,
as two processes.

```json
{
  "check": {
    "listen": "127.0.0.1:9180",
    "token_file": "/etc/bweb/check-token",
    "network": "main",
    "cache_seconds": 60,
    "max_checks": 8,
    "max_addrs": 16,
    "max_servers": 64,
    "samples": 3,
    "first_byte_ms": 2000,
    "private": []
  },
  "engine": {"url": "http://127.0.0.1:8280", "ask_topics": true, "ask_ttl_seconds": 600},
  "store": {
    "endpoint": "http://127.0.0.1:9000",
    "access_key": "WEBNODEREADKEY01",
    "secret_file": "/etc/bweb/secret"
  },
  "metrics_listen": "127.0.0.1:9181"
}
```

| Key | Required | Default | Meaning |
| --- | --- | --- | --- |
| `check.listen` | yes | | a loopback address and a port, as an IP literal (`127.0.0.1:9180`, `[::1]:9180`). Any other address, a name, or an empty host (every address) is refused |
| `check.token_file` | no | none | a file holding a bearer token. Set, every request must carry `Authorization: Bearer <token>`, or is answered `401` |
| `check.network`, `check.headers` | yes, one | | the header source every proof is checked against, as the host block's keys: `headers` empty is `woc:<network>`; a regtest chain names `headers` |
| `check.cache_seconds` | no | 60 | how long a verdict stands, 1 to 60 |
| `check.max_checks` | no | 8 | challenges and TLS key checks run at once, 1 to 256. A request past it waits for a slot |
| `check.max_addrs` | no | 16 | addresses one `/v1/check` may name, 1 to 256; more is `400`. Part of the contract: a renderer splits its question into requests of at most 16, so keep it at 16 or above |
| `check.max_servers` | no | 64 | entries one `/v1/advertised` challenges, 1 to 1,024. Entries past it are listed failed, unchallenged |
| `check.samples` | no | 3 | reads in one challenge, 1 to 64. With 3 or more, one is the directory path and one an absent key |
| `check.first_byte_ms` | no | 2000 | the most a read's first byte may take, 1 to 60,000 |
| `check.private` | no | none | address ranges (CIDR) a challenge may dial although they are loopback, private, link-local, shared, reserved or NAT64. Off, such an address fails unread |
| `engine.url` | yes | | the node's engine: the site's record and advertisements are read from its `ls_bweb` |
| `engine.ask_topics`, `engine.ask_ttl_seconds` | no | off, 600 | ask the engine for each checked site's topics (section 4) |
| `store.endpoint` and its key | yes | | the node's bstore gateway's S3 face, with a key that may list and read the site's bucket. The checker reads S3 only, not a gateway in its own process |
| `metrics_listen` | no | none | `/metrics` for the checker's process (section 5) |

## 2. Requests

All are `GET`, answered with JSON and `Cache-Control: no-store`. The
first two give verdicts; `/v1/observe` is [below](#v1observe-what-a-reader-should-see).

```text
GET /v1/check?site=<64 hex>&addr=<ip>&addr=<ip>...&port=<n>[&fresh=1]
GET /v1/advertised?site=<64 hex>[&fresh=1]
```

| Endpoint | Challenges |
| --- | --- |
| `/v1/check` | each address named, exactly, at `http://<addr>:<port>` with the site's first host name in `Host` (a version 2 record names its hosts by hash only: the question then names one, see `name`). An address that is not public is refused unread unless a `check.private` range holds it; inside one, it is dialed as a literal address |
| `/v1/advertised` | each live advertisement of the site (section 3), at each address its URL resolves to, through a client pinned to that address: it dials only that address, with the challenge client's timeouts and no redirects, and TLS still names the URL's host. An address that is not public is refused unread unless a range allows it. A URL that does not resolve has no entry |

**At most `check.max_addrs` addresses a request** (16 by default). A
request naming more is refused `400`; a caller with more addresses splits
its question into requests of at most 16.

`fresh=1` challenges again whatever is kept, and never takes a verdict
that was being made before the request came. A verdict is otherwise kept
`check.cache_seconds`: for `/v1/check` per site, address and port; for
`/v1/advertised` per site, advertised URL, address and port. Requests for a
verdict being made wait for it, so one challenge serves them all; the
verdict is made under the checker's own context, so a caller that leaves
does not fail the others. The names advertised URLs resolve to are kept
`check.cache_seconds` too, and resolved at most 8 at once.

Addresses in answers are in one form: IPv4, an IPv4-mapped IPv6 address
among them, dotted (`::ffff:192.0.2.10` is `192.0.2.10`); IPv6 canonical
(`2001:DB8:0::10` is `2001:db8::10`). A request naming one address in two
spellings gets one entry.

**Time.** An answer is bounded to 25 s from its arrival, inside a caller's
30 s timeout. One address's verdict, its wait for a challenge slot
included, is bounded to 20 s, and its challenge's reads to 15 s (fewer
when `samples` and `first_byte_ms` give less): a server that does not
answer in time fails its reads and frees its slot. Proving one lookup
answer against the headers is bounded to 5 s, and reading the site's
bucket listing to 10 s. These are fixed, not configured.

A `200`:

```json
{
  "site": "5d1c7f0a9b3e4c62a8d0f1e2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6",
  "servers": [
    {"address": "192.0.2.10", "port": 80, "url": "http://192.0.2.10:80", "pass": true, "unjudged": false,
     "checked": "2026-11-27T10:00:00Z", "samples": 3, "passed": 3, "reason": ""},
    {"address": "2001:db8::10", "port": 80, "url": "http://[2001:db8::10]:80", "pass": false, "unjudged": false,
     "checked": "2026-11-27T10:00:00Z", "samples": 3, "passed": 2, "reason": "/css/site.css: the bytes are not the object's (6 read, 6 expected)"},
    {"address": "192.0.2.11", "port": 80, "url": "http://192.0.2.11:80", "pass": false, "unjudged": true,
     "checked": "2026-11-27T10:00:00Z", "samples": 0, "passed": 0, "reason": "the checker could not judge: the store, asked for index.html: ..."}
  ]
}
```

| Field | Meaning |
| --- | --- |
| `address`, `port` | where the challenge dialed |
| `url` | `/v1/check`: `http://<address>:<port>`; `/v1/advertised`: the advertisement's URL |
| `pass` | every sample passed, and at least one was taken |
| `unjudged` | the checker could not judge this address: its own store failed a read during the challenge, no challenge slot came free in time, or the verdict was not made within the answer's time. `pass` is then false, and the entry is not kept: the next request challenges again. The address is not at fault and the caller decides what to do with it |
| `checked` | when the verdict was made, RFC 3339, UTC. A kept verdict keeps its time |
| `samples`, `passed` | reads made and reads that passed; 0 and 0 for an address refused unread or unjudged |
| `reason` | why it failed (the first failed read) or was not judged, or empty |
| `tls` | present only when the question named a `pin`: the SHA-256 of the SubjectPublicKeyInfo the server presented at `tls_port`, 64 hex digits, or `""` when no handshake was made. A caller that named pins reads a passing entry without it as failed (an older checker). `""` on a pass is unproven: the server's TLS key was not seen. A caller treats it as proven only for a server that is not yet an established member |

`/v1/check` lists the addresses in the order named, once each.
`/v1/advertised` lists them as the race ranks: by the block of each
advertisement, then its txid (`<txid>.<vout>`), then by address. The block is the
advertisement's own: the checker has no chain view to follow a renewal back
to the first of its chain as the race does. `check.max_servers` cuts that
order: the entries past it are listed failed and unchallenged. A site with
no live advertisement answers an empty list.

| Status | When |
| --- | --- |
| `200` | verdicts, above |
| `400` | a site that is not 64 lower-case hex digits; no `addr`, one that is not an IP address, or more than `check.max_addrs`; a `port` that is not 1 to 65535; `fresh` other than `1` |
| `401` | `check.token_file` is set and the request does not carry its token (`Authorization: Bearer <token>`, the scheme's name in any case) |
| `429` | no `check.token_file` is set and the client's address made more than 120 requests this minute (at most 4,096 addresses are counted a minute; a new one past that is refused too) |
| `404` | the engine holds no token of the site that proves itself. A token whose proof does not verify against the checker's headers is passed over, as the race passes it over, so a site whose only token does not verify is `404` |
| `405` | a method other than `GET` |
| `503` | nothing can be judged: the engine or the header source did not answer, the store did not list the site's bucket, the bucket holds nothing to sample, or the site's topic was asked of the engine less than 30 s ago and its record has not arrived. No verdict is kept. A failure for one address only is an `unjudged` entry in a `200` |

Every error answer is `{"error": "<why>"}`.

### The host name and the TLS key (bdns contract)

`/v1/check` takes three more parameters, all optional:

| Parameter | Rule | Effect |
| --- | --- | --- |
| `name` | a lower-case DNS name the site's record answers to (a version 1 host, or one whose hash a version 2 record holds) | the challenge sends it in `Host` and TLS names it. Absent: the record's first host name. A version 2 record names its hosts by hash only, so for it `name` is required (`400` without it). A name the record does not answer to is `400` |
| `tls_port` | 1 to 65,535; default 443 | the port of the TLS key check |
| `pin` | 64 lower-case hex digits, at most 4, repeatable | for each address, after the challenge, a TLS handshake at `<address>:<tls_port>` with SNI `name`, verifying no chain. A completed handshake whose leaf certificate's SubjectPublicKeyInfo does not hash (SHA-256) to a pin fails the verdict, with a reason starting `tls key`. No handshake (refused, reset, timeout, an alert, no certificate for the name) leaves the challenge's verdict as it is, `tls` `""`, and the reason may note `tls key: no handshake`, only while that server has not shown a listed key: a new member holds no certificate for a front-door name before it is answered. The checker remembers, for each site, address, `tls_port` and set of pins, a completed handshake with a listed key (for 24 hours after the last, at most 16,384 servers). Once it has seen one, no handshake fails the verdict, with a reason starting `tls key: no handshake`. The handshake runs in one of the `check.max_checks` slots. The renderer sends the hashes of the member's host record key 10, the same that it renders as `TLSA 3 1 1` |

A verdict is kept per site, address, port, name and pins.

### `/v1/observe`: what a reader should see

```text
GET /v1/observe?site=<64 hex>&name=<name>[&path=<p>]...[&fresh=1]
```

The HTTP part of a name's profile (bdns `docs/profile.md`), computed by
this release's own serving code from the site record the checker reads and
the node's store. It never fetches a server: a prober compares a server's
answers with it. At most 16 `path`s, each starting with `/`, printable
ASCII with no space, query or fragment, and a valid request URI (`%`
starts two hex digits); none is `/` and `/manifest.json`. A body is read
to 64 KiB and the rest dropped. Token, `fresh`, `no-store`,
`401`, `404`, `405` and `503` as above; `400` also for a `name` the record
does not answer to.

```json
{"site": "5d1c...e6", "name": "docs.example.com", "state": "<txid>.<vout>",
 "urls": [{"path": "/", "status": 200, "etag": "\"<sha256>\"",
           "headers": {"cache-control": "no-cache", "content-type": "text/html"}, "location": ""}],
 "manifest": "<base64 of /manifest.json, or empty>"}
```

| Field | Meaning |
| --- | --- |
| `state` | the site token read, `<txid>.<vout>` |
| `status`, `etag` | the answer's status and `ETag`; a missing key is the site's `404` |
| `headers` | exactly the headers the record decides that the answer carries: its header rules' names and `Content-Type`, lower case |
| `location` | a redirect rule's target (version 2 records), else empty |
| `manifest` | the bytes of `/manifest.json` when it is answered `200` and asked for |


## 3. What the checker trusts

Nothing an engine says is taken on its word, as the race takes nothing
([spec.md](spec.md) section 7):

| Read | Held to |
| --- | --- |
| The site's record (`ls_bweb` kind `site`) | its proof against the checker's own headers; a site token, locked to and signed by its owner; the site id asked. The highest `seq` is used |
| Advertisements (`ls_bweb` kind `ads`) | their proof against the checker's own headers; well formed and signed by their host; for this site; not expired. One a host, as the race keeps them: the one that expires last, a tie to the earlier block, then the lower txid |
| The site's content | the node's bstore gateway, which proves every answer before it gives it |

The record and the bucket's listing are kept `check.cache_seconds`, or read
again with `fresh=1`.

## 4. Topics

A checked site's content reaches this node only on its topics. With
`engine.ask_topics`, the checker asks the engine for them as `bweb` does
([configuration.md](configuration.md#asking-the-engine-for-topics)): one
ask a site, named `bweb-check-<site id>`, from the first request about the
site, carrying the site's topic, and once its record is read, the bucket's
two topics and the bucket (`BSTORE_BUCKETS`, `BSTORE_SERVED`). These are the
same topics a `bweb` serving the site asks, so a node that also serves the
site carries no more. A site nobody has asked about for an ask's lifetime
is no longer asked; its ask lapses at the engine after its lifetime.

At most 64 sites whose record has not been read are held and asked for at
once; each is dropped when its ask has run its lifetime with no record.
Past that bound a new site is still looked up (a site whose record the
engine already holds is answered and held) but not asked for.

## 5. Metrics

With `metrics_listen`, the checker serves its own metrics beside the
store's (`bweb_store_*`, [operations.md](operations.md#metrics)):

| Metric | What it tells you |
| --- | --- |
| `bweb_check_requests_total{endpoint,code}` | answers by endpoint (`check`, `advertised`, `observe`) and status |
| `bweb_check_challenges_total{result}` | challenges run: `passed`, `failed`, `refused` (an address no range allows, not dialed), `unjudged` (an entry the checker's own store or time failed) |
| `bweb_check_challenge_seconds` | one challenge, from its slot to its verdict |
| `bweb_check_cache_hits_total` | verdicts answered from the cache |
| `bweb_check_unjudged_total` | requests answered `503` |
| `bweb_check_challenge_slots`, `bweb_check_challenges_in_flight` | the bound on challenges at once (`check.max_checks`) and how many run. In flight at the bound is saturation |
| `bweb_check_slot_wait_seconds` | the wait for a challenge slot, when every slot was taken |
| `bweb_check_topics_asked` | distinct topics the checker's asks carry now |
