// Package manifest writes a domain's /manifest.json from its bindings
// (bcommon docs/bindings.md section 3), and checks a stored manifest
// against them.
//
// BRC-68, BRC-169 and BRC-180 clients read /manifest.json at a domain's
// root: metanet.trust and metanet.overlays. A publisher writes both from
// the _trust and _overlay bindings of its zone, and stores the file as an
// ordinary object of the site bound at the name, so it is proven like any
// other object. No server makes it up at request time.
package manifest

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"

	"github.com/lightwebinc/bcommon/binding"
)

// MaxManifest is the most bytes a manifest read here may hold.
const MaxManifest = 64 << 10

// Trust is metanet.trust (BRC-68).
type Trust struct {
	Name      string `json:"name"`
	Note      string `json:"note"`
	Icon      string `json:"icon,omitempty"`
	PublicKey string `json:"publicKey"`
}

// Metanet is the part of a manifest the bindings decide.
type Metanet struct {
	Overlays map[string]string `json:"overlays,omitempty"`
	Trust    *Trust            `json:"trust,omitempty"`
}

// Read takes binding texts: one a line, either the text itself
// (v=overlay1 ...) or a TXT record as a zone file or `bdns` prints it,
// the text quoted. Blank lines and lines starting with # are passed over,
// as are bindings of other labels. With name set, a line that names its
// owner must be _overlay.<name> or _trust.<name>, or _overlay or _trust
// relative to the apex.
func Read(r io.Reader, name string) (*Metanet, error) {
	m := &Metanet{}
	sc := bufio.NewScanner(io.LimitReader(r, 1<<20))
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		owner, text := "", line
		if i := strings.IndexByte(line, '"'); i >= 0 {
			j := strings.LastIndexByte(line, '"')
			if j <= i {
				return nil, fmt.Errorf("line %d: an unclosed quote", n)
			}
			if f := strings.Fields(line[:i]); len(f) > 0 {
				owner = f[0]
			}
			text = line[i+1 : j]
		}
		b, err := binding.Parse(text)
		if err != nil {
			if errors.Is(err, binding.ErrLabel) {
				continue
			}
			return nil, fmt.Errorf("line %d: %w", n, err)
		}
		if b.Label != "overlay" && b.Label != "trust" {
			continue
		}
		if owner != "" && name != "" {
			want := binding.Owner(b.Label, strings.TrimSuffix(name, "."))
			// Absolute, or relative at the apex as a record set names it.
			o := strings.TrimSuffix(owner, ".")
			if !strings.EqualFold(o, want) && !strings.EqualFold(o, "_"+b.Label) {
				return nil, fmt.Errorf("line %d: %s stands at %s, not %s", n, b.Label, owner, want)
			}
		}
		switch b.Label {
		case "overlay":
			if m.Overlays == nil {
				m.Overlays = map[string]string{}
			}
			s := b.Get("service")
			if _, dup := m.Overlays[s]; dup {
				return nil, fmt.Errorf("line %d: service %s bound twice", n, s)
			}
			m.Overlays[s] = b.Get("url")
		case "trust":
			if m.Trust != nil {
				return nil, fmt.Errorf("line %d: a second trust binding: a manifest has one trust anchor", n)
			}
			m.Trust = &Trust{Name: b.Get("name"), Note: b.Get("note"), Icon: b.Get("icon"), PublicKey: b.Get("key")}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return m, nil
}

// Write is the manifest: base (another manifest's JSON object, or nil)
// with its metanet.overlays and metanet.trust replaced by m's, every other
// member kept. The output is canonical: keys sorted, no space, a final
// newline, so one set of bindings over one base gives one file.
func Write(base []byte, m *Metanet) ([]byte, error) {
	doc := map[string]any{}
	if len(bytes.TrimSpace(base)) > 0 {
		if err := json.Unmarshal(base, &doc); err != nil {
			return nil, fmt.Errorf("the base manifest: %w", err)
		}
	}
	meta, _ := doc["metanet"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	}
	delete(meta, "overlays")
	delete(meta, "trust")
	if len(m.Overlays) > 0 {
		meta["overlays"] = m.Overlays
	}
	if m.Trust != nil {
		meta["trust"] = m.Trust
	}
	if len(meta) > 0 {
		doc["metanet"] = meta
	} else {
		delete(doc, "metanet")
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	if buf.Len() > MaxManifest {
		return nil, fmt.Errorf("the manifest is %d bytes, over %d", buf.Len(), MaxManifest)
	}
	return buf.Bytes(), nil
}

// ErrDisagrees is a stored manifest whose metanet.overlays or metanet.trust
// is not what the bindings say.
var ErrDisagrees = errors.New("manifest: the stored manifest disagrees with the bindings")

// Check holds a stored manifest to the bindings: its metanet.overlays and
// metanet.trust are exactly m's (absent when m has none). Other members are
// the publisher's and are not read.
func Check(stored []byte, m *Metanet) error {
	if len(stored) > MaxManifest {
		return fmt.Errorf("%w: over %d bytes", ErrDisagrees, MaxManifest)
	}
	var doc struct {
		Metanet *Metanet `json:"metanet"`
	}
	if len(bytes.TrimSpace(stored)) > 0 {
		if err := json.Unmarshal(stored, &doc); err != nil {
			return fmt.Errorf("%w: not JSON: %v", ErrDisagrees, err)
		}
	}
	got := doc.Metanet
	if got == nil {
		got = &Metanet{}
	}
	if len(got.Overlays) == 0 {
		got.Overlays = nil
	}
	want := *m
	if len(want.Overlays) == 0 {
		want.Overlays = nil
	}
	if !reflect.DeepEqual(got.Overlays, want.Overlays) {
		return fmt.Errorf("%w: metanet.overlays is %v, the bindings say %v", ErrDisagrees, got.Overlays, want.Overlays)
	}
	if !reflect.DeepEqual(got.Trust, want.Trust) {
		return fmt.Errorf("%w: metanet.trust is %+v, the bindings say %+v", ErrDisagrees, got.Trust, want.Trust)
	}
	return nil
}
