# Changelog

All notable changes. Versions follow [semantic versioning](https://semver.org);
until 1.0, a minor release may change the configuration.

## Unreleased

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
