package web

import (
	"strings"
	"testing"
)

// An organization is named by its hall and origin (36 bytes, 72 hex
// digits), read from http hosts; the v1 organization key is not accepted.
func TestOrgConfig(t *testing.T) {
	origin := strings.Repeat("ab", 36)
	hosts := []string{"https://a.example", "https://b.example"}
	for name, tc := range map[string]struct {
		o  OrgConfig
		ok bool
	}{
		"origin":           {OrgConfig{Hall: "h", Origin: origin, Hosts: hosts}, true},
		"v1 key":           {OrgConfig{Hall: "h", Origin: "02" + strings.Repeat("11", 32), Hosts: hosts}, false},
		"short origin":     {OrgConfig{Hall: "h", Origin: origin[:70], Hosts: hosts}, false},
		"not hex":          {OrgConfig{Hall: "h", Origin: strings.Repeat("zz", 36), Hosts: hosts}, false},
		"no hall":          {OrgConfig{Origin: origin, Hosts: hosts}, false},
		"no hosts":         {OrgConfig{Hall: "h", Origin: origin}, false},
		"not an http host": {OrgConfig{Hall: "h", Origin: origin, Hosts: []string{"ftp://a.example"}}, false},
	} {
		if err := tc.o.check(); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	o := OrgConfig{Origin: origin}
	b, err := o.OriginBytes()
	if err != nil || b[0] != 0xab || b[35] != 0xab {
		t.Fatalf("origin bytes %x %v", b, err)
	}
}
