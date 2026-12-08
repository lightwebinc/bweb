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
// marks nothing spent (bcommon module.Refused). A host answers a final one
// as a refusal of the object (400) and catch-up does not ask again; one
// that is not yet (NotYet) is answered as "send it again" (503).
type Refused = bmodule.Refused

// notYet are the reasons that are not final, whatever the bytes say:
// a token refused while the host's headers lag must
// not stay refused.
var notYet = map[string]bool{"unmined": true}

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

// NewTopicManager makes the manager of one site's topic, siterec.Topic(site).
func NewTopicManager(site [32]byte, host bmodule.Host, headers chaintracker.ChainTracker, maxBEEF int) (*TopicManager, error) {
	topic := siterec.Topic(site)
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
		if reason == "host-config" {
			// A fault of this host (a bound below its floor, a previous
			// coin out of range), not a verdict on the object.
			return overlay.AdmittanceInstructions{}, err
		}
		return overlay.AdmittanceInstructions{}, &Refused{App: "bweb", Reason: reason, Detail: detail, NotYet: notYet[reason]}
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
