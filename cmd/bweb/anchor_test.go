package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lightwebinc/borg/enforce"

	"github.com/lightwebinc/bweb/internal/web"
)

type allowOnly string

func (a allowOnly) Allow(_ context.Context, subject []byte, _ string) (enforce.Verdict, error) {
	return enforce.Verdict{Allow: hex.EncodeToString(subject) == string(a), Reason: "not-member"}, nil
}
func (allowOnly) Forget() {}

// The anchoring runs bstore with every delegate borg did not allow held,
// and an allowed one walked.
func TestAnchorWithHoldsTheDenied(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "args")
	fake := filepath.Join(dir, "bstore")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho \"$@\" >"+log+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ok, no := "02"+strings.Repeat("11", 32), "03"+strings.Repeat("22", 32)
	pc := web.PublisherConfig{Delegates: []string{ok, no}, Bstore: fake, BstoreHome: "/owner"}
	pc.Data = dir
	var out bytes.Buffer
	if err := anchorWith(context.Background(), allowOnly(ok), pc, "docs_kqjfmxqhtp", [32]byte{1}, true, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	got, _ := os.ReadFile(log)
	want := "-home /owner -bucket docs_kqjfmxqhtp anchor -only-writer " + ok + " -dry-run\n"
	if string(got) != want {
		t.Fatalf("bstore ran with %q, want %q", got, want)
	}
	if !strings.Contains(out.String(), "allowed bweb/write/01") || !strings.Contains(out.String(), "held: not-member") {
		t.Fatalf("report %s", out.String())
	}
	// Nobody allowed: every writer is held.
	pc.Delegates = []string{no}
	if err := anchorWith(context.Background(), allowOnly(ok), pc, "docs_kqjfmxqhtp", [32]byte{1}, false, &out); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(log); string(got) != "-home /owner -bucket docs_kqjfmxqhtp anchor -only-writer -\n" {
		t.Fatalf("with nobody allowed bstore ran with %q", got)
	}
}
