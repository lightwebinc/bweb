# Changelog

All notable changes. Versions follow [semantic versioning](https://semver.org);
until 1.0, a minor release may change the configuration.

## 0.20.0 - 2026-12-20

### Changed

- The site record's version 2 (`bws` 0x02, `docs/spec.md` section 2.1):
  the record holds each name as `SHA-256("bweb site name v1" || site ||
  name)` in place of the name, and carries redirect rules (a name or any,
  a path prefix, a target, 301/302/307/308). `bweb site mint` and `update`
  write version 2; `-redirects FILE` sets the rules. Nodes read both
  versions; a version 1 token never follows a version 2 one.
- A redirect's added path is taken from the request path as sent and
  percent-encoded; a backslash in a prefix, a target or the added path is
  refused, and a path `Location` never starts with `//` or `/\`.
- Names are folded ASCII only (any other byte matches no site), lower
  case, one trailing dot off. A node keeps what each name it is asked for
  resolved to, per load of its sites, so a name asked again costs no hash.
- The fixed front (`docs/front.md`): one Caddy file and one NGINX file for
  the release, with nothing in them about any one site, and a short
  operator include. Caddy asks `bweb`'s new gate,
  `GET /.well-known/bweb/gate?domain=`, before it obtains a certificate
  (loopback only, 404 through a proxy, at most 4 yes answers a name and
  40 a site an hour, then 429); NGINX reads a certificate path only for a
  TLS name of lower-case labels; P-384 keys kept across renewals.
  `bweb front digest`, `print`, `names` and `check` (the same requests
  through the front and straight to `bweb`, compared, with a node_exporter
  textfile). Digests: Caddyfile
  `8844e186ac6d3811f8051e9388b731e285c9d9e3a85310d055cf86bd102d877a`,
  nginx.conf
  `4e0c53fd781fd7bfe1fa992bcbcabc6d62ba7f8f8c1e6f14cdc0a48ef823bf78`.
- The loopback checker (`bweb check`, bdns's contract): `/v1/check` takes
  `name`, `tls_port` and up to four `pin`s; with pins each address's TLS
  key is compared with them and the verdict carries `tls`, the hash
  presented. New `/v1/observe`: what a reader should observe for a site at
  a name (status, `ETag`, the record's headers, redirect, the manifest),
  computed from the record and the store. No handshake keeps the
  challenge's verdict (`tls` `""`) only for a server not yet seen with a
  listed key; after one, it fails. TLS checks run in the challenge slots;
  verdicts kept are bounded; with no token, a client address is limited
  to 120 requests a minute (`429`).
- `bweb whois -pin HASH`: trust no certificate authority; the server's TLS
  key must hash to a pin.
- `bweb manifest write` and `check` (`docs/manifest.md`): `/manifest.json`
  written from the zone's `_overlay` and `_trust` bindings (bcommon
  `binding`), stored as an ordinary object, and held to the bindings.
  `-name` is required, and every binding line must be a TXT record whose
  owner stands at that name; `write -out` replaces its file whole; `check`
  compares `metanet.overlays` and `metanet.trust` as canonical JSON.
- Pins bcommon at the commit of its `binding` package (bcommon pull
  request 114), and go-sdk v1.7.12 with it: re-pinned to the bcommon release
  that carries it before this version is tagged.

### Removed

- `examples/caddy` and `examples/nginx`, the per-site front examples: the
  fixed front replaces them. The NGINX front has no cache (a cache answered
  ranges and conditional requests for objects it would not keep with a
  whole 200).

### Upgrade

- A front from the old examples keeps working. To move to the fixed one,
  install `bweb front print caddy`, write the operator part, and run
  `bweb front check`.
- A node before this release refuses a version 2 token (`magic`) and keeps
  answering the site's last version 1 token. Upgrade the nodes that serve a
  site before its owner publishes with this release.

## 0.19.1 - 2026-12-19

### Changed

- Pins bcommon v0.56.1 (was v0.54.0), the version overlay-engine pins,
  and borg v0.15.0 (was v0.14.0), the latest borg release. No API change
  reached bweb.

### Fixed

- A node with `store.gateway` opens the gateway under a host id for its identities' leases (bstore 0.48 leases a gateway's homes). The new key `store.host_id` names it (default `host.host_id`), and serving's `-host-id` and `-take-lease` now act on those leases too. Without it a node in a container was refused with `the home ... is leased to the host <container id>`. The quickstart runs bstore 0.48.2.

## 0.19.0 - 2026-12-19

### Changed

- Pins borg v0.14.0 and bcommon v0.54.0, the first tagged releases of borg
  version 2 (the borg pin was an untagged commit of its v2 branch).

- `site anchor` decides delegates with borg version 2 (organizations named `[hall, origin]`). `publisher.org.key` is replaced by `publisher.org.origin`, the 72-hex-digit outpoint the organization's chain began on, and `publisher.org.hosts` must name two or more independent hosts: one host could withhold a revocation unseen. Each kept receipt is borg's signed record and its signature (`record`, `signature`, with the record read out under `receipt`). Spend answers carry the spender and its proof from the chain view, and the reader checks every block it is told about against the configured header source. Delegates are decided strictly: none is applied while the organization's chain is halted or its tip has an unmined spend.

### Upgrade

- With `publisher.org` set, the configuration is refused unless `host.headers` serves header fields (a bare URL, an overlay bridge's native routes, does not: use `chaintracks:URL`, `arcade:URL` for bheaderd's chaintracks, `bhs:URL` or `woc:<network>`) and `host.chain` answers spends from a node (`asset:URL`, or `spend=asset:URL` in a list): each "unspent" is read as of that node's best block. `publisher.org.hall` must keep borg's hall grammar.

## 0.18.3 - 2026-12-16

### Fixed

- Reads of an object no host advertises no longer ask every overlay host on every read: bstore v0.48.2 keeps the empty answer for 5 s (1 s after a host failure), shares one lookup per object, and reuses connections to the hosts. On the lab the 1 KiB read smoke fell from about 110k to 37k a second once an object's holds lapsed.

## 0.18.2 - 2026-12-16

### Changed

- Pins borg v0.13.0, bstore v0.48.1, the versions overlay-engine carries; 0.18.1 was tagged without them and is not released.

## 0.18.1 - 2026-12-16

### Fixed

- The arm64 image carried amd64 binaries. The builder stage set
  defaults on `TARGETOS` and `TARGETARCH`, which replace the platform
  BuildKit passes, so every platform was built for amd64. The arguments
  are now declared without a value, and the build fails if a binary's
  architecture is not its platform's.

- A command refused an existing data directory (another process holds
  it, or another host's lease) no longer changes the directory's mode
  (`init`) or creates `wallet/` in it (a publisher with `identity_file`):
  both now happen only once the lock is held. A refused command can still
  create the data directory itself and its `lock` file, which the lock
  needs.

## 0.18.0 - 2026-12-15

### Upgrading

- A serving unit that passes `-take-lease` or `-host-id` with no
  `host.url` now exits 2 on every start, and a unit with
  `Restart=on-failure` loops until it is edited: remove those flags from
  such units before upgrading. A data directory used from a container
  needs `host_id` (a value that stays the same across restarts) before the
  upgrade, then one command with `-take-lease`.

### Added

- A data directory is used from one host at a time. Besides the lock,
  which excludes other processes on the same host, the first process that
  takes a directory writes a lease naming its host, and a process on
  another host is refused until a command there runs once with
  `-take-lease`. A container sets `host_id` in the `host` or `publisher`
  block (or `-host-id`), a value that stays the same across restarts.
  Serving (with `host.url`), `init`, `address`, `fund`, `site` and `race`
  take both flags; serving without `host.url` refuses them. A `host_id`
  read from a configuration file inside the data directory is refused:
  keep it outside, or pass `-host-id`. There is no environment variable
  for it.

## 0.17.0 - 2026-12-15

### Changed

- The addresses a challenge does not dial are now the one rule the rest
  of the stack uses (bcommon `resolve.IsPublic`), in place of a list kept
  here. Everything refused before is still refused. Also refused now:
  0.0.0.0/8, 240.0.0.0/4, the documentation ranges (192.0.2.0/24,
  198.51.100.0/24, 203.0.113.0/24, 2001:db8::/32), 192.88.99.0/24,
  64:ff9b:1::/48, 6to4 (2002::/16), Teredo (2001::/32) and fec0::/10.
  `publisher.challenge_private` and `check.private` allow them as before.
- bcommon 0.51.0 (was 0.50.0). That rule also refuses the IPv6 discard
  prefix (100::/64), the dummy prefix (100:0:0:1::/64), IPv4-compatible
  (::/96) and IPv4-translated (::ffff:0:0:0/96) addresses, benchmarking
  (2001:2::/48), ORCHID (2001:10::/28), the second documentation prefix
  (3fff::/20) and segment routing SIDs (5f00::/16).
- borg 0.12.2 and bstore 0.47.2. The quick start runs bstore 0.47.2.

## 0.16.2 - 2026-12-14

Go 1.27.5; no other change.

## 0.16.1 - 2026-12-09

### Fixed

- A settlement or a reclaim the network refused is dropped only when the
  chain says the hosting output is unspent, and a race ends as `spent` only
  when the chain names a spender that is not the race's own transaction.
  When the chain source does not answer, nothing is decided and the
  transaction stays on record. Before, a settlement that mined re-encoded
  while the chain source did not answer was dropped, the next run ended
  the race as `spent`, and its servers were never remitted.
- A dropped settlement or reclaim is kept beside the race (`dropped` in
  `races.json`, the last 8 of a race). A run that finds the hosting output
  spent by one of them, or by a transaction of the same effect, adopts it,
  also when another settlement or reclaim was on record by then: the one
  on record is given up and its fee coin returns to the wallet.
- `bweb race reclaim` before the deadline on a race that reads `spent`
  leaves the race as it is.
- A reclaim that mined under another id (re-encoded) is adopted: the race
  ends `reclaimed` and its change is in the wallet. Before, the race ended
  as `spent` and the wallet never learned of the coin.
- `bweb race reclaim` on a race that reads `spent` asks the chain again,
  and reclaims the bounty when the output reads unspent and the deadline
  has come.
- Documentation: the check that the hosting output is unspent, made before
  a settlement or a reclaim is built, is skipped when the chain source
  does not answer. 0.16.0 said `bweb race run` builds on nothing else.

### Changed

- bcommon v0.50.0 (was v0.48.0). Its `race` package pays nobody for a K
  below 1, and reads two transactions as of the same effect only when
  version, lock time and sequence numbers agree too.

## 0.16.0 - 2026-12-08

### Changed

- bcommon v0.48.0 (was v0.46.1) and bstore v0.46.0 (was v0.45.0). The race's
  arithmetic, a node's check of a remittance and of a spend of the hosting
  output, and the publisher's settlement and reclaim transactions are
  bcommon's `race` package, which bstore's hold race runs too. Nothing on
  the wire changes, and no payee output: index, value and script of every
  payout are as before, and the settle route answers as before.
- `bweb race reclaim`: the hosting output pays its own fee, in a transaction
  of one input and one output, where a wallet coin paid it and waited on
  the reclaim's block. A hosting output too small for its fee still takes a
  coin.
- `bweb race run` asks the chain whether the hosting output is unspent
  before it builds a settlement.
- A node reads the transaction that spends a hosting output with bcommon's
  bounded parser.

### Added

- The race state `spent`: the hosting output was spent by a transaction the
  race did not make. The race is over, nothing is reclaimed, and the site
  may race again. Before, the settlement or the reclaim was dropped as
  refused and the race stayed open.

### Fixed

- A settlement that mined under another id (re-encoded: the same outpoints
  spent, the same outputs made) is adopted as the race's settlement, and
  its servers are remitted. Before, the recorded id read as refused, the
  race stayed open, and its servers were paid only by their own scan.

## 0.15.0 - 2026-12-08

### Added

- A replayer for site topics. The host module's lookup service repairs a
  host that missed records of a site: an overlay engine's catch-up calls it
  for each peer, it asks the peer's `ls_bweb` what the peer holds, and it
  answers what this host lacks in the order to submit it. Each token comes
  in the BEEF of the token and its parent, after its predecessor, then the
  open terms, the advertisements and the outcomes. Everything is held to the
  topic's rules before it is answered. See [docs/spec.md](docs/spec.md),
  section 8.
- The lookup question `token`: the site's token at one outpoint, spent or
  not, read through the host's storage when the index no longer lists it. A
  replayer asks it for the predecessors a peer's `tokens` answer leaves out
  after a restart.
- `BWEB_ASSET_URL`, or `BWEB_CHAIN` with `BWEB_WOC_KEY`, names the chain
  source a replay reads a site's chain tree from, the parent of its first
  token. All are optional; without one a first token is not replayed.

## 0.14.0 - 2026-12-08

### Changed

- bcommon v0.46.1 (was v0.45.0).
- CI runs the quickstart end to end on every change, as the other
  applications' do.

- The deny list is read by bcommon's `denylist`, the one parser the storage
  provider and the zone renderer use too. A line that is not an entry was
  kept as text that could match nothing, in silence; it is now logged with
  its line number each time the file is read. An `owner:` value must be a
  compressed public key on the curve; a `key:` line, the zone renderer's
  name for the same entry, refuses what an `owner:` line does; and the kinds
  of the other readers of the file (`origin:`, `domain:`) are passed over.

## 0.13.0 - 2026-12-08

### Changed

- A header source may be a BRC-100 wallet: `wallet:URL` asks the wallet's HTTP
  interface for the headers the wallet itself follows, each held to its proof of
  work (bcommon v0.44.0, was v0.43.0).
- The module reads its header source by bcommon's `headers.ModuleSource`
  (bcommon v0.43.0, was v0.42.0): the rule is the one it had, `BWEB_HEADERS_URL`,
  else the host's `OVERLAY_CHAIN_TRACKER_URL` when that is a native source.
- The chain view, the header source, the settlement leg and the fee policy
  are read through bcommon's `chaincfg` (it was bstore's, which is now an
  alias of it; bstore v0.43.0, was v0.42.0). No setting changes.
- The quickstart runs the bstore 0.43.0 sandbox (it was 0.35.0).

## 0.12.0 - 2026-12-08

### Changed

- A refusal is bcommon's `module.Refused` (bcommon v0.42.0, was v0.41.0). overlay-engine
  answers a final one `400`, and catch-up does not ask for it again; `unmined` is
  "not yet", which an engine that reads deferrals answers `503` and asks for
  again. Before, every refusal was answered `500`.
- `host-config` (a bound below its floor, a previous coin out of range) is a
  fault of the host and no longer a refusal: it is still counted and logged,
  and answered `500`.
- borg v0.10.0 (was v0.9.1), bstore v0.42.0 (was v0.40.1).

## 0.11.0 - 2026-12-06

### Added

- `bweb whois URL`: what is known of a URL a node serves. From the node,
  the site, the object's content hash and its closure root; with `-engine`,
  the site's owner, bucket and token, whether its record names the URL's
  host, the races open for it and the servers advertising it; and the deny
  entries that would refuse it, narrowest first.
- `Bweb-Root`: an object's answer names its closure root, when the store
  proved one.

### Fixed

- A site's header rules could set `Bweb-Site`, and so make its pages name
  another site to whoever reported them. A rule never sets a `Bweb-` header
  now.

### Changed

- go-sdk v1.7.11 (was v1.7.9), bcommon v0.41.0, borg v0.9.1, bstore
  v0.40.1. The SDK now refuses a merkle path that lists one offset twice in
  a level when it reads a BEEF, and checks BRC-103 sessions more strictly.

## 0.10.1 - 2026-11-28

### Fixed

- An audit round stopped at the first server whose challenge the
  publisher's own store could not judge, leaving the servers after it
  unaudited. That server now gets no verdict and the round goes on. A race
  still stops there: passing over a server could pay one ranked below it.
- At a start, a node checked and published again advertisements past their
  expiry, for sites it no longer serves; the engine refused them. An
  expired advertisement is now left alone.

## 0.10.0 - 2026-11-28

### Added

- Remittances: once a race's settlement mines, `bweb race run` sends each
  paid server a BRC-29 remittance at `/.well-known/bweb/settle` on the
  address it passed at, and sends again one held or not answered at the
  next run for the race or its site (twelve times at most). A node takes one
  only when everything in it follows from the race; the payment enters the
  wallet at once and is recorded at the next pass. The scan of the spend
  stays, for a node that missed its remittance.
- A payment enters a node's wallet once, ever: `remits/taken` keeps every
  outpoint taken, by remittance or by the scan, and the chain is asked
  about one taken before; a remittance sent again after the node spent its
  payment does not put the coin back.
- `bweb_remittances_total{result}`: taken, held, refused, busy, limited.
- Audits during the term: `bweb race audit` challenges each server a
  settled race paid again, at the address it advertises then, while the
  race's term runs, and publishes each outcome; `-every` repeats it at a
  jittered interval until the term ends. A server whose latest audit
  failed, or at least half did, is skipped by the site's next race.
- A node's own terms (`host.terms`: `minimum`, `per_gib_day`,
  `largest_site_bytes`, `min_depth`), published at
  `/.well-known/bweb/terms`; with `advertise` `terms`, a site is advertised
  only while an open race of its owner meets them.
- The in-process gateway lists a bucket (bstore 0.40.0's `Gateway.List`),
  as the S3 face does.

### Fixed

- A node advertising for terms (the default) stopped renewing a site's
  advertisement once the race that paid it closed, and could let it run
  out inside the term it was paid for. It now advertises through every term
  a race paid it for.

### Changed

- `race show` gives each payee's remittance, when a settled race's term
  ends, and its audits.
- A race's outcome funding tree, once used up, is replaced at the next
  outcome (64 outputs for a settled race's audits).

## 0.9.0 - 2026-11-27

### Added

- An abuse desk on each node (`operator` block): the operator's contact at
  `/.well-known/bweb/operator`; signed reports taken at
  `/.well-known/bweb/report`, bounded per address; a report from a reporter
  the operator recognizes is applied to the deny list at once, any other
  waits for `bweb abuse act`; every decision is a line of a log signed by
  the operator's key, naming the report it answers.
- `bweb abuse`: `keygen`, `report` (sign and send), `hash`, `queue`, `act`,
  `log` (signatures checked).
- Deny list entries `owner:<key>` (every site of a publisher), `host:<name>`
  and `h:<hex>` (any entry by its hash).
- Reports are bounded: per address a minute (`reports_per_minute`, the
  address taken from `X-Forwarded-For` only for `trusted_proxies`) and in
  number waiting (`max_queue`) for reporters not recognized.
- A refusal is `451` with the operator's policy linked (RFC 7725) and is
  counted (`bweb_refused_total{by}`); every answer for a site names it
  (`Bweb-Site`).

### Fixed

- A deny list line with a comment after the entry (`sha256:<hex>  # report
  41`, as the operations guide shows) was read as a whole and refused
  nothing. Anything after `#` is now a comment.

## 0.8.1 - 2026-11-27

### Fixed

- `bweb site publish` asks each engine that took the latest token whether
  it still answers it, and sends it again to one that does not (an engine
  that lost its state, or the site topic change of 0.8.0). Before, an
  engine once marked as taking a token was never sent it again, so the
  0.8.0 note that `bweb site publish` resubmits records was not so.

### Upgrading from 0.7

- An engine that took topic asks from 0.7 nodes keeps them in its
  `OVERLAY_TOPICS_DYNAMIC_FILE` under the old 72-byte names, and refuses
  to start under the 0.8 module ("module bweb claims topic …, which this
  host does not carry", or "topic … is carried but no mounted module
  manages it" for an old name). Rewrite each `tm_bweb_` name in that file to its
  first 56 hex digits (or remove the bweb asks: nodes ask again within
  seconds) before starting it. Then run `bweb site publish` for each site.

## 0.8.0 - 2026-11-27

### Changed

- **A site's topic is `tm_bweb_` and the first 56 hex digits of its id**
  (64 bytes), not the whole id (72): the plane's object format carries a
  topic of at most 64 bytes, so until now no bweb record could cross the
  plane. Engines, nodes and publishers must all run this version; records
  published under the old topics are submitted again (`bweb site publish`;
  a node publishes its advertisements again by itself, below).
- A node checks, once a start, that its engine lists each advertisement it
  marked published, and publishes again one that the engine does not (an
  engine that lost its state, or a topic that changed), instead of waiting
  for the renewal.
- A node advertising for terms (`host.advertise` `terms`) holds each terms
  record the engine answers to its own chain view: terms whose hosting
  output a mined transaction spent (the race settled or was reclaimed) are
  not open, so it stops advertising once its race closes. Before, it went on
  advertising, and paying for renewals, as long as the engine listed the
  terms.
- The module's `terms` lookup no longer answers terms past their deadline
  by the host's headers (read at most every 10 s), the height from which
  the owner may reclaim. A settlement carries no record a host admits, so
  this is how a host stops listing a closed race. A node that was away
  for a race's whole deadline no longer learns of the race from the engine
  afterwards; races a node watches already are kept as before.

### Added

- `bweb site anchor`: a site's delegation through borg. The owner names
  delegates as writers of the site's bucket; `site anchor` asks the
  organization in `publisher.org` afresh whether each holds
  `bweb/write/<site>`, keeps every signed receipt under the publisher's
  data, and runs `bstore anchor` (0.39.0) applying only the owner's
  entries and those of allowed delegates: every other writer the token
  names is held, one added outside the list included, as is a delegate
  borg cannot decide for. bstore's exit code is bweb's. No record
  changes: the site key stays the bucket owner's.
- Sites on demand: with the gateway in this process (`store.gateway`)
  configured `read_only`, a site read from its record is served from the
  bucket its record names, added to the gateway when the record names it,
  with no configuration change and no restart. bstore 0.38.1.
  `bweb_record_polls_total` counts `no_bucket` for a site whose bucket the
  store could not take.
- `engine.submit`: where a node publishes its advertisements. Set to its
  overlay bridge's facade, each advertisement is carried on the plane to
  every engine that takes the site's topic, not only the node's own
  engine. Lookups still go to `engine.url`.

## 0.7.0 - 2026-11-27

### Added

- `bweb check`, the loopback checker a DNS renderer on the same node asks
  ([docs/check.md](docs/check.md)): `GET /v1/check` challenges exact
  addresses of a site, `GET /v1/advertised` the site's live advertised
  servers, each at its own resolved address through a pinned client.
  Verdicts are this node's own serving challenge against its own gateway,
  kept at most 60 s (`fresh=1` challenges again); the site's record and
  advertisements are read from `ls_bweb` and proven against the checker's
  own headers; it asks the engine for the site's and the bucket's topics.
  An address the checker itself cannot judge is an `unjudged` entry, not
  a failed answer; an answer takes at most 25 s. Loopback only, an
  optional bearer token, bounded challenges at once and addresses a
  request (16), and `bweb_check_*` metrics. Configured by a new
  `check` block; a checker's file needs no top-level `listen`.
- `challenge.PublicAddr`: the address rule of `NewClient(false)`, for a
  caller with a client of its own.

## 0.6.0 - 2026-11-26

### Added

- The serving challenge as a public package, `challenge`: another program
  can run the same challenge `bweb race` runs against a site's server
  (`challenge.New` from a site record, `Prepare`, then `Run` at an
  advertisement's URL, with `NewClient` or a client of its own). The race
  uses it; its reads, bounds and verdicts are unchanged.

## 0.5.2 - 2026-11-26

### Changed

- bstore v0.36.0: the gateway inside `bweb` keeps small objects it has
  already checked against their hash in memory, instead of opening and
  reading a file for each request, and takes shared locks on its read
  path. On one lab node, small reads went from 86,000 to 116,000 a second
  for the same CPU.

## 0.5.1 - 2026-11-25

### Changed

- The image is built on the current distroless static base (digest
  update). No code change.

## 0.5.0 - 2026-11-25

### Added

- `store.gateway`: the node's bstore gateway runs inside `bweb`, opened from
  the gateway's own configuration file, and a read is a call instead of an
  S3 request to a process beside it. Every check is the same code. On one
  8-core node, small reads went from 28,000 to 79,000 a second and 64 KiB
  reads from 11,300 to 18,600 (a full 10 Gb/s link). `store.gateway_s3`
  also serves that gateway's S3 face. The S3 form (`store.endpoint`) is
  unchanged.
- The hosting race, the publisher's side: `bweb race open`, `run`, `show`
  and `reclaim`. A race mints hosting terms beside a hosting output, finds
  the servers advertising the site at every engine it is given, ranks them
  by first sight, challenges each in rank order with ordinary reads held to
  the publisher's own gateway, publishes an outcome record for each
  challenge, and pays the first `K` that pass by rank in one transaction
  (`docs/spec.md` section 7, `docs/configuration.md`).
- A serving node is paid without being told: it watches the hosting output
  of each open race of the sites it advertises and takes its payment from
  the spend into its wallet.
- A challenge draws another key in place of an object the publisher's own
  gateway lists and cannot serve at the moment, and says so, where it
  stopped the race.
- `publisher.challenge_private`, for a test network whose servers are at
  private addresses.
- `siterec.TermsCommitment`, `ReadAd` and `ReadTerms`.

### Specified

- A race's commitment, `SHA-256("bweb terms v1" || terms txid || terms
  output index)`, which the tie key and each payee's derivation are bound
  to; first sight as the block of a renewal chain's first advertisement,
  read from the chain; what a passed challenge proves and does not;
  the reads of a serving challenge; the settlement's outputs. A paid host
  finds its output from the spend: the draft's remittance to each payee is
  left for later.

### Changed

- bstore v0.35.0. A gateway before 0.34.2 refuses a bucket's reads while
  the bucket's next token waits for its block; the operations guide says so.
- The quickstart runs bstore 0.35.0 with `read_memory_ms` 1000.
- The NGINX example serves HTTP/3; both front examples are checked over it.

### Fixed

- The operations guide said a gateway remembers every read's signature
  against replay. It remembers only writes; reads cost it no memory.

## 0.4.1 - 2026-11-25

### Changed

- go-sdk v1.7.8, bcommon v0.40.0, bstore v0.34.1.

## 0.4.0 - 2026-11-24

### Changed

- Advertisements due at one time share a transaction, 64 to a transaction:
  up to 64 sites are advertised, and renewed, in one block with one coin
  and one fee. Before, each took a transaction and a block of its own.
  `ads.json` keeps its form, and a transaction an earlier version left
  unmined is finished as before. Going back to 0.3.0: let a transaction of
  several advertisements mine first; 0.3.0 cannot finish one.

- bstore v0.34.0. Its gateway can remember a key's proof
  (`read_memory_ms`); the operations guide says how to set it for a web
  node and what one node then serves.

### Fixed

- The buffer an answer is copied through is taken from a pool. One made for
  every answer cost a twelfth of the server's CPU and most of its
  collector's work: on a lab node, small objects went from 16,600 to 27,700
  answers a second at 64 connections.

## 0.3.0 - 2026-11-24

### Added

- A site read from its record: a `sites` entry with no `bucket` names a site
  id, and the server takes the bucket, names, index and error documents,
  public flag and header rules from the site's latest token, asked of the
  node's own engine (`engine.url`) every `engine.refresh_ms`. A new token is
  served with no restart ([docs/configuration.md](docs/configuration.md)).
- `engine.ask_topics`: the server asks the engine on its host to carry each
  record site's topics, the site's own first and its bucket's two once the
  record names the bucket, through bcommon's `engineask`.

- The host's wallet: a `host` block (the data directory and bstore's chain
  keys) and the commands `bweb init`, `bweb address` and `bweb fund`. The
  wallet pays for the node's serving advertisements.
- Serving advertisements: with `host.url`, the node mints an advertisement
  for each record site it serves (by default only while the site has hosting
  terms open), renews it before it expires by a successor that spends it,
  and publishes it to the site's topic at the engine. Every transaction is
  on disk before it is sent, so a stopped node finishes at its next start.

- `bweb site mint`, `update`, `publish` and `show`: a site's owner mints the
  site's record and its later tokens from a `publisher` block (a wallet of
  its own, the bucket owner's identity file, the engines), and submits them
  to the engines. `bweb address` and `bweb fund` take `-publisher`.

- Metrics: `metrics_listen` serves `/metrics` in Prometheus form (answers by
  site and status, request and first-byte times, the store's read slots,
  their wait and results, record polls, advertisements, the wallet), and
  `pprof_listen` serves Go's profiles.

### Changed

- bcommon v0.39.0, bstore v0.33.0.

## 0.2.0 - 2026-11-24

### Added

- `module`: the overlay module for a Go host. `tm_bweb_<site>` for each site
  `BWEB_SITES` names admits a site's tokens (locked to the bucket owner's
  key), hosting terms beside their hosting output, serving advertisements and
  challenge outcomes, each on its own bytes; `ls_bweb` answers site, tokens,
  host, terms, ads, outcomes and ad-chain (`docs/spec.md` sections 8 and 9).
- `siterec.Admit`, the admission rules, and the transaction shapes: tags,
  derivations under `[1, "bweb origin"]`, the site id.

### Changed

- The terms record (draft): the hosting output is named by its index in the
  terms' own transaction (a record cannot name its own transaction's id), and
  key 11 is the publisher's key.
- The site record (draft): key 13 `origin`, and the site id hashes the owner's
  key with it, so a token at any seq proves on its own that its owner made the
  site; another key's chain cannot carry the site's id.

## 0.1.0 - 2026-11-24

### Added

- The `bweb` server: sites selected by `Host`, index and error documents,
  directory redirects, header rules by path, one byte range and conditional
  requests passed through, `GET` and `HEAD` only.
- A deny list (`site:`, `root:`, `sha256:`), re-read when it changes; `451`.
- The S3 store: Signature Version 4, path style, bounded reads in flight with a
  wait, one resend on a dropped idle connection, a 30 s bound on the store's
  headers.
- `/.well-known/bweb/health`.
- Documentation: quickstart, architecture, configuration, HTTP behavior,
  operations, performance, roadmap.
- Examples: a quickstart that publishes a sample site to a local bstore sandbox
  and serves it, configurations (loaded by the tests), a systemd unit, Caddy and
  NGINX fronts, a deny list.
- `siterec`, the record codec for the hosting race (site, terms,
  advertisement, outcome; `docs/spec.md`, a draft, not frozen).
- Release binaries for Linux and macOS (amd64, arm64) with `SHA256SUMS`, and a
  distroless image.
