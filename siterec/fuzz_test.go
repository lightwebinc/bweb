package siterec

import "testing"

// No input panics a decoder, and whatever one accepts encodes back to the
// same bytes: one record, one encoding.
func FuzzDecode(f *testing.F) {
	for _, r := range []interface{ Encode() ([]byte, error) }{site(), terms(), ad(), outcome()} {
		b, err := r.Encode()
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		if s, err := DecodeSite(b); err == nil {
			if again, err := s.Encode(); err != nil || string(again) != string(b) {
				t.Fatalf("site: accepted bytes that do not re-encode to themselves: %v", err)
			}
		}
		if x, err := DecodeTerms(b); err == nil {
			if again, err := x.Encode(); err != nil || string(again) != string(b) {
				t.Fatalf("terms: %v", err)
			}
		}
		if a, err := DecodeAdvertisement(b); err == nil {
			if again, err := a.Encode(); err != nil || string(again) != string(b) {
				t.Fatalf("advertisement: %v", err)
			}
		}
		if o, err := DecodeOutcome(b); err == nil {
			if again, err := o.Encode(); err != nil || string(again) != string(b) {
				t.Fatalf("outcome: %v", err)
			}
		}
	})
}
