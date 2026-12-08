// Command probe sends sequences of reads to a store over one kept-alive
// connection and reports the first that is not answered in time. It is a
// test tool for the gateway's handling of consecutive requests.
package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/lightwebinc/bweb/internal/web"
)

func main() {
	endpoint, bucket, key, big := os.Args[1], os.Args[2], os.Args[3], os.Args[4]
	st, err := web.NewS3Store(web.StoreConfig{Endpoint: endpoint, Region: "us-east-1",
		AccessKey: "QUICKSTARTACCESSKEY", Secret: "quickstart-secret-not-secret"})
	if err != nil {
		panic(err)
	}
	etag := ""
	do := func(name, k string, head bool, hdr http.Header, drain bool) bool {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		t := time.Now()
		a, err := st.Read(ctx, bucket, k, head, hdr)
		if err != nil {
			fmt.Printf("  %-22s ERROR after %v: %v\n", name, time.Since(t).Round(time.Millisecond), err)
			return false
		}
		n := int64(0)
		if drain {
			n, _ = io.Copy(io.Discard, a.Body)
		}
		_ = a.Body.Close()
		if e := a.Header.Get("Etag"); e != "" && k == key {
			etag = e
		}
		fmt.Printf("  %-22s %d, %d body bytes, %v\n", name, a.Status, n, time.Since(t).Round(time.Millisecond))
		return true
	}
	steps := map[string]func() bool{
		"get":         func() bool { return do("get", key, false, nil, true) },
		"get-nodrain": func() bool { return do("get, body not read", big, false, nil, false) },
		"head":        func() bool { return do("head", key, true, nil, true) },
		"head-big":    func() bool { return do("head 1 MiB", big, true, nil, true) },
		"304":         func() bool { return do("conditional (304)", key, false, http.Header{"If-None-Match": {etag}}, true) },
		"range":       func() bool { return do("range", big, false, http.Header{"Range": {"bytes=4096-8191"}}, true) },
		"404":         func() bool { return do("missing (404)", "nope.html", false, nil, true) },
		"head-404":    func() bool { return do("head missing", "nope.html", true, nil, true) },
	}
	for _, seq := range os.Args[5:] {
		fmt.Println(seq)
		for _, s := range strings.Split(seq, ",") {
			if !steps[s]() {
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
}
