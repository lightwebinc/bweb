package web

import (
	"strings"
	"testing"
)

// An organization is named by its hall and origin (36 bytes, 72 hex
// digits), read from two or more independent http hosts; the hall keeps
// borg's grammar; the v1 organization key is not accepted.
func TestOrgConfig(t *testing.T) {
	origin := strings.Repeat("ab", 36)
	const hall = "example_hall_vkqzmtrwxp"
	hosts := []string{"https://a.example", "https://b.example"}
	for name, tc := range map[string]struct {
		o  OrgConfig
		ok bool
	}{
		"origin":           {OrgConfig{Hall: hall, Origin: origin, Hosts: hosts}, true},
		"v1 key":           {OrgConfig{Hall: hall, Origin: "02" + strings.Repeat("11", 32), Hosts: hosts}, false},
		"short origin":     {OrgConfig{Hall: hall, Origin: origin[:70], Hosts: hosts}, false},
		"not hex":          {OrgConfig{Hall: hall, Origin: strings.Repeat("zz", 36), Hosts: hosts}, false},
		"no hall":          {OrgConfig{Origin: origin, Hosts: hosts}, false},
		"bad hall":         {OrgConfig{Hall: "Example_hall", Origin: origin, Hosts: hosts}, false},
		"one host":         {OrgConfig{Hall: hall, Origin: origin, Hosts: hosts[:1]}, false},
		"one host, twice":  {OrgConfig{Hall: hall, Origin: origin, Hosts: []string{"https://a.example", "https://a.example/"}}, false},
		"no hosts":         {OrgConfig{Hall: hall, Origin: origin}, false},
		"not an http host": {OrgConfig{Hall: hall, Origin: origin, Hosts: []string{"ftp://a.example"}}, false},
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
