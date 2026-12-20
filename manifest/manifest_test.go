package manifest

import (
	"errors"
	"strings"
	"testing"
)

const key = "0295bf1c7842d14babf60daf2c733956c331f9dcb2c79e41f85fd1dda6a3fa4549"

const zone = `# bindings of example.com
_bweb.example.com. 300 IN TXT "v=bweb1 site=5d1c7f0a9b3e4c62a8d0f1e2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6"
_overlay.example.com. 300 IN TXT "v=overlay1 service=tm_example url=https://api.example.com"
_overlay 300 IN TXT "v=overlay1 service=ls_example url=https://other.example.net/overlay"
_trust.example.com. 300 IN TXT "v=trust1 key=` + key + ` name=Example%20Co note=Signs%20releases"
`

func TestReadWrite(t *testing.T) {
	m, err := Read(strings.NewReader(zone), "example.com")
	if err != nil {
		t.Fatal(err)
	}
	out, err := Write([]byte(`{"name":"Example","metanet":{"other":1,"overlays":{"tm_old":"https://x.example"}}}`), m)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"metanet":{"other":1,"overlays":{"ls_example":"https://other.example.net/overlay","tm_example":"https://api.example.com"},"trust":{"name":"Example Co","note":"Signs releases","publicKey":"` + key + `"}},"name":"Example"}` + "\n"
	if string(out) != want {
		t.Fatalf("got  %s\nwant %s", out, want)
	}
	if err := Check(out, m); err != nil {
		t.Fatal(err)
	}
	empty, _ := Write(nil, &Metanet{})
	if string(empty) != "{}\n" || Check(empty, &Metanet{}) != nil || Check(nil, &Metanet{}) != nil {
		t.Fatalf("empty %q", empty)
	}
}

func TestCheckRefuses(t *testing.T) {
	m, _ := Read(strings.NewReader(zone), "")
	for _, stored := range []string{
		`{}`,
		`not json`,
		`{"metanet":{"overlays":{"tm_example":"https://api.example.com"}}}`,
		`{"metanet":{"overlays":{"tm_example":"https://api.example.com","ls_example":"https://other.example.net/overlay","tm_extra":"https://e.example"},"trust":{"name":"Example Co","note":"Signs releases","publicKey":"` + key + `"}}}`,
		`{"metanet":{"overlays":{"tm_example":"https://api.example.com","ls_example":"https://other.example.net/overlay"},"trust":{"name":"Other","note":"Signs releases","publicKey":"` + key + `"}}}`,
	} {
		if err := Check([]byte(stored), m); !errors.Is(err, ErrDisagrees) {
			t.Errorf("%s: %v", stored, err)
		}
	}
}

func TestReadRefuses(t *testing.T) {
	for _, in := range []string{
		`_overlay.other.com. 300 IN TXT "v=overlay1 service=tm_a url=https://a.example"`,
		"_overlay 1 IN TXT \"v=overlay1 service=tm_a url=https://a.example\"\n_overlay 1 IN TXT \"v=overlay1 service=tm_a url=https://b.example\"",
		"_trust 1 IN TXT \"v=trust1 key=" + key + " name=Example note=hello%20there\"\n_trust 1 IN TXT \"v=trust1 key=" + key + " name=Second note=hello%20there\"",
		"_overlay 1 IN TXT \"v=overlay1 service=tm_a url=http://a.example\"",
		"v=overlay1 service=tm_a url=https://a.example",
		"v=trust1 key=" + key + " name=Example note=hello%20there",
		`_overlay 300 IN TXT "v=overlay1 service=tm_a url=https://a.example`,
	} {
		if _, err := Read(strings.NewReader(in), "example.com"); err == nil {
			t.Errorf("%q was taken", in)
		}
	}
	// Other labels, and unregistered ones, are passed over.
	if m, err := Read(strings.NewReader("v=bmail1 x=y\n"), ""); err != nil || m.Trust != nil || m.Overlays != nil {
		t.Fatal(m, err)
	}
}

// Check compares the bindings' members strictly; Write keeps a base's
// numbers as they are written.
func TestCheckStrictAndNumbers(t *testing.T) {
	m, err := Read(strings.NewReader(zone), "example.com")
	if err != nil {
		t.Fatal(err)
	}
	ov := `"overlays":{"ls_example":"https://other.example.net/overlay","tm_example":"https://api.example.com"}`
	tr := `"name":"Example Co","note":"Signs releases","publicKey":"` + key + `"`
	if err := Check([]byte(`{"metanet":{"trust":{`+tr+`},`+ov+`}}`), m); err != nil {
		t.Fatalf("same members in another order: %v", err)
	}
	for _, extra := range []string{`,"icon":""`, `,"extra":1`} {
		if err := Check([]byte(`{"metanet":{`+ov+`,"trust":{`+tr+extra+`}}}`), m); !errors.Is(err, ErrDisagrees) {
			t.Errorf("trust with %s: %v", extra, err)
		}
	}
	out, err := Write([]byte(`{"big":12345678901234567890,"f":1.50}`), &Metanet{})
	if err != nil || string(out) != `{"big":12345678901234567890,"f":1.50}`+"\n" {
		t.Fatalf("%s %v", out, err)
	}
}
