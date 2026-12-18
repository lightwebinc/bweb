// Package delegate is the owner's side of a site's delegation through borg
// (docs/configuration.md, "Publishing a site"): a site's owner names
// delegates as writers of the site's bucket, and its own service applies a
// delegate's entries only while borg allows the delegate the site's write
// permission. The decision is made where the owner signs, never by a node
// or a reader: no record changes, and the signed receipt of each decision
// is kept beside the publisher's data as the trail from a token back to
// the delegate it applied.
package delegate

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lightwebinc/borg/borgrec"
	"github.com/lightwebinc/borg/enforce"
)

// Decider is borg's enforce.Enforcer as the owner's service uses it. Each
// Allow is a fresh read of the organization: the enforcer keeps no answers.
type Decider interface {
	Allow(ctx context.Context, subject []byte, permission string) (*enforce.Verdict, error)
}

// Permission is the borg permission a delegate needs to have its entries in
// a site's bucket applied: bweb/write/<site id in lower-case hex>.
func Permission(site [32]byte) string { return "bweb/write/" + hex.EncodeToString(site[:]) }

// Outcome is one delegate's decision.
type Outcome struct {
	Key     string // the delegate's identity key, hex
	Allow   bool
	Reason  string // why not, when not allowed
	Receipt string // the file holding the signed receipt, when one was given
}

// Check asks d afresh (each Allow is a read of the organization made for
// it: tokens are rare, so every anchoring rests on its own read) whether each delegate
// may write site, and keeps each signed receipt under dir. It fails
// closed: a delegate whose decision cannot be made is not allowed, with
// the reason. The owner is never a delegate.
func Check(ctx context.Context, d Decider, site [32]byte, delegates []string, dir string, now time.Time) ([]Outcome, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	perm := Permission(site)
	out := make([]Outcome, 0, len(delegates))
	for _, k := range delegates {
		k = strings.ToLower(strings.TrimSpace(k))
		o := Outcome{Key: k}
		key, err := hex.DecodeString(k)
		if err != nil || len(key) != 33 {
			o.Reason = "not a key in 66 hex digits"
			out = append(out, o)
			continue
		}
		v, err := d.Allow(ctx, key, perm)
		switch {
		case err != nil:
			o.Reason = "borg could not decide: " + err.Error()
		case v == nil || !v.Allow:
			if v != nil {
				o.Reason = v.Reason
			}
			if o.Reason == "" {
				o.Reason = "not allowed"
			}
		default:
			o.Allow = true
		}
		if err == nil && v != nil && len(v.Record) > 0 {
			raw, err := json.MarshalIndent(receiptFile{
				Record:    hex.EncodeToString(v.Record),
				Signature: hex.EncodeToString(v.Signature),
				Receipt:   v.Receipt,
			}, "", " ")
			if err != nil {
				return nil, err
			}
			name := filepath.Join(dir, fmt.Sprintf("%s-%s-%x.json", now.UTC().Format("20060102T150405.000000000Z"), k, site[:8]))
			f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return nil, fmt.Errorf("receipt %s: %w", name, err)
			}
			_, werr := f.Write(raw)
			if cerr := f.Close(); werr == nil {
				werr = cerr
			}
			if werr != nil {
				return nil, werr
			}
			o.Receipt = name
		}
		out = append(out, o)
	}
	return out, nil
}

// receiptFile is a kept receipt: the signed record and its signature, as
// borgrec.VerifyReceipt checks them, and the record read out for a person.
type receiptFile struct {
	Record    string          `json:"record"`
	Signature string          `json:"signature"`
	Receipt   borgrec.Receipt `json:"receipt"`
}

// Held is the keys of outcomes that are not allowed: what an anchoring run
// holds (bstore anchor -hold-writer).
func Held(out []Outcome) []string {
	var h []string
	for _, o := range out {
		if !o.Allow {
			h = append(h, o.Key)
		}
	}
	return h
}
