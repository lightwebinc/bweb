package module

import (
	"context"
	"fmt"
	"strings"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"

	bmodule "github.com/lightwebinc/bcommon/module"

	"github.com/lightwebinc/bweb/siterec"
)

// Refused is raised for every refusal, so the engine stores nothing and
// marks nothing spent. A refusal returned as empty instructions would be
// recorded as applied, and a later submission of the same txid never shown
// to a manager again: anyone could suppress a genuine token by submitting
// it first in a different BEEF, and a token refused while the host's
// headers lagged would stay refused.
type Refused struct {
	Reason string
	Detail string
}

func (r *Refused) Error() string { return "bweb: refused, " + r.Reason + ": " + r.Detail }

// TopicManager is tm_bweb_<site>, one site's topic. The rules are
// siterec.Admit's, on the submission's own bytes and the host's headers;
// nothing the topic holds is read.
type TopicManager struct {
	Topic string
	Site  [32]byte
	host  bmodule.Host
	h     siterec.Host
}

var (
	_ bmodule.TopicManager    = (*TopicManager)(nil)
	_ bmodule.InputIdentifier = (*TopicManager)(nil)
)

// NewTopicManager makes the manager of one site's topic.
func NewTopicManager(topic string, host bmodule.Host, headers chaintracker.ChainTracker, maxBEEF int) (*TopicManager, error) {
	site, ok := siterec.TopicSite(topic)
	if !ok {
		return nil, fmt.Errorf("bweb: %s is not tm_bweb_ and a site id in lower-case hex", topic)
	}
	if maxBEEF < siterec.DefaultMaxBEEF {
		return nil, fmt.Errorf("bweb: a BEEF bound of %d is below %d", maxBEEF, siterec.DefaultMaxBEEF)
	}
	return &TopicManager{Topic: topic, Site: site, host: host, h: siterec.Host{Site: site, Headers: headers, MaxBEEF: maxBEEF}}, nil
}

// Admit applies the rules to the submission's bytes with the held inputs.
func (t *TopicManager) Admit(ctx context.Context, raw []byte, held []int) (overlay.AdmittanceInstructions, error) {
	a, err := siterec.Admit(ctx, raw, held, t.h)
	if err != nil {
		reason := siterec.Reason(err)
		if reason == "other" {
			return overlay.AdmittanceInstructions{}, err
		}
		t.host.Metrics().Inc("bweb_refused_total", map[string]string{"reason": reason}, 1)
		detail := strings.TrimPrefix(err.Error(), "siterec: ")
		t.host.Log("tm_bweb refused", map[string]any{"topic": t.Topic, "reason": reason, "detail": detail})
		return overlay.AdmittanceInstructions{}, &Refused{Reason: reason, Detail: detail}
	}
	t.host.Metrics().Inc("bweb_admitted_total", map[string]string{"kind": string(a.Kind)}, 1)
	ai := overlay.AdmittanceInstructions{OutputsToAdmit: make([]uint32, 0, len(a.Outputs)), CoinsToRetain: make([]uint32, 0, len(a.Retain))}
	for _, o := range a.Outputs {
		ai.OutputsToAdmit = append(ai.OutputsToAdmit, uint32(o)) //nolint:gosec // bounded by the transaction's outputs
	}
	for _, r := range a.Retain {
		ai.CoinsToRetain = append(ai.CoinsToRetain, uint32(r)) //nolint:gosec // bounded by the transaction's inputs
	}
	return ai, nil
}

// IdentifyAdmissibleOutputs implements bcommon's module.TopicManager over
// the submission's bytes in ctx: the rules read the wire form (which
// transactions a BEEF carries, with which proofs), which a parsed and
// merged BEEF no longer shows.
func (t *TopicManager) IdentifyAdmissibleOutputs(ctx context.Context, _ *transaction.Beef, _ *chainhash.Hash, previousCoins []uint32) (overlay.AdmittanceInstructions, error) {
	raw, ok := bmodule.Submission(ctx)
	if !ok {
		return overlay.AdmittanceInstructions{}, ErrNoSubmission
	}
	held := make([]int, 0, len(previousCoins))
	for _, c := range previousCoins {
		held = append(held, int(c))
	}
	return t.Admit(ctx, raw, held)
}

// IdentifyNeededInputs implements module.InputIdentifier: nothing, since a
// token carries its parent, a carrier its funding tree and a mined record
// its own proof.
func (*TopicManager) IdentifyNeededInputs(context.Context, *transaction.Beef, *chainhash.Hash) ([]*transaction.Outpoint, error) {
	return nil, nil
}

// GetDocumentation implements module.TopicManager.
func (t *TopicManager) GetDocumentation() string {
	return strings.Join([]string{
		"# " + t.Topic,
		"",
		"One bweb site's records (bweb docs/spec.md): its site tokens, mined, each with its parent and",
		"locked to the bucket owner's key; hosting terms beside their hosting output, mined; serving",
		"advertisements, mined; and challenge outcomes on carriers. Each is admitted on its own bytes",
		"and the host's headers; no other record is read. Every refusal is raised.",
	}, "\n")
}

// GetMetaData implements module.TopicManager.
func (t *TopicManager) GetMetaData() *overlay.MetaData {
	return &overlay.MetaData{Name: t.Topic, Description: "Admits one bweb site's records."}
}
