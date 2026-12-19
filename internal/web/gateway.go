package web

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/lightwebinc/bstore/gateway"
)

// GatewayStore reads from a bstore gateway running in this process: the
// gateway `bstore s3d run` runs, opened from the same configuration file,
// read by a call. Every check an S3 read makes is made; the signature, the
// HTTP exchange and a second process are not.
type GatewayStore struct {
	g *gateway.Gateway
	*limiter
}

// NewGatewayStore opens the gateway whose configuration c names. The
// identities that configuration names must exist (`bstore s3d init`), and
// no other process may run it. Their homes are leased to this host
// (c.HostID; bcommon homelock), as `bstore s3d run` leases them.
func NewGatewayStore(ctx context.Context, c StoreConfig, logf func(string, ...any)) (*GatewayStore, error) {
	g, err := gateway.Open(ctx, c.Gateway, gatewayOptions(c, logf))
	if err != nil {
		return nil, fmt.Errorf("store: gateway %s: %w", c.Gateway, err)
	}
	return &GatewayStore{g: g, limiter: newLimiter(c)}, nil
}

// gatewayOptions are the options the gateway c names is opened with: its
// identities' leases under c's host id, moved here with c.TakeLease.
func gatewayOptions(c StoreConfig, logf func(string, ...any)) gateway.Options {
	return gateway.Options{Logf: logf, LockWait: time.Minute, S3: c.GatewayS3, HostID: c.HostID, TakeLease: c.TakeLease}
}

// Buckets are the S3 names of the buckets the gateway serves.
func (s *GatewayStore) Buckets() []string { return s.g.Buckets() }

// AddBucket has the gateway serve a record's bucket (Records'
// AddBucket): a site whose record names this node, with no configuration
// change. The gateway compares the whole chain (bucket, owner, id): one it
// serves already is no change, on any gateway; another chain under the
// same S3 name is refused, so a record cannot borrow a served bucket's
// name; a new bucket needs the gateway configured read_only (bstore
// 0.38.1).
func (s *GatewayStore) AddBucket(bucket, owner, id string) error {
	_, err := s.g.AddBucket(gateway.Bucket{Bucket: bucket, Owner: owner, ID: id})
	return err
}

// List is a page of a bucket's objects in key order after a key, as the
// gateway proves them (bstore's Gateway.List): what a challenge reads keys
// from, and what a node's terms size a site by.
func (s *GatewayStore) List(ctx context.Context, bucket, after string) ([]Object, bool, error) {
	objs, more, err := s.g.List(ctx, bucket, after)
	if err != nil {
		return nil, false, err
	}
	out := make([]Object, len(objs))
	for i, o := range objs {
		out[i] = Object{Key: o.Key, ETag: o.ETag, Size: o.Size}
	}
	return out, more, nil
}

// Close stops the gateway.
func (s *GatewayStore) Close() error { return s.g.Close() }

func (s *GatewayStore) Read(ctx context.Context, bucket, key string, head bool, cond http.Header) (*Answer, error) {
	return s.limited(ctx, func() (*Answer, error) {
		ga, err := s.g.Read(ctx, bucket, key, head, cond)
		if err != nil {
			if errors.Is(err, gateway.ErrShed) {
				return nil, fmt.Errorf("%w: %w", ErrSlowDown, err)
			}
			return nil, fmt.Errorf("store: %w", err)
		}
		a := &Answer{Status: ga.Status, Header: ga.Header, Body: &gatewayBody{a: ga}}
		if ga.Root != ([32]byte{}) {
			a.Root = hex.EncodeToString(ga.Root[:])
		}
		return a, nil
	})
}

// gatewayBody is a gateway answer's body. The server writes it with
// WriteTo; Read is there for a caller that wants a reader, through a pipe.
type gatewayBody struct {
	a    *gateway.Answer
	pr   *io.PipeReader
	done chan struct{}
}

func (b *gatewayBody) WriteTo(w io.Writer) (int64, error) {
	n, err := b.a.WriteTo(w)
	if err != nil && errors.Is(err, gateway.ErrShed) {
		err = fmt.Errorf("%w: %w", ErrSlowDown, err)
	}
	return n, err
}

func (b *gatewayBody) Read(p []byte) (int, error) {
	if b.pr == nil {
		pr, pw := io.Pipe()
		b.pr, b.done = pr, make(chan struct{})
		go func() {
			defer close(b.done)
			_, err := b.WriteTo(pw)
			pw.CloseWithError(err)
		}()
	}
	return b.pr.Read(p)
}

func (b *gatewayBody) Close() error {
	if b.pr != nil {
		_ = b.pr.Close()
		<-b.done
	}
	return b.a.Close()
}
