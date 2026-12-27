# Configuration

`bweb` reads one JSON file, named with `-config` (default `bweb.json`). It is
checked whole at start: an error names the setting and the server does not
start.

```bash
bweb -config /etc/bweb/bweb.json
bweb -version
```

## A complete example

```json
{
  "listen": "127.0.0.1:8480",
  "store": {
    "endpoint": "http://127.0.0.1:9000",
    "region": "us-east-1",
    "access_key": "WEBNODEREADKEY01",
    "secret_file": "/etc/bweb/secret",
    "max_reads": 24,
    "read_wait_ms": 2000
  },
  "deny_file": "/etc/bweb/deny.txt",
  "sites": [
    {
      "id": "docs_kqjfmxqhtp",
      "hosts": ["docs.example.com", "www.docs.example.com"],
      "bucket": "docs-kqjfmxqhtp",
      "index": "index.html",
      "error": "404.html",
      "public": true,
      "headers": [
        {"prefix": "/assets/", "set": {"Cache-Control": "public, max-age=31536000, immutable"}},
        {"suffix": ".html", "set": {"Cache-Control": "no-cache"}},
        {"set": {"X-Content-Type-Options": "nosniff"}}
      ]
    }
  ]
}
```

More in [examples/config](../examples/config).

## Server

| Key | Required | Default | Meaning |
| --- | --- | --- | --- |
| `listen` | yes, but in a checker's file | | the address and port `bweb` answers on. Normally loopback or a private address, with the front server in front of it |
| `deny_file` | no | none | a deny list, re-read when it changes ([below](#the-deny-list)). A file named here must exist at start, even empty |
| `metrics_listen` | no | none | an address for `/metrics`, in Prometheus form ([operations.md](operations.md#metrics)). Loopback or a private address |
| `pprof_listen` | no | none | an address for Go's profiles under `/debug/pprof`. Loopback or a private address |
| `sites` | no | none | the sites served. A server with none answers only its health path |
| `engine` | with a site read from its record | | the node's own overlay engine ([below](#sites-read-from-their-records)) |
| `host` | no | none | the node's wallet and its view of the chain ([below](#the-hosts-wallet)) |
| `publisher` | no | none | a site owner's wallet and engines, for `bweb site` ([below](#publishing-a-site)) and `bweb race` ([below](#running-a-hosting-race)) |
| `check` | no | none | the loopback checker, `bweb check` ([check.md](check.md)) |

## Store

Where `bweb` reads from: the node's own bstore gateway. It runs inside
`bweb` (`store.gateway`), or beside it as a process of its own that `bweb`
reads over S3 (`store.endpoint` and its key; path style, Signature Version
4). Give one or the other.

```json
"store": {"gateway": "/etc/bstore/s3d.json"}
```

| Key | Required | Default | Meaning |
| --- | --- | --- | --- |
| `store.gateway` | this, or the endpoint | | the path of a bstore gateway configuration ([operations.md](operations.md#1-the-gateway)). `bweb` opens that gateway in its own process and reads it by a call: every check a read makes is the same, and a node answers nearly three times as many small requests. Do not also run `bstore s3d run` on that configuration: it and its data directory belong to one process at a time. **Sites on demand:** with that gateway configured `read_only` (bstore 0.37.0), a site read from its record is served from the bucket its record names whether or not the gateway's configuration lists it: `bweb` adds the bucket to the gateway when the record names it, with no restart. A gateway that is not `read_only` serves only the buckets its configuration lists. A site whose bucket the gateway does not take (another chain under the same S3 name, or a new bucket on a gateway that is not `read_only`) is not served, `404`, and logged once, until it can be (`bweb_record_polls_total{result="no_bucket"}`) |
| `store.gateway_s3` | no | `false` | also serve that gateway's S3 face at its own `listen`, for other clients of the node's store |
| `store.host_id` | no | `host.host_id` | with `store.gateway`: this host's identity for the leases of that gateway's identities, as `BSTORE_HOST_ID` is for `bstore s3d run` ([below](#one-host-at-a-time)). Set it to the host id the gateway's homes were leased under (the one `bstore s3d init` ran with), and keep it the same across restarts. Empty is `host.host_id`, and with that empty too what the system reports. `-host-id` overrides it. Refused without `store.gateway` |
| `store.endpoint` | this, or the gateway | | `http://127.0.0.1:9000` and the like: scheme, host and port, no path |
| `store.region` | no | `us-east-1` | the region the gateway signs with (bstore's `region`) |
| `store.access_key` | with the endpoint | | an access key of the gateway. Give `bweb` a key of its own whose identity the bucket owner has never named a writer: it can then read and never write |
| `store.secret` | one of the two | | the key's secret, inline |
| `store.secret_file` | one of the two | | a file holding the secret (whitespace trimmed); preferred, mode `0600` |
| `store.max_reads` | no | `24` | reads in flight to the store at once, in either form. Keep it under the gateway's `limits.reads` (32 by default), so a burst waits here instead of being refused there |
| `store.read_wait_ms` | no | `2000` | how long a read waits for one of those slots before it is answered `503` |

## Sites

A site is the S3 website configuration of one bucket: the names it answers to
and how its keys map to pages.

| Key | Required | Default | Meaning |
| --- | --- | --- | --- |
| `id` | yes | | the site's identifier: the bucket's bstore name (`docs_kqjfmxqhtp`). It is what `site:` entries in the deny list name |
| `hosts` | yes | | the host names the site answers to, without a port. Compared without case. A name belongs to one site only |
| `bucket` | yes | | the bucket's S3 name: the bstore name with `_` replaced by `-` |
| `index` | no | `index.html` | the index document a path ending in `/` serves. A file name, not a path |
| `error` | no | none | the key of the document served with a `404`. Without one, a plain `404` |
| `public` | no | `false` | only a public site is served; a site with `false` answers `404` as if it were absent. A switch to take a site down on this node without removing it |
| `headers` | no | none | response header rules ([below](#header-rules)) |

### Sites read from their records

A site entry with no `bucket` is read from the site's record: the token its
owner mints and updates ([spec.md](spec.md) section 2). The record carries
the bucket, the names, the index and error documents, the public flag and the
header rules, so the node's file names only the site:

```json
"engine": {"url": "http://127.0.0.1:8280"},
"sites": [
  {"id": "5f1c3a9e0b7d42688f2e6a1c9d04b3e75a8c1f60e2d94b7a3c5e8f10926d4b7c"},
  {"id": "a04e7c2b915d38f66b0a4e1d7c93f2585e1b6d40c8a72f39d15e0b84c6a9f3e2", "hosts": ["www.example.org"]}
]
```

| Key | Required | Default | Meaning |
| --- | --- | --- | --- |
| `engine.url` | yes | | the node's own overlay engine, with bweb's module mounted and the site in `BWEB_SITES` |
| `engine.submit` | no | `engine.url` | where the node publishes its own records (its advertisements): the engine, or an overlay bridge's facade, which hands each to its engine and carries it on the plane to every engine that takes the site's topic. Then a race client or a renderer asking any of those engines finds this node, not only one asking the node's own. Lookups still go to `engine.url` |
| `engine.refresh_ms` | no | `2000` | how often each record is read again: how soon a new token's settings are served. At least 100 |
| `engine.ask_topics` | no | `false` | ask the engine to carry each such site's topics ([below](#asking-the-engine-for-topics)) |
| `engine.ask_ttl_seconds` | no | `600` | an ask's lifetime; asked again at half of it. From 10 to 604800, and no more than the engine allows |
| `id` | yes | | the site id, 64 lower-case hex digits. It is also what `site:` entries in the deny list name |
| `hosts` | no | the record's | the names this node binds to the site. Given, they replace the names the record claims |

`index`, `error`, `public` and `headers` may not be set on such an entry.

| Situation | What the node does |
| --- | --- |
| The owner mints a new token | serves its settings within `refresh_ms`, with no restart |
| The site has no token yet, or its owner closed it | does not serve it (`404`) |
| The record says `public: false` | does not serve it (`404`) |
| The engine does not answer | keeps serving the last settings it read |
| Two records claim one name and the file binds it to neither | serves the name for neither: a name in a record is a claim, not ownership. Bind it with `hosts` |
| A site of the file and a record claim one name | the file's site keeps it |

The engine admitted each token against the chain's headers, and it is the
node's own, asked over loopback. `bweb` checks that a token is the site's (its
id, its owner's lock and signature) and does not check its proof again. The
node's gateway must serve the record's bucket under its S3 name with the
owner and bucket id the record names; `bweb` cannot check that through S3.

### Asking the engine for topics

An engine carries only the topics it is told to. With `engine.ask_topics`,
`bweb` tells it: one ask a site, named `bweb-<site id>`, kept alive at half
its lifetime.

| When | The ask carries |
| --- | --- |
| At start | the site's topic, `tm_bweb_` and the site id's first 56 hex digits, so the site's record can arrive |
| Once a record names the bucket | also the bucket's two topics and the bucket itself (`BSTORE_BUCKETS`, `BSTORE_SERVED`), so its content arrives |
| The ask changes | the new one replaces the old under the same name, and is sent once more 12 s later, so a late copy of the old one cannot stand |
| The site has no token for a while | unchanged: the bucket is kept |
| `bweb` stops | nothing is withdrawn: a restart asks again within the lifetime, and a site taken out of the file lapses after it |

What it needs:

- The engine on the same host as `bweb`: the engine takes asks from
  loopback only.
- An engine with topics on demand (overlay-engine v0.19.0 or later) whose
  `OVERLAY_TOPICS_DYNAMIC_KEYS` lists `OVERLAY_TOPICS`, `BWEB_SITES`,
  `BSTORE_BUCKETS` and `BSTORE_SERVED`, with room for one ask a site.

An engine that refuses an ask is logged at every try (`ENGINE REFUSED`);
nothing it asked for is carried until the engine's settings allow it. Without
`ask_topics`, name the site in the engine's own `BWEB_SITES` and its topics in
`OVERLAY_TOPICS`.

### Header rules

Each rule names a path prefix, a path suffix, or both (either may be empty), and
the headers it sets. Rules are tried in order; for each header name, the first
rule that matches and sets that name wins.

A rule matches the key that was served, with a leading `/`: a request for `/`
is matched as `/index.html`, `/about/` as `/about/index.html`, and a missing
page's error document as `/404.html` (its own key). Rules apply to objects
answered from the bucket (`200`, `206`, `304`, `412`, `416`, and the error document's `404`);
not to redirects, refusals, failures or a plain `404`.

```json
"headers": [
  {"prefix": "/assets/", "set": {"Cache-Control": "public, max-age=31536000, immutable"}},
  {"suffix": ".html", "set": {"Cache-Control": "no-cache"}},
  {"set": {"X-Content-Type-Options": "nosniff", "Referrer-Policy": "strict-origin-when-cross-origin"}}
]
```

A rule may not set the headers that describe the bytes: `Content-Length`,
`Content-Range`, `ETag`, `Accept-Ranges`, `Transfer-Encoding`, `Connection` or
`Date`. A configuration that tries is refused at start. A rule that names a
`Bweb-` header sets nothing: those are the node's own
([server.md](server.md#headers)).

## The host's wallet

A node that advertises the sites it serves pays a miner fee for each
advertisement from a wallet of its own. The wallet is created once, funded by
an ordinary payment, and never leaves the node.

```json
"host": {
  "data": "/var/lib/bweb",
  "network": "main"
}
```

| Key | Required | Default | Meaning |
| --- | --- | --- | --- |
| `host.data` | with any `host` key | | the directory that holds the wallet and the host's state. Mode `0700`: it holds a private key. Back it up. One process holds it at a time: a command run while a node that uses the wallet is serving is refused, so stop the node to fund it |
| `host.host_id` | no | what the system reports | this host's identity for the data directory's lease ([below](#one-host-at-a-time)), in place of the machine identifier and host name: for a host with no lasting identity of its own, above all a container. Keep it the same across restarts (the deployment's name for the instance) and different between instances. `-host-id` overrides it. A `host_id` read from a file inside the data directory is refused ([below](#one-host-at-a-time)); bweb reads no environment variable for it. Hashed before it is written. `publisher.host_id` is the same for the publisher's directory |
| `host.network` | with `host.data` | | `main`, `test` or `regtest` |
| `host.chain` | on regtest | `woc:<network>` | the chain view: `woc:main`, `woc:test` or `asset:URL` (a node's asset API) |
| `host.settle` | on regtest | the network's public arcade | where transactions are broadcast: `arcade:URL`, `arc:URL` or `rpc:URL` |
| `host.headers` | on regtest | `woc:<network>` | the header source every proof is checked against: `woc:main`, `woc:test`, `chaintracks:URL`, `bhs:URL`, `arcade:URL`, `wallet:URL` (a BRC-100 wallet's HTTP interface), or the URL of an overlay bridge |
| `host.arcade_key` | no | none | the bearer token of an arcade or ARC leg |
| `host.rpc_user`, `host.rpc_pass_file` | no | none | credentials of an `rpc:` leg |
| `host.fee` | no | 100 satoshis per 1,000 bytes | the miner fee policy |

The chain keys are bstore's and mean the same
([bstore docs/provider.md](https://github.com/lightwebinc/bstore/blob/main/docs/provider.md)).

```bash
bweb init -data /var/lib/bweb                       # once; prints the identity key
bweb address -config /etc/bweb/bweb.json            # the identity key, the fund address, the balance
bweb fund -config /etc/bweb/bweb.json -txid <txid>  # take a mined payment to the fund address
bweb fund -config /etc/bweb/bweb.json -beef pay.beef  # or a payment a wallet handed over as BEEF
bweb help | bweb version
```

`address` and `fund` take `-publisher` for [the publisher's wallet](#publishing-a-site).

| Command | What it does |
| --- | --- |
| `init` | creates the wallet under `-data`; refuses a directory that holds one |
| `address` | prints the identity key (what the node's advertisements name), the address to pay, and what the wallet holds |
| `fund -txid` | fetches the payment with its proof, checks the proof against the headers, and takes the outputs that pay the fund address. Taking a payment twice adds nothing |
| `fund -beef` | the same for a payment handed over as BEEF; one not mined yet waits in the wallet until it mines (`-refuse-unmined` refuses it) |
| `fund -blocks N` | mines `N` blocks to the fund address: only on a regtest chain you run |

Serving does not use the wallet: a node with no `host` block serves as before.

### One host at a time

A data directory holds coin and the record of what it spent, so it is used
from one host at a time; two hosts would each spend what the other already
spent. The file `lock` in it excludes other bweb processes on the same host
only: it does not reach across hosts on a shared or synchronized file tree.
So the first process that takes the directory also writes the file `lease`,
naming this host, and the lease stays when the process ends. A process on
another host is refused with the name of the host that holds the lease.

Serving, `init`, `address`, `fund`, `site` and `race` take `-take-lease`
and `-host-id ID`. Serving takes them only with `host.url` or
`store.gateway`, the cases in which it opens a data directory; without
either they are refused (exit 2), since there is no lease for them to act
on. With `store.gateway` they act on the gateway's identities too: bstore
leases each identity's home as `bstore s3d run` does, and `bweb` names
this host to those leases by `store.host_id` (or `host.host_id`). To move a
data directory to another host:

1. Stop every bweb process that uses it on the old host (the serving node
   too).
2. Bring the files across (wait for the synchronized folder, or copy the
   whole directory).
3. Run one command on the new host with `-take-lease`, for example
   `bweb address -config /etc/bweb/bweb.json -take-lease` (add `-publisher`
   for the publisher's directory). Later commands need no flag.

A container is made again with a new host name and no machine identity:
set `host_id` to a value that stays the same for the instance, and run once
with `-take-lease` when an existing directory first gets one. A lease taken
under a `host_id` is that identity's alone.

Keep `host_id` in a configuration file outside the data directory (for
example `/etc/bweb/bweb.json`), or pass `-host-id`; bweb reads no
environment variable for it. A `host_id` in a file inside the directory
would move with it to the next host and make the two hosts one to the
lease, so a command that would use it is refused (exit 2), naming the key
and `-host-id`. `-host-id` given over it is accepted.

The lease is a record, not an arbiter: two hosts that start on a directory
with no lease in the same moment can both succeed, and on a tree that is
copied rather than shared a host sees the other's lease only once it has
been copied. The rules are bcommon's
[`homelock`](https://github.com/lightwebinc/bcommon/blob/main/docs/configuration.md#home-lock-homelock).

### Advertising

With `host.url` set, the node advertises each site it serves from its record
([spec.md](spec.md) section 4): a mined record under the node's key that
says where the site is served, which a publisher's hosting race and an
auditor read.

```json
"host": {
  "data": "/var/lib/bweb",
  "network": "main",
  "url": "https://node1.example.net",
  "location": "LAX",
  "country": "US",
  "subdivision": "US-CA"
}
```

| Key | Required | Default | Meaning |
| --- | --- | --- | --- |
| `host.url` | to advertise | | where readers and auditors reach this node: a scheme, a host and optionally a port, nothing else. Needs `engine.url` |
| `host.location` | with `host.url` | | the node's IATA metro code, three upper-case letters |
| `host.country` | with `host.url` | | ISO 3166-1 alpha-2 |
| `host.subdivision` | no | none | ISO 3166-2, in that country (`US-CA`) |
| `host.advertise` | no | `terms` | `terms`: advertise a site only while it has hosting terms open (that meet `host.terms`, when set), and through any term a race paid this node for, so the publisher can audit it. `always`: every site served |
| `host.term_seconds` | no | `86400` | how long an advertisement lasts. From 600 to a year |
| `host.renew_before_seconds` | no | a quarter of the term | how long before its expiry an advertisement is renewed |
| `host.terms` | no | none | the node's own hosting terms (below): published at `/.well-known/bweb/terms`, and, with `advertise` `terms`, applied |

### The node's own terms

A node says what it asks to serve a site for one term, and with
`host.advertise` `terms` it advertises a site only while an open race of the
site's owner meets that ([spec.md](spec.md) section 7):

```json
"terms": { "minimum": 2000, "per_gib_day": 250, "largest_site_bytes": 10737418240, "min_depth": 1 }
```

| Key | Default | Meaning |
| --- | --- | --- |
| `minimum` | 0 | the least, in satoshis, a race's lowest paid rank must get for one term |
| `per_gib_day` | 0 | satoshis for each GiB of the site and each day of the term, rounded up: a site of 2 GiB for a 12-hour term at 250 asks 250. Zero prices by `minimum` alone |
| `largest_site_bytes` | none | the largest site the node takes |
| `min_depth` | 1 | blocks deep a race's terms must be before the node advertises for them (1 is mined), at most 1,008 |

A race meets them when its terms are the site owner's, at least `min_depth`
blocks deep under the node's own headers, the site is no larger than
`largest_site_bytes`, and the race's lowest paid rank gets at least the
node's price: the larger of `minimum` and `per_gib_day` for the site's size
and the race's term. The site's size is what the node's store lists for its
bucket (either kind of store lists, within two minutes), kept ten minutes.
A listing that fails is tried again after a minute, and the last size
listed stands for an hour meanwhile; with none, terms that price by size
or bound it are not met. A race that does not meet them is logged with the
reason, once:

```text
bweb: advertise: site <id>: no open race meets this node's terms (race <id>: its lowest paid rank gets 12426 satoshis; this node asks 15000 for this site and term); not advertised
```

`GET /.well-known/bweb/terms`, on any host name, answers them, as a
provider's terms are answered, for a publisher deciding what to offer:

```json
{"service": "bweb", "terms": 1, "advertise": "terms", "settle": "/.well-known/bweb/settle",
 "location": {"location": "LAX", "country": "US", "subdivision": "US-CA"},
 "hosting": {"minimum": 2000, "perGiBDay": 250, "largestSite": 10737418240, "minDepth": 1}}
```

The document informs; the node's decision to advertise is what holds a
race to its terms. With `advertise` `always` a node publishes its terms but
advertises every site it serves; the document's `advertise` says which. A
node without `host.terms` answers the same document without `hosting`, and
in `terms` mode advertises for any open race.

What the node does, by itself:

| When | It |
| --- | --- |
| A served site has no advertisement (and, with `terms`, has terms open that meet `host.terms`) | mints one. Every advertisement due at one time, first or renewal, goes in one transaction paid by one wallet coin, 64 to a transaction; the change returns to the wallet. Up to 64 sites take one block; each further 64 take a further coin, or wait a block for the change |
| An advertisement is within `renew_before_seconds` of its expiry | renews it with a successor that spends it, so it keeps its place in a race |
| `host.url` or the location changes | renews at once, saying the new values |
| A transaction mines | submits it, alone with its proof, to the site's topic at the engine |
| A site stops being served (closed, not public, taken out of the file) | stops renewing; the advertisement runs out at its expiry |
| The wallet has no coin | logs the address to pay and mints nothing |
| No coin is large enough for all that is due | pays for the first half with one coin, and so on down to one; the rest follow from the wallet's next coin |
| The network refuses a transaction (an input was spent some other way) | drops it. Its coin returns to the wallet when the chain shows it unspent; each advertisement it renewed stands again, or, when that one was spent, the next pass mints afresh. A site whose advertisement is spent by a transaction not yet mined waits for the chain's answer; the other sites do not wait for it |
| The engine does not take a mined advertisement | logs it (`is the site in the engine's BWEB_SITES?`) and offers it again every pass; it is still renewed in its time |

Each transaction is written to `ads.json` in the data directory, with the
coin it spends, before it is sent. A node stopped at any point finishes at
its next start: it sends the transaction again, waits for its block, takes
the change and publishes. One gap remains: a node killed in the instant
between taking a coin and writing that file leaves the coin out of the
wallet, unspent on the chain; `bweb fund -txid` with the coin's transaction
takes it back. While a node that advertises is running it holds
the wallet, so `bweb address` and `bweb fund` are refused until it stops.

An advertisement costs its share of a miner fee. A transaction with one
first advertisement is about 450 bytes and one renewal about 560, each 100
satoshis at the default policy (its floor); each further advertisement in
the transaction adds about 250 bytes, each further renewal about 370. Eight
sites are first advertised in about 2,200 bytes (220 satoshis) and renewed
in about 3,100 (310 satoshis): at a day's term, some 40 satoshis a site a
day, and 100 for a node with one site.

## Publishing a site

A site's owner makes the site with `bweb site`: a record, signed by the
bucket owner's key, that says which bucket the site reads, the names it
answers to and how it is served ([spec.md](spec.md) section 2). Nodes that
serve the site read that record; the owner changes the site everywhere by
minting the record's next token.

The block sits in a whole configuration file: every command that reads the
file checks all of it, so a publisher's file also carries `listen` and a
`store` block, as a node's does.

```json
"publisher": {
  "data": "/var/lib/bweb-publisher",
  "identity_file": "/home/alice/.bstore/wallet/identity.json",
  "network": "main",
  "engines": ["https://overlay-1.example.net", "https://overlay-2.example.net"]
}
```

| Key | Required | Default | Meaning |
| --- | --- | --- | --- |
| `publisher.data` | yes | | where the publisher's coin and its sites' chains are kept. Mode `0700`. Back it up: it holds each site's chain |
| `publisher.identity_file` | no | the identity `bweb init` made under `data` | the bucket owner's identity file. A site's key is its bucket owner's key, so name the identity that owns the bucket. The file is read, never written; the owner's bstore wallet is not touched |
| `publisher.engines` | yes | | the overlay engines the site's tokens and a race's records are submitted to, and that a race asks for the servers advertising the site. Name every engine a serving node publishes at: a node publishes its advertisement at its own engine, and at no other unless its `engine.submit` carries it further |
| `publisher.challenge_private` | no | `false` | let a race challenge a server whose advertised address is loopback, private, link-local, shared (100.64.0.0/10), reserved or NAT64. Off, such a server fails unread: an advertisement is anyone's, and its URL must not point your client at your own network. On for a test network |
| `publisher.org.hall`, `publisher.org.origin`, `publisher.org.hosts` | for `site anchor` | | the borg organization that grants delegates: its hall, its origin (the outpoint its chain began on, 72 hex digits) and the hosts its records are read from, two or more independent ones. The organization is read through `host`'s chain view, which then needs a header source that serves header fields (`chaintracks:URL`, `arcade:URL` for bheaderd's chaintracks, `bhs:URL` or `woc:<network>`; a bare URL is refused) and a node's spend view (`asset:URL`, or `spend=asset:URL` in a `chain` list), whose best block each "unspent" is read as of. Delegates are decided strictly: none is applied while the organization's chain is halted or its tip has an unmined spend |
| `publisher.delegates` | no | | delegates' keys (66 hex digits), each named a writer of the site's bucket (`bstore anchor -add-writer`) |
| `publisher.bstore`, `publisher.bstore_home` | for `site anchor` | `bstore`, | the bstore command (0.39.0 or later: `anchor -only-writer`) and the owner's bstore home it anchors from |
| `publisher.network`, `chain`, `settle`, `headers`, `arcade_key`, `rpc_user`, `rpc_pass_file`, `fee` | as for `host` | | the chain settings, as [the host's](#the-hosts-wallet) |

```bash
bweb address -publisher -config bweb.json            # the address to pay
bweb fund -publisher -config bweb.json -txid <txid>  # take the payment
bweb site mint -config bweb.json -bucket docs_kqjfmxqhtp -bucket-id <hex> \
     -hosts docs.example.com,www.docs.example.com -error 404.html -headers rules.json
bweb site update -config bweb.json -site <id> -index start.html
bweb site publish -config bweb.json
bweb site show -config bweb.json -site <id>
```

| Command | What it does |
| --- | --- |
| `site mint` | prints the site's id, then mints two transactions: an output of the owner's site chain key, and the first token, which spends it. The id is fixed by that output and the owner's key |
| `site update` | mints the site's next token. A setting not given keeps its value |
| `site publish` | finishes what a stopped command left, and sends the latest token to every engine that has not taken it |
| `site show` | the sites held; with `-site`, one site's settings, tokens and the engines that hold its latest |

Settings: `-hosts`, `-index` (default `index.html`), `-error`, `-public`
(default true; `-public=false` takes the site down on every node),
`-headers FILE`, a JSON list of [header rules](#header-rules), and
`-redirects FILE`, a JSON list of redirect rules
([user-guide.md](user-guide.md#4-make-a-site)).

Order of work for a new site:

1. Mint it. The id is printed at once; the command then waits for two blocks.
2. Give the id to the nodes that will serve it (`sites: [{"id": "..."}]`).
   An engine takes a site's token only once it carries the site's topic,
   which a node's `engine.ask_topics` asks for.
3. Run `bweb site publish`. Each node serves the site within its
   `engine.refresh_ms`.

A mint costs about 200 satoshis: two miner fees and the token's own satoshi.
The chain output holds 1,000 satoshis while the mint runs, and about 900 of
them return as change. An update costs one fee.
Every transaction is written to `sites.json` in the data directory, with the
coin it spends, before it is sent; a command stopped at any point is
finished by running it or `site publish` again.

## Running a hosting race

A site's owner pays servers to serve it with a hosting race
([spec.md](spec.md) section 7): a bounty for one term, paid to the first
servers that prove, by ordinary reads, that they serve the site. It is run
with `bweb race`, from the same `publisher` block, wallet and engines as
`bweb site`. The `store` block names the publisher's own bstore gateway by
its S3 endpoint and a key that may list and read the site's bucket: a
challenge compares what a server answers with what that gateway proves.

```bash
bweb race open -config bweb.json -site <id> -satoshis 30000 -k 3 -t 1 \
     -term 86400 -deadline 144 -checks 8 -first-byte 2000
bweb race run -config bweb.json -site <id>
bweb race run -config bweb.json -site <id> -close
bweb race audit -config bweb.json -site <id> -every 10m
bweb race show -config bweb.json -race <race id>
bweb race reclaim -config bweb.json -race <race id>
```

| Command | What it does |
| --- | --- |
| `race open` | prints the race's id, mints the hosting terms beside a hosting output of the bounty, waits for their block and hands them to the engines. One race a site at a time |
| `race run` | asks every engine for the site's advertisements, ranks the servers by the block of each one's first advertisement (read from the chain, not from an engine), challenges them in rank order until `K` have passed (at most `3K + 8` servers a run), publishes an outcome record for each challenge, and, once `K` have passed, pays them by rank in one transaction and sends each one its remittance at its advertised address (one held or not answered is sent again by the next `race run` for the race or its site, twelve times at most). With fewer, the race stays open and the command says so (and exits non-zero): run it again as servers arrive |
| `race run -close` | settles with the servers that have passed when at least `t` have; otherwise closes the race with nothing paid |
| `race run -retry` | challenges again the servers that failed, in this race or the site's last. Without it a server that failed is not challenged again in the same race, and one that failed in the site's last race (its challenge, or its audits during the term) is skipped for this one |
| `race run -outcomes=false` | publishes no outcome records (a race then needs no funding tree) |
| `race audit` | while a settled race's term runs (counted from when the client saw the settlement mined), challenges each server it paid again, at the address it advertises then, and publishes each outcome. A server that no longer advertises the site fails unread. One whose latest audit failed, or at least half did, is skipped by the site's next race. `-every 10m` repeats it at three quarters to five quarters of that interval (at least a minute) until the term ends, or until five rounds in a row fail, opening the wallet only for each round |
| `race show` | the races held; with `-race`, one race: its servers, their challenges, its settlement, each payee's remittance (`remitted`, or why it is not sent again), when its term ends and its audits |
| `race reclaim` | spends an unpaid bounty back to the wallet, once the race's deadline has come |

| Term | Flag | Default | Meaning |
| --- | --- | --- | --- |
| Bounty | `-satoshis` | required | paid out whole, by rank: with three paid, about 42%, 34% and 24% |
| `K` | `-k` | 3 | servers paid. 1 to 64 |
| `t` | `-t` | 1 | servers that must pass before any is paid. 1 to `K` |
| Term | `-term` | 86400 | seconds a paid server is expected to stay advertised and serving. Keep it short: a server that stops after it is paid costs at most one term |
| Deadline | `-deadline` | 144 | blocks after the terms mine when the bounty may be reclaimed. A race is not run past it |
| Reads | `-checks` | 8 | reads in a challenge. With 3 or more, one is the directory path and one an absent key |
| First byte | `-first-byte` | 2000 | the most milliseconds a read's first byte may take, measured from where the command runs |

What a race costs beyond its bounty: the terms' own satoshi and three miner
fees (the terms, the settlement, and a funding tree of one satoshi for each
outcome record it may publish, 8 to 64 of them). Outcome records are not
mined and pay no fee. Audits publish an outcome each. A race's tree used
up, the next outcome mints another (of 64 outputs once the race is settled)
and waits for its block; an outcome that could not be minted is published
at the next run.

Every transaction is written to `races.json` in the data directory, with
the coin it spends, before it is sent; a command stopped at any point is
finished by `bweb race run`. Back the directory up: it holds each race's
terms, which a settlement or a reclaim spends.

### What a serving node does

A node that advertises needs nothing more to race. It is challenged by
ordinary reads at `host.url`, which cost it nothing a reader's do not.
It is told when it is paid: once a settlement mines, the publisher's
client sends each payee a remittance at `POST /.well-known/bweb/settle`
on `host.url` (any host name). The node takes it only when everything in it
follows from the race ([spec.md](spec.md) section 7): the terms are the
site owner's, the output pays the key it derives for itself, and both
transactions verify against its own headers. The payment goes into the
wallet at once and is recorded at the next pass:

```text
bweb: site <id>: paid 12600 satoshis at rank 1 by race <race id> (<txid>.0), remitted
```

| Answer | When |
| --- | --- |
| `200` | the payment is in the wallet (again `200` for one taken before) |
| `202` | a transaction cannot be checked against the node's headers yet: sent again later |
| `400` | something in it does not follow from the race |
| `405`, `413` | not a `POST`; a body past 256 KiB |
| `429` | past 60 remittances a minute from one address, counted once a remittance's own parts agree. Behind a front server, every remittance comes from the front's address |
| `503` | the node's headers, engine or chain view did not answer |

A payment goes into the wallet once, ever. A remittance is public data and
stays valid after the node spends what it paid, so the node keeps every
outpoint it has taken, by remittance or by the scan below, in
`remits/taken` under `host.data`, and asks the chain about one it took
before it kept them. Back that file up with the wallet.

A node that missed its remittance still finds its payment: each pass, it
remembers the open races of the sites it advertises (the terms its engine
lists, verified against its own headers and signed by the site's owner),
watches each hosting output, and when one is spent looks in the spending
transaction for the output of each rank it could hold. One it finds is
taken into the wallet once its transaction has mined, and logged the same
way, without `remitted`. A payment is counted once, however it is found.
`bweb_remittances_total{result}` counts the route's answers: `taken`,
`held`, `refused`, `busy`, `limited`.

The races watched and the payments taken are kept in `ads.json`.

A settlement or a reclaim carries no record, so no engine is told that a
race's hosting output is spent. Two things close the gap. A node with
`host.advertise` `terms` holds each terms record the engine answers to its
own chain view (`host.chain`): terms whose hosting output a mined
transaction spent are not open, so the node stops advertising once the race
settles. And an engine stops answering terms once their deadline has passed
by its headers. When the chain cannot answer, the node counts the terms as
open, as before. The race itself never depended on the engine: the
publisher's client and a node's payment watch both ask the chain what is
spent.

## The deny list

What this node refuses to serve, one entry a line. Blank lines and lines
starting with `#` are skipped.

| Entry | Refuses, with `451` |
| --- | --- |
| `site:<id>` | a whole site, before the store is asked |
| `owner:<key>` | every site read from its record whose owner is this key (66 hex digits), before the store is asked. A site with a bucket in the configuration has no owner here |
| `host:<name>` | a site by the name it was asked by, before the store is asked |
| `root:<hex>` | an object by its closure root (the gateway's `x-amz-meta-bstore-root`) |
| `sha256:<hex>` | an object by its content hash, its `ETag` |
| `h:<hex>` | any entry above by the SHA-256 of its text (`bweb abuse hash -target site:spam_qzkxwlrmbn`), so a list of the worst content can be shared without being a directory of it |

Anything after a `#` is a comment. A refusal is `451` with the operator's
policy linked (`Link: <policy>; rel="blocked-by"`, RFC 7725) when the
`operator` block names one, and is counted in `bweb_refused_total{by}`.
Every answer for a site carries `Bweb-Site: <id>`, so a reporter can name
what was served.

```text
# Refused on this node, 2026-11-23, report 41.
site:spam_qzkxwlrmbn
sha256:87610e722b958af4eaf2c697a4b2088ec51c6a52e9b626852410ea1492e8b255
```

The file is the host's deny file: a storage provider and a zone renderer on
the same host read it too, and their own kinds (`origin:`, `domain:`) are
passed over here. A `key:` line is an `owner:` line by its other name, and
refuses the same sites. A line that is not an entry of any kind
refuses nothing, and is logged with its line number (`bweb: deny list: line
7: ...`) each time the file is read; every other line applies. An `owner:`
value must be a compressed public key.

The file is re-read when it changes; no restart. It must exist at start. A
list that cannot be read later leaves the last one in force, and an error page that is on the list is not
served either. Working with it: [operations.md](operations.md#5-the-deny-list).

## The abuse desk

With an `operator` block the node takes abuse reports itself and keeps a
signed record of what it did. Policy stays with the operator: nothing here
binds another node.

```json
"operator": {
  "contact": "abuse@node.example",
  "policy": "https://node.example/abuse-policy",
  "dir": "/var/lib/bweb/abuse",
  "key_file": "/etc/bweb/operator.key",
  "recognized": ["02…a reporter's key"],
  "reports_per_minute": 10
}
```

| Key | Required | Default | Meaning |
| --- | --- | --- | --- |
| `operator.contact` | yes | | the abuse contact, an address or a URL, answered at `/.well-known/bweb/operator` |
| `operator.policy` | no | | the policy URL, linked from every refusal |
| `operator.dir` | yes | | reports waiting (`queue/`), decided (`done/`) and the action log (`actions.log`) |
| `operator.key_file` | yes | | the operator's key, 64 hex digits (`bweb abuse keygen`); it signs every decision |
| `operator.recognized` | no | | reporter keys whose reports are applied at once; any other waits for the operator |
| `operator.reports_per_minute` | no | `10` | reports taken from one address a minute; past it `429` |
| `operator.max_queue` | no | `1000` | reports waiting from reporters not recognized; past it `503` until the operator decides some. A recognized reporter is never refused for it |
| `operator.trusted_proxies` | no | | the front servers (addresses or CIDRs) whose `X-Forwarded-For` names the reporter's address; behind Caddy or NGINX on loopback, `["127.0.0.1", "::1"]`. From anywhere else the header is not read |

Needs `deny_file`: a refusal is a line appended to it, with the report it
answers in its comment, and the node reads it again at once. The server and
the `bweb abuse` commands share the directory under a file lock. A report
is named by the SHA-256 of what it says, not of its signature, so the same
report sent again is `known`. Keep `done/` at least 30 days (a report older
than that is refused anyway), or a decided report sent again is decided
again. The two routes are answered on every host name the node serves.

| Route | Answers |
| --- | --- |
| `GET /.well-known/bweb/operator` | `{"contact", "policy", "report", "operator_key"}` |
| `POST /.well-known/bweb/report` | a signed report (below), at most 16 KiB: `{"status": "applied" \| "queued" \| "known", "id"}`, or `400` with the reason |

A report is JSON: `version` 1, `reporter` (a compressed key, hex),
`target` (a deny entry: `site:`, `owner:`, `host:`, `root:` or
`sha256:`), `category` (phishing, malware, csam, copyright, fraud,
harassment, spam, other), `evidence` (a reference, at most 2,048 bytes),
`jurisdiction`, `action` (`refuse`), `created` (Unix seconds, within the
last 30 days and at most 10 minutes ahead of the node's clock), and `signature`: the reporter's DER signature, hex, over the
SHA-256 of these lines joined by newlines: `bweb abuse report v1`, the
version, the reporter, the target, the category, the SHA-256 of the
evidence in hex, the jurisdiction, the action, the created time.
`bweb abuse report` writes, signs and sends one.

Each decision is a line of `actions.log`: the time, `refuse` or `decline`,
the deny entry, the report, its reporter and category, how it was decided
(`recognized reporter` or `operator`), a note, the policy, and the
operator's key and signature. `bweb abuse log` prints it and checks every
signature.

## Checks at start

| Refused | Because |
| --- | --- |
| no `listen` (and no `check.listen`), or `bweb -config` on a file with no `listen` | the server has nowhere to answer |
| neither `store.gateway` nor `store.endpoint` with its `access_key` and secret; or both | it cannot read, or it is told two places to read |
| `store.gateway` naming a configuration that does not load, an identity that was not made (`bstore s3d init`), or a gateway that does not name a configured site's bucket | the gateway in the process would not start, or could not serve the site. A site read from its record is not checked at start: a `read_only` gateway takes its bucket when the record names it, and a site whose bucket the gateway does not take is not served (`404`), with the reason logged ([above](#store)) |
| a `secret_file` or `deny_file` that cannot be read | the server would run without its key or its refusals |
| a negative `max_reads` or `read_wait_ms` | they are bounds |
| a site without `id`, `bucket` or a host | it cannot be addressed |
| an `index` with a `/` | it is a file name |
| one host name in two sites | a request must select one site |
| a rule setting a header that describes the bytes | the bytes are the gateway's, proven; a rule cannot restate them |
| a `check.listen` that is not a loopback IP address and a port, or a `check` setting without it | the checker answers its own node only |
| a `check` block without `engine.url`, `store.endpoint` or a header source; a `check.token_file` that cannot be read or is empty; a bound out of range; a `check.private` entry that is not a CIDR range | the checker would have nothing to read, prove or guard with ([check.md](check.md)) |
