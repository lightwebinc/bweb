package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/lightwebinc/bweb/internal/abuse"
	"github.com/lightwebinc/bweb/internal/web"
)

const abuseUsage = `bweb abuse keygen -out FILE
                                  a new key (a reporter's or an operator's), 64 hex digits, 0600;
                                  prints its public key
bweb abuse report -key FILE -node URL -target KIND:VALUE -category C [-evidence REF] [-jurisdiction J]
                                  sign a report and send it to a node's desk; prints what the
                                  node did (applied, queued, known)
bweb abuse hash -target KIND:VALUE
                                  the hashed deny entry (h:...) of a target, to share a list
                                  without its contents
bweb abuse queue -config FILE     the reports waiting for this node's operator
bweb abuse act -config FILE -report ID [-decline] [-note TEXT]
                                  refuse the report's target (a deny entry) or decline it; either
                                  is signed into the action log
bweb abuse log -config FILE       the action log, each signature checked

Targets: site:<id>, owner:<key>, host:<name>, root:<hex>, sha256:<hex>.
Categories: ` + "phishing, malware, csam, copyright, fraud, harassment, spam, other"

// abuseCmd runs bweb abuse.
func abuseCmd(ctx context.Context, args []string, out io.Writer) error {
	if len(args) < 2 || args[1] == "help" || args[1] == "-h" {
		_, _ = fmt.Fprintln(out, abuseUsage)
		return nil
	}
	cmd := args[1]
	fs := flag.NewFlagSet("abuse "+cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	outFile := fs.String("out", "", "keygen: the key file to write")
	keyFile := fs.String("key", "", "report: the reporter's key file")
	node := fs.String("node", "", "report: the node, http(s)://host[:port]")
	target := fs.String("target", "", "report: kind:value")
	category := fs.String("category", "", "report: the category")
	evidence := fs.String("evidence", "", "report: a reference to the evidence")
	jurisdiction := fs.String("jurisdiction", "", "report: the jurisdiction, ISO 3166")
	cfgPath := fs.String("config", "", "queue, act, log: the node's configuration")
	report := fs.String("report", "", "act: the report id")
	decline := fs.Bool("decline", false, "act: decline the report")
	note := fs.String("note", "", "act: a note for the log")
	if err := fs.Parse(args[2:]); err != nil {
		return fmt.Errorf("%w\n%s", err, abuseUsage)
	}
	switch cmd {
	case "keygen":
		if *outFile == "" {
			return errors.New("keygen needs -out")
		}
		k, err := ec.NewPrivateKey()
		if err != nil {
			return err
		}
		f, err := os.OpenFile(*outFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		if _, err := f.WriteString(k.Hex() + "\n"); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "%x\n", k.PubKey().Compressed())
		return nil
	case "hash":
		kind, value, err := abuse.ParseEntry(*target)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintln(out, abuse.Hashed(kind, value))
		return nil
	case "report":
		if *keyFile == "" || *node == "" || *target == "" || *category == "" {
			return errors.New("report needs -key, -node, -target and -category")
		}
		k, err := web.LoadKey(*keyFile)
		if err != nil {
			return err
		}
		r := &abuse.Report{Version: 1, Target: strings.ToLower(*target), Category: *category, Evidence: *evidence,
			Jurisdiction: *jurisdiction, Action: "refuse", Created: time.Now().Unix()}
		if err := r.Sign(k); err != nil {
			return err
		}
		if err := r.Check(time.Now()); err != nil {
			return err
		}
		body, _ := json.Marshal(r)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(*node, "/")+web.ReportPath, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = res.Body.Close() }()
		ans, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		if res.StatusCode != http.StatusOK {
			return fmt.Errorf("the node answered %d: %s", res.StatusCode, strings.TrimSpace(string(ans)))
		}
		_, _ = fmt.Fprintf(out, "%s", ans)
		return nil
	case "queue", "act", "log":
	default:
		return fmt.Errorf("unknown command abuse %s\n%s", cmd, abuseUsage)
	}
	if *cfgPath == "" {
		return fmt.Errorf("abuse %s needs -config", cmd)
	}
	cfg, err := web.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	if cfg.Operator == nil {
		return errors.New("the configuration has no operator block")
	}
	op, err := web.NewOperator(cfg.Operator, cfg.DenyFile)
	if err != nil {
		return err
	}
	switch cmd {
	case "queue":
		q, err := op.Desk.Queue()
		if err != nil {
			return err
		}
		for _, r := range q {
			_, _ = fmt.Fprintf(out, "%s  %s  %-10s %s  reporter %s  evidence %q\n", r.ID(), time.Unix(r.Created, 0).UTC().Format(time.RFC3339),
				r.Category, r.Target, r.Reporter[:16], r.Evidence)
		}
		_, _ = fmt.Fprintf(out, "%d queued\n", len(q))
	case "act":
		if *report == "" {
			return errors.New("act needs -report")
		}
		a, err := op.Desk.Act(*report, *decline, *note)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "%s %s (report %s), signed by %s\n", a.Decision, a.Entry, a.Report[:16], a.Operator[:16])
	case "log":
		acts, err := op.Desk.Log()
		if err != nil {
			return err
		}
		bad := 0
		for _, a := range acts {
			ok := "ok"
			if !a.Verify() {
				ok, bad = "BAD SIGNATURE", bad+1
			}
			_, _ = fmt.Fprintf(out, "%s  %-7s %-40s report %s  %s  %s\n", time.Unix(a.Time, 0).UTC().Format(time.RFC3339), a.Decision, a.Entry,
				a.Report[:16], a.How, ok)
		}
		if bad > 0 {
			return fmt.Errorf("%d action(s) do not verify", bad)
		}
	}
	return nil
}
