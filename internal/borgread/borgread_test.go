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

// A reader needs the view's header source and chain sources, and two or
// more independent hosts: one host, or one host named twice, is refused.
func TestNew(t *testing.T) {
	v := &chaincfg.View{Headers: &headers.Client{}, Chain: &nodeapi.Sources{}}
	if _, err := New(nil, "h", []string{"https://a.example", "https://b.example"}, time.Second); !errors.Is(err, ErrNoView) {
		t.Fatalf("no view: %v", err)
	}
	if _, err := New(&chaincfg.View{Headers: &headers.Client{}}, "h", []string{"https://a.example", "https://b.example"}, time.Second); !errors.Is(err, ErrNoView) {
		t.Fatalf("no chain: %v", err)
	}
	for name, hosts := range map[string][]string{
		"one host":        {"https://a.example"},
		"one host, twice": {"https://a.example", "https://A.example:443/"},
	} {
		if _, err := New(v, "h", hosts, time.Second); !errors.Is(err, hostclient.ErrFewHosts) {
			t.Errorf("%s: %v", name, err)
		}
	}
	r, err := New(v, "h", []string{"https://a.example", "https://b.example"}, time.Second)
	if err != nil || len(r.Hosts) != 2 || r.Spends == nil || r.Headers == nil {
		t.Fatalf("reader %+v %v", r, err)
	}
}
