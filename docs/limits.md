# Limits

What a site, a hosting race, a serving node and a host may be, what each is
bounded by, what is trusted, and what bweb does not do.

The record bounds ([spec.md](spec.md)) are the contract's, and the contract
is a draft: nothing in it is frozen, and a release may change any bound.
Everything else is policy: a default or a cap of the command line, the
server, the checker or the host module. Settings and their meanings are in
[configuration.md](configuration.md); this page lists the bounds only.

Each number below is one of three kinds, said in its row:

- **record**: a bound of a record or of what a host admits. Every reader
  and host applies it.
- **set**: a default or a range of a setting or a flag. The operator or the
  publisher chooses within it.
- **fixed**: a constant of this version, not configurable.

The last column names where the code holds the number.

## A site and its record

| Limit | Value | Kind | Where |
| --- | --- | --- | --- |
| Any record, encoded | 16 KiB (16,384 bytes) | record | `siterec.MaxRecord` |
| Site id | 32 bytes, written as 64 lower-case hex digits | record | `siterec.ParseSiteID` |
| Host names a site answers to | 1 to 16, distinct | record | `siterec.MaxHosts` |
| One host name | at most 253 bytes, two labels or more, each label 1 to 63 letters, digits and hyphens, lower case, the last label not all digits | record | `siterec.ValidHost` |
| Index document | an object key with no `/` | record | `siterec` (`index`) |
| An object key (the error document) | 1 to 1,024 bytes, one line, no leading `/`, no empty, `.` or `..` segment | record | `siterec.ValidKey` |
| Header rules of a site | at most 32 | record | `siterec.MaxRules` |
| Redirect rules of a site (version 2) | at most 32; prefix and target at most 1,024 bytes each | record | `siterec.MaxRedirects` |
| Headers one rule sets | 1 to 8 | record | `siterec.MaxRuleSets` |
| A rule's prefix, a rule's suffix | at most 1,024 bytes each; a prefix is empty or starts with `/` | record | `siterec/site.go` |
| A header value | at most 1,024 bytes, no CR, LF or NUL | record | `siterec.MaxHeader` |
| A header name in a record | letters, digits and hyphens; never `Content-Length`, `Content-Range`, `Content-Type`, `ETag`, `Accept-Ranges`, `Last-Modified`, `Transfer-Encoding`, `Connection` or `Date` | record | `siterec.Settable` |
| A header name in a node's own file | never `Content-Length`, `Content-Range`, `ETag`, `Accept-Ranges`, `Transfer-Encoding`, `Connection` or `Date` | fixed | `internal/web/config.go` (`settable`) |
| A site's bucket | one, for the life of the site. Another bucket is another site | fixed | `internal/host/site.go` |
| Integers in a record (seq, times, expiry) | at most 2^53 - 1 | record | `siterec.MaxSafe` |

The two header-name rules differ: a rule file accepted in a node's
configuration can be refused by `bweb site mint -headers` or
`bweb site update -headers`, which write a record.

## Topics and the host module

| Limit | Value | Kind | Where |
| --- | --- | --- | --- |
| A site's topic name | `tm_bweb_` and the first 56 hex digits of the site id: 64 bytes | record | `siterec.TopicIDHex` |
| Sites one host mounts (`BWEB_SITES`) | 4,096. Each site is a topic | fixed | `module.MaxSites` |
| Two sites whose ids share their first 56 hex digits | neither is mounted; the module does not start | fixed | `module.Mount` |
| A submission's BEEF (`BWEB_MAX_BEEF`) | 262,144 bytes by default. A lower value is refused; a higher one may be set | set | `siterec.DefaultMaxBEEF`, `module.ParseConfig` |
| A site token with its parent | 196,608 bytes of BEEF (192 KiB) | record | `siterec.MaxTokenBEEF` |
| A mined terms or advertisement transaction | 65,536 bytes of BEEF (64 KiB) | record | `siterec.MaxMinedBEEF` |
| An outcome carrier with its funding tree | 81,920 bytes of BEEF (80 KiB) | record | `siterec.MaxCarrierBEEF` |
| Advertisements in one transaction | 64 | record | `siterec.MaxAdsPerTx` |
| An output's value in a submission | at most 2^53 - 1 satoshis | record | `siterec.Admit` |
| Outputs one lookup answer lists | 1,000 | fixed | `module.MaxAnswer` |
| Renewals a host walks back for an advertisement's first sight | 64 | fixed | `module/ls.go` (`maxHops`) |
| A stored BEEF the lookup index reads back | 16 MiB | fixed | `module/ls.go` (`maxStored`) |
| Synchronizing a bweb topic as unspent outputs (`OVERLAY_SYNC_PEERS`) | refused at start. A site token is admitted only with its parent, so a host takes a site's records as they are published, and one that missed some is repaired by ordered replay ([spec.md](spec.md), section 8) | fixed | `module.CheckNoSync` |
| The chain source of a replay (`BWEB_ASSET_URL`, or `BWEB_CHAIN` with `BWEB_WOC_KEY`) | none by default. Without one, a site's first token is not replayed to a host that lacks it; the tokens above it are | set | `module.ParseConfig` |
| Predecessors a replay asks a peer for one by one, back from the tokens the peer lists | 4,096, and 16 MiB of BEEF, a walk | fixed | `module.MaxReplayBack`, `module.MaxReplayBackBytes` |
| Tokens, terms, advertisements or outcomes a replay takes from one peer's answer | 1,000, the most an answer lists | fixed | `module.MaxAnswer` |

A host refuses a submission with a fixed label. The labels are listed in
[user-guide.md](user-guide.md#11-troubleshooting).

## An advertisement

| Limit | Value | Kind | Where |
| --- | --- | --- | --- |
| The advertised URL | at most 512 bytes: `http://` or `https://`, a host, an optional port from 1 to 65535, nothing after it | record | `siterec.MaxURL`, `siterec.ValidServeURL` |
| Location, country, subdivision | three upper-case letters; two upper-case letters; ISO 3166-2 form (`US-CA`) or empty | record | `siterec/advert.go` |
| Certificate field | empty. The field is reserved | record | `siterec/advert.go` |
| An advertisement's lifetime (`host.term_seconds`) | 86,400 s by default, 600 s to 366 days | set | `internal/web/config.go` |
| Renewal lead (`host.renew_before_seconds`) | a quarter of the lifetime by default, 60 s to less than the lifetime | set | `internal/web/config.go` |
| Advertisements per host and site | one, renewed by a successor that spends it | record | [spec.md](spec.md) section 4 |

## A hosting race

| Limit | Value | Kind | Where |
| --- | --- | --- | --- |
| Bounty (`-satoshis`) | 1 to 2,100,000,000,000,000 satoshis, paid out whole | record | `siterec.MaxSatoshis` |
| Servers paid, `K` (`-k`) | 1 to 64, default 3 | record, set | `siterec.MaxK`, `cmd/bweb/race.go` |
| Servers that must pass, `t` (`-t`) | 1 to `K`, default 1 | record, set | `siterec/terms.go` |
| Term (`-term`) | 60 s to 366 days, default 86,400 s | record, set | `siterec.MaxTerm` |
| Deadline (`-deadline`) | 1 to 52,560 blocks after the terms mine, default 144 | record, set | `siterec.MaxDeadline` |
| Reads in a challenge (`-checks`) | 1 to 1,024, default 8 | record, set | `siterec.MaxCheckC` |
| First-byte bound (`-first-byte`) | 1 to 60,000 ms, default 2,000 | record, set | `siterec.MaxFirstByte` |
| Races open for one site | one at a time, in one publisher's data directory | fixed | `internal/host/race.go` (`Open`) |
| Servers challenged in one `bweb race run` | `3K + 8`. The next run takes up the rest | fixed | `challengesPerRun` |
| Renewals followed back for first sight | 400. A longer chain ranks by the oldest advertisement reached | fixed | `maxRenewals` |
| One server's whole challenge | each read its first-byte bound plus 10 s, 5 minutes at most. Reads not made by then fail | fixed | `challenge.budget` |
| One read of a challenge | 60 s at most | fixed | `challenge.sampleTimeout` |
| An object read whole in a challenge | up to 4 MiB. A larger one is read as one range of 1 MiB at a drawn offset | fixed | `challenge.sampleWhole`, `sampleRange` |
| Keys a challenge draws from | the first 100,000 of the site's bucket in key order | fixed | `challenge.maxKeys` |
| Outcome funding tree of a race | `2K + 2` outputs, at least 8, at most 64. A tree minted after the settlement has 64 | fixed | `internal/host/race.go` (`ensureTree`) |
| A race past its deadline | not run. `bweb race reclaim` takes the bounty back | fixed | `ErrLapsed` |
| Remittances sent to one payee | 12 tries. After that the payee finds its payment from the spend | fixed | `maxRemitTries` |
| Audits a race keeps | 512, the oldest dropped first | fixed | `maxAudits` |
| `bweb race audit -every` | at least one minute. Each wait is 0.75 to 1.25 times the interval. Five failed rounds in a row end it | fixed | `cmd/bweb/race.go` |
| A wait for one block in `bweb site` and `bweb race` | 10 minutes. Past it the transaction stays recorded and the next run goes on | fixed | `internal/host/site.go` (`p.Wait`) |

## A publisher's wallet

| Limit | Value | Kind | Where |
| --- | --- | --- | --- |
| Miner fee policy (`publisher.fee`, `host.fee`) | 100 satoshis per 1,000 bytes by default, at least 100 satoshis a transaction | set | bcommon `mint.DefaultFees` |
| A site's chain output | at least 1,000 satoshis. It pays for the first token | fixed | `chainOutputSats` |
| Room a coin must hold beyond what it pays for | twice the fee, at least 1,000 satoshis. A new site on the defaults needs one coin of 2,001 satoshis or more | fixed | `internal/host/ops.go` (`feeRoom`) |
| Small coins | never merged. A coin too small for the room is passed over and stays in the wallet | fixed | `internal/host/ops.go` |
| Processes on one data directory | one at a time, on one host. A second command is refused until the first ends; a command on another host is refused until `-take-lease` | fixed | `internal/host/host.go` (`lock`, bcommon `homelock`) |
| `publisher.data` and `host.data` | must be different directories | fixed | `internal/web/config.go` |
| Engines named (`publisher.engines`) | at least one | set | `internal/web/config.go` |

## A serving node

| Limit | Value | Kind | Where |
| --- | --- | --- | --- |
| Request path | 1,100 bytes; longer is `414` | fixed | `internal/web/server.go` (`maxPath`) |
| Methods | `GET` and `HEAD`; any other is `405` | fixed | `internal/web/server.go` |
| Request headers | 64 KiB, read within 10 s | fixed | `cmd/bweb/main.go` |
| An idle kept-alive connection | 2 minutes | fixed | `cmd/bweb/main.go` |
| A write to a reader that takes no bytes | 30 s without progress | fixed | `writeIdle` |
| The store's response headers (gateway beside `bweb`) | 30 s | fixed | `internal/web/store.go` |
| Shutdown | 20 s for reads in flight | fixed | `cmd/bweb/main.go` |
| Reads in flight to the store (`store.max_reads`) | 24 by default | set | `internal/web/config.go` |
| Wait for a read slot (`store.read_wait_ms`) | 2,000 ms by default, then `503` | set | `internal/web/config.go` |
| Record refresh (`engine.refresh_ms`) | 2,000 ms by default, at least 100 | set | `internal/web/config.go` |
| A topic ask's lifetime (`engine.ask_ttl_seconds`) | 600 s by default, 10 s to 604,800 s | set | `internal/web/config.go` |
| A node's terms: `min_depth` | 1 by default, at most 1,008 blocks | set | `web.MaxTermsDepth` |
| A site's size, for a node's terms | listed in at most 1,000 pages (an S3 listing page is read up to 4 MiB), within 2 minutes; kept 10 minutes; a failed listing is retried after 1 minute and the last size stands for 1 hour | fixed | `internal/web/store.go`, `internal/host/terms.go` |
| Races a node watches for its payment | 256 | fixed | `maxWatched` |
| A remittance (`POST /.well-known/bweb/settle`) | 256 KiB; each of its two transactions 128 KiB; past it `413` | fixed | `host.MaxRemittance`, `maxRemitBEEF` |
| Remittances checked from one address | 60 a minute, then `429` | fixed | `remitsPerMinute` |
| The gate's yes answers (`/.well-known/bweb/gate`) | 4 a name and 40 a site an hour, then `429` | fixed | `internal/web/server.go` (`gatePerName`, `gatePerSite`) |

## The checker

All of these are `check` settings ([check.md](check.md)), held in
`internal/web/checkconfig.go` and `internal/check/check.go`.

| Limit | Value | Kind |
| --- | --- | --- |
| `check.listen` | a loopback IP address and a port, nothing else | fixed |
| `check.cache_seconds` | 60 by default, 1 to 60 | set |
| `check.max_checks` | 8 by default, 1 to 256 | set |
| `check.max_addrs` | 16 by default, 1 to 256 | set |
| `check.max_servers` | 64 by default, 1 to 1,024 | set |
| `check.samples` | 3 by default, 1 to 64 | set |
| `check.first_byte_ms` | 2,000 by default, 1 to 60,000 | set |
| One answer | 25 s | fixed |
| One address's verdict | 20 s; its reads 15 s | fixed |
| Proving one lookup answer; listing the bucket | 5 s; 10 s | fixed |
| Sites held with no record yet | 64 | fixed |
| Names resolved at once | 8 | fixed |
| Pins one `/v1/check` names | 4 | fixed |
| One TLS key check | 10 s | fixed |
| Servers remembered as seen with a listed key | 16,384, each for 24 hours after its last such handshake | fixed |
| Verdicts kept | 16,384 | fixed |
| Requests from one address with no `check.token_file` | 120 a minute, at most 4,096 addresses counted; then `429` | fixed |
| Paths one `/v1/observe` names; a body it reads | 16; 64 KiB | fixed |

## The abuse desk and the deny list

| Limit | Value | Kind | Where |
| --- | --- | --- | --- |
| A report on the wire | 16 KiB | fixed | `abuse.MaxReport` |
| A report's evidence, jurisdiction | 2,048 bytes, 64 bytes | fixed | `abuse.Report.Check` |
| A report's age | created within the last 30 days, and at most 10 minutes ahead of the node's clock | fixed | `abuse.Report.Check` |
| A report's version, action | `1`, `refuse` | fixed | `abuse.Report.Check` |
| A target or deny entry's value | at most 253 bytes, no space, tab, line break or `#` | fixed | `abuse.ParseEntry` |
| `sha256:`, `root:` and `h:` values | 64 hex digits | fixed | `abuse.ParseEntry` |
| `owner:` values | 66 hex digits | fixed | `abuse.ParseEntry` |
| Reports from one address (`operator.reports_per_minute`) | 10 a minute by default, at least 1; past it `429` | set | `internal/web/operator.go` |
| Reports waiting from reporters not recognized (`operator.max_queue`) | 1,000 by default; past it `503`. A recognized reporter is never refused for it | set | `internal/abuse/desk.go` |
| An `owner:` deny entry | matches only a site read from its record. A site with a bucket in the node's file has no owner there | fixed | `internal/web/config.go` (`Site.Owner`) |

## What is trusted and what is not

| Question | Answer |
| --- | --- |
| A site's bytes | not trusted to any node. The gateway holds every byte to a hash the owner's token commits to before `bweb` serves it |
| A site's settings | the bucket owner's. A site token is admitted only when locked to and signed by the owner's key, and the site id hashes that key in |
| A name in a site record | a claim, not ownership. Two records can claim one name, and a node then serves it for neither until its own file binds it |
| A site read by a node from its engine | the node checks the token is the site's (id, lock, signature). It does not check the proof again: its own engine did, against the chain's headers |
| An engine's answer to a publisher | not evidence for a race. The publisher's client verifies each advertisement itself and reads first sight from the chain |
| An engine's answer to `bweb whois -engine` | read as answered. The proofs are not checked: ask an engine you trust |
| An advertised address | not bound to the key that advertises it. One operator with two keys on two addresses is two servers to a race, and a host that relays another's answers under its own address is not caught |
| A passed challenge | at that time, the site's proven bytes were answered from the advertised address within the first-byte bound. It proves nothing about other times or other readers |
| A race's deadline | not enforced by the chain. The hosting output is an honor escrow under the publisher's key: a publisher that reclaims early is seen to, and is not stopped |
| A race's term | not enforced. A server is paid once, when it first passes. One that stops serving afterward keeps what it was paid and loses its place in the site's next race when audits fail |
| A node's published terms | they inform. What binds a node is its own decision to advertise |
| A delegate's writes | applied only by the owner's own `bweb site anchor`, after a borg decision made for that run. A delegate borg cannot decide for is held |
| An abuse report | the reporter's claim under its key. A refusal is the operator's decision under its key, and binds no other node |
| The publisher | pseudonymous, as any Bitcoin key. Every version of a site is a mined transaction under the owner's key |

Keys are secp256k1 keys, as the BSV SDK makes them. Every public derivation
is BRC-42 under the BRC-43 protocol `[1, "bweb origin"]`
([spec.md](spec.md) section 6).

## What is not built

Each row is a to-do or a seam, with no date.

| Not built | What stands in its place |
| --- | --- |
| A frozen specification | [spec.md](spec.md) is a draft. Pin an exact version |
| Paid reads | reads are free. A site with paid content keeps it behind its own paywall, on its own origin |
| Private sites | `public: false` means not served. There is no access control |
| Server-side code, writes over HTTP | static sites, `GET` and `HEAD` only |
| TLS, compression, caching, an access log | the front server an operator already runs ([operations.md](operations.md)) |
| Abuse reports and actions carried between nodes | each node has its own desk. Carrying them on channels is planned, not built |
| An address certificate | the advertisement's certificate field is reserved and must be empty |
| Outcome records from auditors other than the publisher | only `bweb race run` and `bweb race audit` publish outcomes. `bweb check` gives verdicts to a program on its own node and publishes nothing |
| A record of a settlement or a reclaim | a host admits none. An engine stops answering terms once their deadline has passed by its headers, and a node holds terms to its own chain view before it advertises for them |
| A chain rule for the deadline or the term | see the table above |
| Paying from a race that read `spent` and whose bounty is unspent again | a spend that left the chain does not reopen the race: another race may be open for the site by then. `bweb race reclaim` takes the bounty back once the deadline has come |
| The unspent check before a settlement or a reclaim, when the chain source does not answer | skipped. The transaction is built and sent, and the network's answer decides. A refused one stays on record until the chain source says who spent the bounty |
| A refused settlement or reclaim on a chain source that never says who spent an output | stays on record, and every run answers `the chain does not say whether the hosting output is spent`. No command forgets it. Set `host.chain` to a source that answers spends (`woc:<network>` or `asset:URL`, the defaults do) and run the command again: that run decides it. In practice this is a reclaim that pays its own fee, since a settlement is not built without a spend answer for the advertisements it pays |
| Dropped transactions a race keeps | 8, settlements and reclaims together, the oldest forgotten first (`maxDropped`). One forgotten that mines after all ends the race as `spent`, and its fee coin, returned to the wallet at the drop, is spent |
| More than one open race a site | open the next after the first settles, closes or is reclaimed |
| A command that closes a site | the record defines a closed site (its latest token spent by something other than a successor); no `bweb` command does it. `bweb site update -public=false` stops nodes that read the record from serving it |
| A command that deletes a site's content from nodes | content is the bucket's: delete and anchor with bstore, and a node then no longer serves the key. What a node's store already fetched is the node's to keep or drop |
| Merging small wallet coins | fund the wallet with a coin large enough for the next transaction |
| Recovery of a coin taken in the instant before its transaction was recorded | the coin stays unspent on the chain: `bweb fund -txid` with its transaction takes it back |
| Synchronizing a site's history to a host that joins later | an overlay engine's catch-up replays the site's records from the peers it is configured with ([spec.md](spec.md), section 8); the publisher's `bweb site publish` sends the latest token to every engine named that does not hold it |
| Replaying what no lookup question answers | a first token when no chain source serves its chain tree, terms that closed, and an advertisement that was spent or expired are not replayed. A renewal replayed without the advertisement it renews takes its own block as its first sight |
| The spend of a token replayed under its successor | a token admitted after the token that spends it stays unspent in the host's index. `site` answers the unspent token of the highest seq, so it is right while the site's latest token is unspent; for a closed site such a host answers the replayed token |
| A publisher's configuration without server settings | every command that reads a configuration checks it whole: a publisher's file also needs `listen` and a `store` block |
| The checker over an in-process gateway | `bweb check` reads the gateway's S3 face only |
| First sight in the checker | it has no chain view: `/v1/advertised` orders by each advertisement's own block, not by the first of its renewals as a race does |
| Background work in the host module | none: the module admits and answers, and starts no task of its own |
