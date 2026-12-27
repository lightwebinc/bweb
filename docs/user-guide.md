# bweb: user guide

For a person who wants to publish a website with the `bweb` command and
keep it running: make the site, put content in it, change it, check it, let
others write to it, pay servers to host it, and take it down.

A site is a static website kept in a
[bstore](https://github.com/lightwebinc/bstore) bucket. Its settings are a
record its owner signs. Any web node that holds the bucket can serve it,
free to readers, and each node proves every byte before it answers.

| For | Read |
| --- | --- |
| A site served end to end on one machine | [quickstart.md](quickstart.md) |
| Every setting of the configuration file | [configuration.md](configuration.md) |
| Running a web node | [operations.md](operations.md) |
| What a reader gets for each request | [server.md](server.md) |
| Every bound, and what is not built | [limits.md](limits.md) |
| The records and the race, exactly | [spec.md](spec.md) |

bweb is experimental and its record formats are a draft. Pin an exact
version.

## 1. The ideas

| Idea | What it means for you |
| --- | --- |
| A site is one bucket | Content goes in with S3 tooling or `bstore put`. A version exists once the bucket's owner anchors it: one mined token names every file |
| A site's key is the bucket owner's key | The identity that owns the bucket signs the site's record. Nobody else can change the site's settings |
| The site record | The bucket, the names the site answers to, the index and error documents, the public flag and header rules. You mint it once and mint a new token to change it |
| The site id | 64 hex digits, fixed by the first token and your key. Nodes, races and deny lists name the site by it |
| Nodes choose | A node serves the sites its operator names. You give operators your site id, or you attract them with a hosting race |
| A hosting race | A bounty you post for one term. The first servers that prove, by ordinary reads, that they serve the site are paid by rank |

```mermaid
flowchart LR
  B["bstore: bucket new,<br/>put, anchor"] --> M["bweb site mint"]
  M --> N["nodes take the site id"]
  N --> P["bweb site publish"]
  P --> R["bweb race open, run"]
  R --> A["bweb race audit"]
```

## 2. Install

| Form | Where |
| --- | --- |
| Binary | each release: Linux and macOS, amd64 and arm64, with `SHA256SUMS` |
| Image | `ghcr.io/lightwebinc/bweb:<version>` |
| Source | `go build -o bin/bweb ./cmd/bweb` in a checkout |

```bash
bweb version
bweb help
```

`bweb help` lists every command. `bweb site help`, `bweb race help` and
`bweb abuse help` list each group's commands and flags, and `bweb check -h`
the checker's.

You also need the `bstore` command, a bstore home that owns the site's
bucket, and a bstore gateway you can write to
([bstore's user guide](https://github.com/lightwebinc/bstore/blob/main/docs/user-guide.md)).

## 3. A publisher's home and wallet

A publisher's commands read one JSON file. Its `publisher` block names a
data directory, the bucket owner's identity, the network and the overlay
engines your records are sent to.

```json
{
  "listen": "127.0.0.1:8480",
  "store": {
    "endpoint": "http://127.0.0.1:9000",
    "access_key": "PUBLISHERKEY0001",
    "secret_file": "/home/alice/bweb/secret"
  },
  "publisher": {
    "data": "/home/alice/bweb/publisher",
    "identity_file": "/home/alice/.bstore/wallet/identity.json",
    "network": "main",
    "engines": ["https://overlay-1.example.net", "https://overlay-2.example.net"]
  }
}
```

| Part | Why it is there |
| --- | --- |
| `publisher.data` | holds the publisher's coin and the state of every site and race (`sites.json`, `races.json`). Back it up |
| `publisher.identity_file` | the identity file of the bstore home that owns the bucket. It is read, never written. Without it, the identity is one `bweb init -data DIR` made under `data` |
| `publisher.engines` | at least one. Name every engine a serving node publishes at: a race finds only the servers those engines list |
| `store` | your own bstore gateway's S3 endpoint, with a key that may list and read the bucket. `bweb race` compares what servers answer with what this gateway proves |
| `listen` | the file is checked whole by every command, so it must be present even though a publisher's commands never listen on it |

All other keys, a private chain's settings among them:
[configuration.md](configuration.md#publishing-a-site).

Fund the wallet. It is kept apart from the owner's bstore wallet.

```bash
bweb address -publisher -config bweb.json
```

```text
identity 02...
fund address 1...
wallet 0 output(s), 0 satoshis
```

Pay the fund address from any wallet, then take the payment:

```bash
bweb fund -publisher -config bweb.json -txid <txid>      # a mined payment
bweb fund -publisher -config bweb.json -beef pay.beef    # or one handed over as BEEF
```

`-beef -` reads standard input. `-refuse-unmined` refuses a BEEF payment
that has not mined; without it, such a payment waits in the wallet until it
mines. `-blocks N` mines to the fund address and works only on a regtest
chain you run.

One process uses a data directory at a time. A command started while
another runs is refused:

```text
the host's data directory is in use by another bweb process (a serving node, or another command); stop it first
```

It is used from one host at a time too: a command on another host is
refused with the host that holds the directory's lease. To move it, stop
using it there, bring the files across and run one command here with
`-take-lease` ([configuration.md](configuration.md#one-host-at-a-time)).

The identity is a secp256k1 key. Whoever holds the identity file controls
the site, and whoever holds `publisher.data` controls its coin: keep both
at mode `0700` and back both up.

## 4. Make a site

**1. Make the bucket and put the content**, with bstore. `bucket new`
prints the bucket's name and id, which the site record names.

```bash
bstore bucket new docs -writers <the gateway's identity key>
```

```text
bucket docs_kqjfmxqhtp
owner  02...
id     5f...
served docs_kqjfmxqhtp:02...:5f...
topics tm_bstore_docs_kqjfmxqhtp tm_bstoreblob_docs_kqjfmxqhtp
```

```bash
aws --endpoint-url http://127.0.0.1:9000 s3 cp --recursive ./site/ s3://docs-kqjfmxqhtp/
bstore -bucket docs_kqjfmxqhtp anchor
```

The bucket's S3 name is its bstore name with `_` replaced by `-`. The
gateway you write through must be a writer of the bucket. Until the anchor's
token is mined, the files are written but are not part of the site. The
commands are bstore's:
[its usage](https://github.com/lightwebinc/bstore/blob/main/docs/usage.md).

**2. Mint the site.**

```bash
bweb site mint -config bweb.json -bucket docs_kqjfmxqhtp -bucket-id 5f... \
     -hosts docs.example.com,www.docs.example.com -error 404.html -headers rules.json
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `-bucket`, `-bucket-id` | required | the bucket's bstore name and its id, hex |
| `-hosts` | required | the names the site answers to, comma separated, 1 to 16 |
| `-index` | `index.html` | the document a path ending in `/` serves. A file name, not a path |
| `-error` | none | the key of the document served with a `404` |
| `-public` | `true` | whether the site is served |
| `-headers` | none | a JSON file of header rules |
| `-redirects` | none | a JSON file of redirect rules |

A rules file:

```json
[
  {"prefix": "/assets/", "set": {"Cache-Control": "public, max-age=31536000, immutable"}},
  {"suffix": ".html", "set": {"Cache-Control": "no-cache"}}
]
```

The record holds each name as a hash under the site's id, not the name
itself, so the site's public topic does not list the domains it answers to
([spec.md](spec.md) section 2.1). Your own `sites.json` keeps the names.
The hash is salted with the site's id, which is public: it keeps your
names from a casual reader, but anyone who guesses a name can confirm it.
Do not count on it to keep a name secret.

A redirects file sends a second name to the first and a moved page to its
new place. The first matching rule answers; a prefix ending in `/` matches
the paths below it, and the rest of the path is added to a target ending
in `/`. A prefix or target may not hold a backslash. Status is 301, 302,
307 or 308; `name` (optional) must be one of
`-hosts`:

```json
[
  {"name": "www.docs.example.com", "prefix": "/", "target": "https://docs.example.com/", "status": 301},
  {"prefix": "/old-guide/", "target": "/guide/", "status": 308}
]
```

A rule in a record may not set `Content-Type`, `Last-Modified` or any other
header that describes the bytes; the full bounds are in
[limits.md](limits.md#a-site-and-its-record).

The command mints two transactions and waits for each to mine: an output
under your key that fixes the site's id, and the first token, which spends
it. It prints its progress, and the id is in the first line:

```text
site <id>: chain output <txid> built
site <id>: chain output <txid> mined at height <n>
site <id>: token <txid> (seq 0) built
site <id>: token <txid> (seq 0) mined at height <n>
site <id>: token <txid> taken by https://overlay-1.example.net
site <id>
```

A wait for a block lasts up to 10 minutes. A command that stops, or runs
out of time, has lost nothing: every transaction is recorded in
`sites.json` before it is sent, and `bweb site publish` finishes it.

**3. Give the id to the nodes that will serve the site.** An operator adds
`{"id": "<site id>"}` to its node's `sites`
([configuration.md](configuration.md#sites-read-from-their-records)). An
engine takes the site's token only once it carries the site's topic, which
a node asks its own engine for.

**4. Publish.**

```bash
bweb site publish -config bweb.json
```

It sends the latest token to every engine named that does not hold it, and
exits non-zero while any engine has not taken it. Run it again after a node
has joined. `-site ID` limits it to one site.

**5. Point names at the nodes** with ordinary DNS records, or bind them in
a [bdns](https://github.com/lightwebinc/bdns) zone
([operations.md](operations.md#4-names)). A name in the record is a claim:
a node serves a name two records claim for neither, until its operator
binds it.

## 5. Publish and update

| To change | Do |
| --- | --- |
| Content | put or delete objects in the bucket, then `bstore -bucket NAME anchor`. No bweb command is needed: nodes serve the new version once its token is mined |
| Settings | `bweb site update`. Nodes that read the record serve the new settings within their refresh interval, 2 seconds by default |

```bash
bweb site update -config bweb.json -site <id> -index start.html
bweb site update -config bweb.json -site <id> -hosts docs.example.com,docs.example.net
bweb site update -config bweb.json -site <id> -headers rules.json
```

A setting not given keeps its value. `-hosts`, `-headers` and
`-redirects` replace the whole list. A site keeps its bucket: `-bucket` and `-bucket-id` are refused
here, and another bucket is another site. An update mints one transaction
and waits for its block.

What you hold:

```bash
bweb site show -config bweb.json              # one line a site
bweb site show -config bweb.json -site <id>   # one site, as JSON
```

```text
<id> seq 2, held by 2 engine(s)
```

The JSON names the site's `topic`, `state`, `seq`, `settings`, its
`chain_output`, the latest `token`, an `unmined_token` when one is on its
way, and `engines_holding_it`.

## 6. Check a site

**From a reader's side.** Ask a node for a page under the site's name. Every
answer for a site carries `Bweb-Site`, and an object's `ETag` is its
SHA-256.

```bash
curl -sI -H 'Host: docs.example.com' http://192.0.2.10/
sha256sum site/index.html
```

**What a URL is.**

```bash
bweb whois https://docs.example.com/index.html
bweb whois -engine https://overlay-1.example.net https://docs.example.com/index.html
bweb whois -json https://docs.example.com/index.html
bweb whois -pin <64 hex> https://docs.example.com/index.html   # the TLS key must be pinned, no authority trusted
```

Without an engine it prints the `status`, the `site`, the object's `sha256`
and its `root`. With `-engine` it adds the site's `owner`, `bucket` and
token, whether the record names the URL's host, each open `race`, each
`server` advertising the site, and the `deny` entries that would refuse it.
The engine's answers are read as given, their proofs unchecked: ask an
engine you trust.

**Whether servers serve it, with a verdict.** `bweb check` is a small
service on a node's own loopback address. It runs the same challenge a race
runs, against the site's content as that node's gateway proves it. It needs
a `check` block, the node's engine, a header source and the gateway's S3
endpoint ([check.md](check.md)).

```bash
bweb check -config check.json
curl -s "http://127.0.0.1:9180/v1/check?site=<id>&addr=192.0.2.10&port=80"
curl -s "http://127.0.0.1:9180/v1/advertised?site=<id>"
```

The first asks about addresses you name, at most 16 a request by default.
The second challenges every server that advertises the site. Each entry
says `pass`, how many reads passed, and the reason for the first failure.
An entry marked `unjudged` means the checker itself could not judge it; the
server is not at fault. With `check.token_file` set, each request also
carries `Authorization: Bearer <token>`.

## 7. Delegate

Others may write to the site's bucket while a
[borg](https://github.com/lightwebinc/borg) organization allows them the
permission `bweb/write/<site id>`. The decision is made where you sign,
each time you anchor. No record changes, and no node takes part.

1. Name each delegate a writer of the bucket:
   `bstore -bucket NAME anchor -add-writer KEY`.
2. Grant each delegate `bweb/write/<site id>` in your borg organization
   (borg's own documentation).
3. Add to the `publisher` block: `org` (`hall`, `origin`, `hosts`: two
   or more),
   `delegates` (their keys, 66 lower-case hex digits), and `bstore_home`
   (the owner's bstore home). `bstore` names the bstore command when it is
   not on the path; it must be 0.39.0 or later.
4. Anchor with bweb, not with `bstore anchor`:

```bash
bweb site anchor -config bweb.json -site <id> -dry-run
bweb site anchor -config bweb.json -site <id>
```

```text
delegate 03a1b2c3d4e5f607: allowed bweb/write/<id> (receipt <file>)
delegate 02f6e5d4c3b2a190: held: <reason>
running bstore [-home ... -bucket docs_kqjfmxqhtp anchor -only-writer 03...]
```

| Outcome | Meaning |
| --- | --- |
| `allowed` | the delegate's entries are applied in this anchor. The signed receipt is kept under `receipts/` in `publisher.data` |
| `held` | none of the delegate's entries are applied in this run. They stay unanchored and are decided again at the next anchor |
| a writer not listed in `delegates` | held too: only the owner and the allowed delegates are applied |
| borg cannot decide | held. Delegation fails closed |

The command exits with bstore's own exit code. `-dry-run` plans and mints
nothing. To end a delegation, withdraw the permission in borg: the next
anchor holds that writer.

## 8. Hosting

Any node may serve your site for nothing. A hosting race pays for it: a
bounty for one term, split by rank among the first `K` servers that pass a
challenge made of ordinary reads.

**What nodes ask.** A node may publish its terms:

```bash
curl -s https://node1.example.net/.well-known/bweb/terms
```

```json
{"service": "bweb", "terms": 1, "advertise": "terms", "settle": "/.well-known/bweb/settle",
 "location": {"location": "LAX", "country": "US", "subdivision": "US-CA"},
 "hosting": {"minimum": 2000, "perGiBDay": 250, "largestSite": 10737418240, "minDepth": 1}}
```

| Field | Meaning for your offer |
| --- | --- |
| `minimum` | the least, in satoshis, your race's lowest paid rank must get |
| `perGiBDay` | satoshis for each GiB of the site and each day of the term. The node's price is the larger of this and `minimum` |
| `largestSite` | the largest site, in bytes, the node takes |
| `minDepth` | blocks your terms must be deep before the node advertises for them |
| `advertise` | `terms`: the node advertises a site only while an open race meets its terms. `always`: it advertises every site it serves |

The document informs you. Nothing binds a node but its own decision to
advertise. A node must already serve the site: give its operator the site
id first (section 4).

**Open a race.**

```bash
bweb race open -config bweb.json -site <id> -satoshis 30000 -k 3 -t 1 \
     -term 86400 -deadline 144 -checks 8 -first-byte 2000
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `-satoshis` | required | the bounty, paid out whole |
| `-k` | 3 | servers paid, by rank. 1 to 64 |
| `-t` | 1 | servers that must pass before any is paid. 1 to `K` |
| `-term` | 86400 | seconds a paid server is expected to stay advertised and serving |
| `-deadline` | 144 | blocks after the terms mine when you may take an unpaid bounty back |
| `-checks` | 8 | reads in a challenge |
| `-first-byte` | 2000 | the most milliseconds a read's first byte may take, measured from where you run the command |

The bounty is split by weights of `sqrt(K - rank + 1)`: with three paid,
about 42%, 34% and 24%. A node compares its price with the lowest share, so
size the bounty by that share. The command mints the terms beside a hosting
output that holds the bounty, waits for their block, and prints the race's
id. One race a site is open at a time.

**Run it.**

```bash
bweb race run -config bweb.json -site <id>
```

It asks every engine for the site's advertisements, ranks servers by the
block of each one's first advertisement, challenges them in rank order, and
publishes an outcome record for each challenge. Once `K` have passed it pays
them in one transaction and sends each its remittance.

```text
race <id>: server 03a1b2c3d4e5 at https://node1.example.net passed: 8 of 8 reads passed
race <id>: rank 1, server 03a1b2c3d4e5: <n> satoshis, output <txid>.0
race <id>: settled at height <n>
```

| Situation | What to do |
| --- | --- |
| Fewer than `K` have passed | the command says how many and exits non-zero. Run it again as servers arrive |
| You want to settle with fewer | `bweb race run -close` settles with those that passed when at least `t` have, and otherwise closes the race unpaid |
| A server failed and has since been fixed | `-retry` challenges failed servers again. Without it a failed server is not read again in this race, and one that failed in the site's last race is skipped |
| You want no outcome records | `-outcomes=false` |
| A run challenged `3K + 8` servers and stopped | run it again for the rest |
| The deadline has come | the race is not run. Reclaim the bounty |

A server whose advertised address is loopback, private, link-local or
otherwise not public fails unread, unless `publisher.challenge_private` is
set. Set it only on a test network.

**Audit during the term.**

```bash
bweb race audit -config bweb.json -site <id>
bweb race audit -config bweb.json -site <id> -every 10m
```

Each round challenges every server the race paid, at the address it
advertises then, and publishes each outcome. `-every` repeats at about that
interval, at least a minute, until the term ends or five rounds in a row
fail. A server whose latest audit failed, or at least half of whose audits
did, is skipped by the site's next race. What it was paid stays paid.

**Look, and take back.**

```bash
bweb race show -config bweb.json                  # one line a race
bweb race show -config bweb.json -race <race id>  # one race, as JSON
bweb race reclaim -config bweb.json -race <race id>
```

`race show -race` prints the race's `state` (`open`, `settled`, `closed`,
`reclaimed` or `spent`), its terms, `reclaimable_from_height`, each server and its
challenge, and after a settlement the `payees`, `term_ends` and `audits`.
`race reclaim` spends an unpaid bounty back to your wallet once the
deadline has come; before it, the command refuses.

A race reads `spent` when its bounty was spent by a transaction this
wallet's races did not make, for instance by another copy of the same
wallet. Nothing is left in it to pay or to take back; open the next race
when you are ready. A settlement that a miner re-encoded (it mines under
another id) is still your settlement: `race run` finds it, shows the id
that mined, and remits from it.

To keep a site hosted, open the next race when a term ends. Keep terms
short: a server that stops after it is paid costs you at most one term.

## 9. Take a site down

| To | Do | Effect |
| --- | --- | --- |
| Stop serving it everywhere | `bweb site update -config bweb.json -site <id> -public=false` | every node that reads the record answers `404` within its refresh interval, and stops renewing its advertisement |
| Serve it again | `bweb site update -config bweb.json -site <id> -public=true` | as above, in reverse |
| Remove a page | delete the object in the bucket and anchor, with bstore | nodes answer `404` for the key once the token is mined |
| Stop paying | let the term end and open no new race; reclaim any unpaid bounty after its deadline | nodes that advertise only for open terms stop renewing |
| Drop a name | `bweb site update -hosts` without it, and remove its DNS records | nodes stop answering the name for the site |

What this does not do:

- It does not reach a node that keeps the site's settings in its own file.
  That node's operator decides.
- It does not erase history. Every token is a mined transaction, and a node
  may keep bytes it already fetched.
- It does not close the site's chain. No command does: a site that is not
  public can be made public again by its owner.

A node's operator can refuse a site on its own node whatever the owner
does, with its deny list. Readers then get `451`.

## 10. What it costs and where payment happens

Readers pay nothing. A node pays a miner fee for each advertisement it
mints, from its own wallet, and nothing else. A publisher pays miner fees
for its own transactions, and a bounty when it wants paid hosting. Every payment is a transaction from the publisher's own wallet,
the one under `publisher.data`. Nothing is paid to an engine, and bweb has
no account or service in the middle.

The default fee policy is 100 satoshis per 1,000 bytes, at least 100
satoshis a transaction (`publisher.fee` changes it).

| Action | Transactions you pay a fee for | Besides the fee |
| --- | --- | --- |
| `bweb site mint` | two: the chain output and the first token | the chain output holds at least 1,000 satoshis, which pay for the first token; the token keeps 1 satoshi and the rest returns as change. On the defaults the wallet needs one coin of 2,001 satoshis or more |
| `bweb site update` | one | the token's satoshi moves from the last token |
| `bweb site publish`, `site show`, `whois` | none | |
| Content: put and anchor | bstore's, from the bstore wallet | [bstore's limits](https://github.com/lightwebinc/bstore/blob/main/docs/limits.md) |
| `bweb race open` | one: the terms | the bounty, locked in the hosting output, and 1 satoshi for the terms record |
| `bweb race run` | one for the outcome funding tree, one for the settlement | 1 satoshi for each outcome the tree can fund (8 to 64). Outcome records are not mined and pay no fee |
| `bweb race audit` | one each time a funding tree is used up | 64 satoshis a tree |
| `bweb race reclaim` | one | the bounty returns to the wallet |

Where the bounty goes: the settlement is one transaction that spends the
hosting output and pays each ranked server an output under a key derived
for that server. Your client then tells each server at
`/.well-known/bweb/settle` on its advertised address. A server that misses
the message still finds its payment from the spend.

The hosting output is under your own key until the settlement. Nothing on
the chain holds you to the deadline or holds a server to the term
([limits.md](limits.md#what-is-trusted-and-what-is-not)).

No fiat prices are given here: what a term costs is what the nodes you want
ask in their terms.

## 11. Troubleshooting

### A command stops or waits

| Message | Cause | Do |
| --- | --- | --- |
| `the wallet has no coin of N satoshis or more (pay ADDRESS, then bweb fund)` | no coin large enough | pay the address, then `bweb fund -publisher` |
| `the wallet's coin of N satoshis or more is change of ... not yet mined` | your coin is change of a transaction still unmined | wait for a block and run it again |
| `... is not mined yet (run the command again)` | the wait for a block ran out | run it again, or `bweb site publish`, or `bweb race run` |
| `token ... is mined and N engine(s) have not taken it` | an engine does not carry the site's topic, or did not answer | have a node ask for the site, then `bweb site publish` |
| `it admitted nothing and does not answer the token (does it carry the site's topic?)` | as above | as above |
| `no engine answered the site's advertisements` | no engine named was reachable | check `publisher.engines` |
| `site ... has a race open` | one race a site at a time | `bweb race run` finishes it |
| `the race's deadline has come` | the race is past its deadline | `bweb race reclaim` |
| `the race's deadline has not come` | a reclaim before the deadline | wait until `reclaimable_from_height` |
| `the hosting output is spent by ..., which this race did not make` | the bounty went to a transaction no race of this wallet built; the race reads `spent` | nothing to do for this race; check that no second copy of the wallet is in use, then `bweb race open` again |
| `its hosting output is spent by ..., which the chain did not serve` | the chain source named the spending transaction and did not return it; nothing is decided and the recorded transaction is kept | run the command again |
| `the chain does not say whether the hosting output is spent` | a settlement or a reclaim was refused and the chain source did not answer who spent the bounty; nothing is decided and the recorded transaction is kept | run the command again once the chain source answers. If `host.chain` names a source that never says who spent an output, set it to one that does (`woc:<network>` or `asset:URL`) and run the command again |
| `settlement ... was refused and is dropped; run the race again` | the network refused the settlement for good and the bounty is unspent; its fee coin is back in the wallet | run the race again |
| `reclaim ... was refused and is dropped` | the same, for a reclaim | run `bweb race reclaim` again |
| `listen is required` | the file has no `listen` | add one (section 3) |
| `homelock: the home ... is leased to the host ...` | the data directory is used from another host | if nothing there uses it any more, run one command with `-take-lease` (section 3) |

### A host refuses a record

An engine admits a record on the site's topic or refuses it with a fixed
label. The refusal reads `bweb: refused, <label>: <detail>`. A final
refusal is answered `400`; the one that is not final reads
`bweb: not yet, unmined: ...` and is answered `503`. The host's operator
sees the same label in its log (`tm_bweb refused`) and in
`bweb_refused_total{reason}`.

`bweb` checks a record before it sends it, so most labels mean a record
made by other software or damaged on the way.

| Label | The host found | Likely cause, and what to do |
| --- | --- | --- |
| `unmined` | a proof that does not verify against its headers | the host's headers lag behind the block. Not final: run `bweb site publish` or `bweb race run` again |
| `site` | a record for another site than the topic's | the record was sent to the wrong topic |
| `not-bweb` | no bweb record in the transaction | the transaction is not for this topic |
| `site-id` | a site id that is not the hash of the owner's key and the outpoint the first token spends | the token was not built by the site's owner |
| `token-input` | a token that does not spend its predecessor, or its chain output at seq 0 | a token out of order |
| `owner` | a key that is not a canonical compressed public key | a malformed key |
| `lock`, `signature`, `unlock` | a script or signature that is not the one the record's key makes | the record was signed by another key than it names |
| `beef` | a BEEF that is malformed or over the bound for its kind | [limits.md](limits.md#topics-and-the-host-module) |
| `shape` | a transaction with the wrong outputs, or records of more than one kind | one transaction carries one kind |
| `too-large` | a record over 16 KiB | fewer names or header rules |
| `hosts`, `host` | no names, names not distinct and ascending, or a name that is not a lower-case DNS name | fix `-hosts` |
| `list` | a list over its bound: more than 16 names, more than 32 header rules | [limits.md](limits.md#a-site-and-its-record) |
| `index`, `key` | an index document that is a path, or an error document that is not an object key | fix `-index` or `-error` |
| `rule` | a malformed header rule, or one that sets a header describing the bytes | fix the rules file |
| `bucket` | a name that is not a bstore bucket name | fix `-bucket` |
| `race` | `t` above `K` | fix `-t` and `-k` |
| `range` | a value outside its bounds | [limits.md](limits.md#a-hosting-race) |
| `hosting` | terms that do not name a hosting output of their owner in their own transaction | terms not built by `bweb race open` |
| `url`, `location` | an advertisement's address or place that is not well formed | the node's `host.url`, `host.location`, `host.country` |
| `too-many` | more than 64 advertisements in one transaction | a node's concern |
| `count` | an outcome with more reads passed than taken | a malformed outcome |
| `mineable`, `funding` | an outcome carrier that could be mined, or that does not spend a funding output of its key | a malformed outcome |
| `cbor`, `key-type`, `magic`, `missing`, `type` | a record that is not well-formed CBOR of its kind | a damaged or foreign record |

A refusal that is the host's own fault (`host-config`) is not a verdict on
your record. It is answered `500` and is the host operator's to fix.

### A reader gets an error

| Answer | Cause |
| --- | --- |
| `404` on every path | the name is in no site's hosts on that node, the site is not public, or the node does not hold a token of the site yet |
| `404` on one path | the key is not in the latest anchored version |
| An old version | the new content is not anchored, or its token is not mined yet |
| `451` | the node's operator refuses the site, its owner, the name, or the object. `bweb whois` names the entries that would match. The answer links the operator's policy when it names one, and a node with an abuse desk names its contact at `/.well-known/bweb/operator` |
| `503` | the node's store could not prove or fetch the object now. It carries `Retry-After` |
| `405`, `414` | a method other than `GET` or `HEAD`; a path over 1,100 bytes |

More for a node's operator: [operations.md](operations.md#troubleshooting).
