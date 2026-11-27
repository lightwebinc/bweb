// Package abuse is a web node's abuse reporting and enforcement, as an
// operator runs it on its own: signed reports arrive at the node, a report
// from a reporter the operator recognizes is applied to the deny list at
// once and any other waits for the operator, and every change to the list
// is appended to a log signed by the operator's key, naming the report it
// answers. Policy stays with each operator: nothing here binds another.
//
// A report's fields are those the long-term report record carries
// (1bsv-ops docs/apps/bweb/abuse-plan.md section 3), so the same document
// rides a report channel on the plane when one exists.
package abuse

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// Kinds are the targets a report or a deny entry names, as the deny list
// spells them: a site by its id, every site of an owner key, a host name,
// an object by its closure root or its content hash.
var Kinds = []string{"site", "owner", "host", "root", "sha256"}

// Categories a report may name.
var Categories = []string{"phishing", "malware", "csam", "copyright", "fraud", "harassment", "spam", "other"}

// MaxReport bounds a report on the wire.
const MaxReport = 16 << 10

// Report is one report of abuse. Signature is the reporter's, over
// Preimage, in DER and hex.
type Report struct {
	Version      int    `json:"version"`
	Reporter     string `json:"reporter"` // a compressed key, 66 hex digits
	Target       string `json:"target"`   // kind:value, as a deny entry
	Category     string `json:"category"`
	Evidence     string `json:"evidence,omitempty"` // a reference: a URL, a case number
	Jurisdiction string `json:"jurisdiction,omitempty"`
	Action       string `json:"action"` // "refuse"
	Created      int64  `json:"created"`
	Signature    string `json:"signature"`
}

// Preimage is what a reporter signs: its fields one a line, in order, under
// a fixed first line, so any language makes the same bytes. The evidence
// is carried by its SHA-256.
func (r *Report) Preimage() []byte {
	ev := sha256.Sum256([]byte(r.Evidence))
	return []byte(strings.Join([]string{
		"bweb abuse report v1", strconv.Itoa(r.Version), r.Reporter, r.Target, r.Category,
		hex.EncodeToString(ev[:]), r.Jurisdiction, r.Action, strconv.FormatInt(r.Created, 10),
	}, "\n"))
}

// ID is the report's name: the SHA-256 of its preimage, hex. The
// signature is left out, so the same report signed again, or its
// signature re-encoded (an ECDSA signature has two valid forms), is the
// same report.
func (r *Report) ID() string {
	h := sha256.Sum256(r.Preimage())
	return hex.EncodeToString(h[:])
}

// Sign fills Reporter and Signature with key.
func (r *Report) Sign(key *ec.PrivateKey) error {
	r.Reporter = hex.EncodeToString(key.PubKey().Compressed())
	h := sha256.Sum256(r.Preimage())
	sig, err := key.Sign(h[:])
	if err != nil {
		return err
	}
	r.Signature = hex.EncodeToString(sig.Serialize())
	return nil
}

// Check holds a report to its rules and its signature, at now.
func (r *Report) Check(now time.Time) error {
	if r.Version != 1 {
		return errors.New("version is 1")
	}
	if _, _, err := ParseEntry(r.Target); err != nil {
		return fmt.Errorf("target: %w", err)
	}
	if !contains(Categories, r.Category) {
		return fmt.Errorf("category is one of %s", strings.Join(Categories, ", "))
	}
	if r.Action != "refuse" {
		return errors.New(`action is "refuse"`)
	}
	if len(r.Evidence) > 2048 || len(r.Jurisdiction) > 64 {
		return errors.New("evidence is at most 2,048 bytes and jurisdiction 64")
	}
	if d := time.Unix(r.Created, 0).Sub(now); d > 10*time.Minute || d < -30*24*time.Hour {
		return errors.New("created is not within the last 30 days")
	}
	pk, err := ec.PublicKeyFromString(r.Reporter)
	if err != nil || len(r.Reporter) != 66 {
		return errors.New("reporter is a compressed key, 66 hex digits")
	}
	raw, err := hex.DecodeString(r.Signature)
	if err != nil {
		return errors.New("signature is hex")
	}
	sig, err := ec.ParseDERSignature(raw)
	if err != nil {
		return errors.New("signature is not DER")
	}
	h := sha256.Sum256(r.Preimage())
	if !sig.Verify(h[:], pk) {
		return errors.New("the signature does not verify under the reporter's key")
	}
	return nil
}

// ParseEntry reads kind:value, as a deny entry and a report's target spell
// it, and returns them lower case. A hashed entry is h:<64 hex>, the
// SHA-256 of another entry, so a list of the worst content can be shared
// without being a directory of it.
func ParseEntry(e string) (kind, value string, err error) {
	e = strings.ToLower(strings.TrimSpace(e))
	kind, value, ok := strings.Cut(e, ":")
	if !ok || value == "" || len(value) > 253 || strings.ContainsAny(value, " \t\r\n#") {
		return "", "", errors.New("an entry is kind:value")
	}
	switch kind {
	case "h", "sha256", "root":
		if b, err := hex.DecodeString(value); err != nil || len(b) != 32 {
			return "", "", fmt.Errorf("%s: is 64 hex digits", kind)
		}
	case "owner":
		if b, err := hex.DecodeString(value); err != nil || len(b) != 33 {
			return "", "", errors.New("owner: is a key in 66 hex digits")
		}
	case "site", "host":
	default:
		return "", "", fmt.Errorf("the kind is one of %s, or h", strings.Join(Kinds, ", "))
	}
	return kind, value, nil
}

// Hashed is the h: form of an entry.
func Hashed(kind, value string) string {
	h := sha256.Sum256([]byte(kind + ":" + strings.ToLower(value)))
	return "h:" + hex.EncodeToString(h[:])
}

func contains(a []string, s string) bool {
	for _, x := range a {
		if x == s {
			return true
		}
	}
	return false
}
