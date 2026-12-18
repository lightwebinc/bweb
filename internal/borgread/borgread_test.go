package borgread

import (
	"errors"
	"testing"
	"time"

	"github.com/lightwebinc/bcommon/chaincfg"
	"github.com/lightwebinc/bcommon/headers"
	"github.com/lightwebinc/bcommon/nodeapi"
	"github.com/lightwebinc/borg/hostclient"
)

// A reader needs the view's header source with header fields, a node's
// spend view, and two or more independent hosts: one host, or one host
// named twice, is refused.
func TestNew(t *testing.T) {
	node := &nodeapi.Asset{Base: "http://127.0.0.1:1"}
	v := &chaincfg.View{Headers: &headers.Client{Kind: headers.Chaintracks}, Chain: &nodeapi.Sources{Spends: node}}
	two := []string{"https://a.example", "https://b.example"}
	if _, err := New(nil, "h", two, time.Second); !errors.Is(err, ErrNoView) {
		t.Fatalf("no view: %v", err)
	}
	if _, err := New(&chaincfg.View{Headers: v.Headers}, "h", two, time.Second); !errors.Is(err, ErrNoView) {
		t.Fatalf("no chain: %v", err)
	}
	if _, err := New(&chaincfg.View{Headers: &headers.Client{}, Chain: v.Chain}, "h", two, time.Second); !errors.Is(err, ErrNativeHeaders) {
		t.Fatalf("native headers: %v", err)
	}
	if _, err := New(&chaincfg.View{Headers: v.Headers, Chain: &nodeapi.Sources{Spends: &nodeapi.WoC{Network: "main"}}}, "h", two, time.Second); !errors.Is(err, ErrSpendTip) {
		t.Fatalf("woc spends: %v", err)
	}
	for name, hosts := range map[string][]string{
		"one host":        {"https://a.example"},
		"one host, twice": {"https://a.example", "https://A.example:443/"},
	} {
		if _, err := New(v, "h", hosts, time.Second); !errors.Is(err, hostclient.ErrFewHosts) {
			t.Errorf("%s: %v", name, err)
		}
	}
	r, err := New(v, "h", two, time.Second)
	if err != nil || len(r.Hosts) != 2 || r.Spends == nil || r.Headers == nil {
		t.Fatalf("reader %+v %v", r, err)
	}
}

// CheckSpec: a header source with fields and a node's spend view pass; a
// native header source, and a chain whose spends are WhatsOnChain's, are
// refused with what to set.
func TestCheckSpec(t *testing.T) {
	for name, tc := range map[string]struct {
		s    chaincfg.Spec
		want error
	}{
		"chaintracks and a node":   {chaincfg.Spec{Network: "main", Headers: "arcade:http://127.0.0.1:8090", Chain: "asset:http://127.0.0.1:1"}, nil},
		"woc tx, node spends":      {chaincfg.Spec{Network: "main", Headers: "woc:main", Chain: "woc:main,spend=asset:http://127.0.0.1:1"}, nil},
		"native headers":           {chaincfg.Spec{Network: "main", Headers: "http://127.0.0.1:8090", Chain: "asset:http://127.0.0.1:1"}, ErrNativeHeaders},
		"woc spends":               {chaincfg.Spec{Network: "main", Headers: "woc:main", Chain: "woc:main"}, ErrSpendTip},
		"default chain, woc spend": {chaincfg.Spec{Network: "main"}, ErrSpendTip},
	} {
		if err := CheckSpec(tc.s); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
