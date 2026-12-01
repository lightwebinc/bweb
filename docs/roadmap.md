# Roadmap

bweb is built one step at a time. Reads stay free throughout the first
iteration.

```mermaid
flowchart LR
  S0["0. A site through<br/>existing S3 web proxies"]:::done --> S1["1. The bweb server"]:::done
  S1 --> S2["2. The site record<br/>on the site's own topic"]:::done
  S2 --> S3["3. The serving<br/>advertisement"]:::done
  S3 --> S4["4. The hosting race<br/>and its audits"]:::done
  S4 --> S5["5. Abuse report and<br/>action channels"]
  S1 -.-> N["Native read path<br/>(no S3 hop)"]:::done
  S2 -.-> D["Dynamic naming<br/>(bdns)"]:::done
  classDef done fill:#e3f1e6,stroke:#3a8a4f,color:#1d2433
```

| Step | What | State |
| --- | --- | --- |
| 0 | A site served from a bstore bucket by a stock S3 web proxy: the path proven with nothing new | done |
| 1 | The `bweb` server: sites by `Host`, index and error documents, header rules, the deny list | done |
| 2 | The site record: a site's settings (names, index, error document, header rules) in a record signed by the bucket owner's key, on the site's own topic (`tm_bweb_` and the first 56 hex digits of the site id), read by every node instead of its configuration file | done: records, the overlay module ([spec.md](spec.md)), the server reads a site's settings from its record, and `bweb site` mints and updates it |
| 3 | The serving advertisement: a node announces which sites it serves, at which addresses | done: a node mints, renews and publishes its advertisements ([configuration.md](configuration.md)) |
| 4 | The hosting race: a publisher's bounty for serving, paid to nodes that pass challenges made of ordinary reads | built: `bweb race` opens a race, challenges the servers that advertise, publishes outcomes, settles by rank, sends each payee its remittance, audits the paid servers during their term (a server that fails them is skipped by the site's next race) and reclaims; a paid node that missed its remittance finds its payment from the spend; a node publishes its own terms and advertises only for races that meet them ([configuration.md](configuration.md)). Hosts do not admit payments (a settlement or reclaim carries no record; whether a host holds what it spends depends on arrival order), so a host stops answering terms past their deadline, an advertisement past its expiry, and a node holds terms to its own chain before it advertises for them |
| 5 | Abuse reporting and action over multicast channels, with the on-chain trail as evidence | each node's own abuse desk is built: signed reports, recognized reporters and a signed log of its decisions ([configuration.md](configuration.md#the-abuse-desk)). Carrying reports and actions between nodes on channels: designed |

## Alongside

| Item | Why | State |
| --- | --- | --- |
| A reading gateway that starts as a reader only | it needed a provider or facade configured to start | done: bstore 0.37.0, the gateway's `read_only` |
| Keep a key's proof until the next token | the cost of a small read was the proof at the hosts | done: bstore 0.34.0, the gateway's `read_memory_ms` |
| The native read path | bstore's gateway inside `bweb`: one process, a read is a call | done: `store.gateway` (bstore 0.35.0's `gateway` package). A node answers nearly three times as many small requests |
| Sites on demand | a served site's bucket comes from its record, not the node's configuration | done: bweb 0.8.0 with `store.gateway`: the node's store takes the bucket a served site's record names, with no configuration change and no restart |
| Dynamic naming (bdns) | names bound to sites verifiably, and addresses that follow nodes | done, in its own repository: [bdns](https://github.com/lightwebinc/bdns). A zone's owner binds a name to a site, and a renderer answers the name only with servers that pass `bweb check` on its own node ([check.md](check.md)) |
| Paid reads | x402 and BSV payments for content and for serving | after the first iteration |

## Decided

| Decision | |
| --- | --- |
| A separate binary and repository | bstore's contract and gateway stay unchanged; web hosting has its own records and tooling |
| Each site's records on its own topic, `tm_bweb_<first 56 hex digits of the site id>` (64 bytes, the plane's topic bound) | not bstore's, and no topic for all sites: a node receives only the sites it asked for |
| A site's key is the bucket owner's key | the cloud pattern: one author for a site's content and settings. Delegation goes through a borg organization, checked where the owner signs (`bweb site anchor`): no record changes |
| Reads free, private content behind the publisher's own paywall | the first iteration serves public sites only |
