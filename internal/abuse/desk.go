package abuse

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// Desk is an operator's handling of reports on one node: reports are kept
// under Dir/queue until decided and Dir/done after; the deny list at
// DenyFile is what the node refuses; Dir/actions.log is the signed record
// of every decision.
type Desk struct {
	Dir        string
	DenyFile   string
	Key        *ec.PrivateKey  // the operator's key: it signs each action
	Recognized map[string]bool // reporter keys whose reports apply at once
	Policy     string          // the operator's policy, named in each action
	Now        func() time.Time

	mu sync.Mutex
}

// Action is one decision, as the log keeps it.
type Action struct {
	Time      int64  `json:"time"`
	Decision  string `json:"decision"` // "refuse" or "decline"
	Entry     string `json:"entry,omitempty"`
	Report    string `json:"report"`
	Reporter  string `json:"reporter"`
	Category  string `json:"category"`
	How       string `json:"how"` // "recognized reporter" or "operator"
	Note      string `json:"note,omitempty"`
	Policy    string `json:"policy,omitempty"`
	Operator  string `json:"operator"`
	Signature string `json:"signature"`
}

// Preimage is what the operator signs for an action.
func (a *Action) Preimage() []byte {
	return []byte(strings.Join([]string{"bweb abuse action v1", strconv.FormatInt(a.Time, 10), a.Decision, a.Entry,
		a.Report, a.Reporter, a.Category, a.How, a.Note, a.Policy, a.Operator}, "\n"))
}

// Verify checks an action's signature under its operator key.
func (a *Action) Verify() bool {
	pk, err := ec.PublicKeyFromString(a.Operator)
	if err != nil {
		return false
	}
	raw, err := hex.DecodeString(a.Signature)
	if err != nil {
		return false
	}
	sig, err := ec.ParseDERSignature(raw)
	if err != nil {
		return false
	}
	h := sha256.Sum256(a.Preimage())
	return sig.Verify(h[:], pk)
}

func (d *Desk) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// Take is a report as it arrives: checked, kept, and applied at once when
// its reporter is recognized. It answers "applied", "queued" or, for one
// seen before, "known".
func (d *Desk) Take(raw []byte) (status, id string, err error) {
	if len(raw) > MaxReport {
		return "", "", fmt.Errorf("a report is at most %d bytes", MaxReport)
	}
	var r Report
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return "", "", fmt.Errorf("not a report: %w", err)
	}
	r.Target = strings.ToLower(strings.TrimSpace(r.Target))
	if err := r.Check(d.now()); err != nil {
		return "", "", err
	}
	id = r.ID()
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, dir := range []string{"queue", "done"} {
		if _, err := os.Stat(filepath.Join(d.Dir, dir, id+".json")); err == nil {
			return "known", id, nil
		}
	}
	if err := writeJSON(filepath.Join(d.Dir, "queue", id+".json"), &r); err != nil {
		return "", "", err
	}
	if !d.Recognized[r.Reporter] {
		return "queued", id, nil
	}
	if err := d.decide(&r, "refuse", "recognized reporter", ""); err != nil {
		return "", "", err
	}
	return "applied", id, nil
}

// Act is the operator's decision on a queued report: refuse its target, or
// decline it, with a note.
func (d *Desk) Act(id string, decline bool, note string) (*Action, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var r Report
	raw, err := os.ReadFile(filepath.Join(d.Dir, "queue", filepath.Base(id)+".json"))
	if err != nil {
		return nil, fmt.Errorf("report %s is not queued", id)
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	decision := "refuse"
	if decline {
		decision = "decline"
	}
	if err := d.decide(&r, decision, "operator", note); err != nil {
		return nil, err
	}
	acts, err := d.log()
	if err != nil || len(acts) == 0 {
		return nil, err
	}
	return &acts[len(acts)-1], nil
}

// decide records a decision: the deny entry first (a refusal), then the
// signed action, then the report moved out of the queue. d.mu is held.
func (d *Desk) decide(r *Report, decision, how, note string) error {
	if d.Key == nil {
		return errors.New("no operator key: decisions are signed")
	}
	a := &Action{Time: d.now().Unix(), Decision: decision, Report: r.ID(), Reporter: r.Reporter, Category: r.Category,
		How: how, Note: oneLine(note), Policy: d.Policy, Operator: hex.EncodeToString(d.Key.PubKey().Compressed())}
	if decision == "refuse" {
		a.Entry = r.Target
		line := fmt.Sprintf("%s  # report %s, %s, %s\n", r.Target, a.Report[:16], r.Category, time.Unix(a.Time, 0).UTC().Format(time.RFC3339))
		if err := appendFile(d.DenyFile, line); err != nil {
			return fmt.Errorf("deny list: %w", err)
		}
	}
	h := sha256.Sum256(a.Preimage())
	sig, err := d.Key.Sign(h[:])
	if err != nil {
		return err
	}
	a.Signature = hex.EncodeToString(sig.Serialize())
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	if err := appendFile(filepath.Join(d.Dir, "actions.log"), string(b)+"\n"); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(d.Dir, "done"), 0o700); err != nil {
		return err
	}
	return os.Rename(filepath.Join(d.Dir, "queue", a.Report+".json"), filepath.Join(d.Dir, "done", a.Report+".json"))
}

// Queue is the reports waiting for the operator, oldest first.
func (d *Desk) Queue() ([]Report, error) {
	ents, err := os.ReadDir(filepath.Join(d.Dir, "queue"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var out []Report
	for _, e := range ents {
		raw, err := os.ReadFile(filepath.Join(d.Dir, "queue", e.Name()))
		if err != nil {
			continue
		}
		var r Report
		if json.Unmarshal(raw, &r) == nil {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created < out[j].Created })
	return out, nil
}

// Log is the actions taken, in order.
func (d *Desk) Log() ([]Action, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.log()
}

func (d *Desk) log() ([]Action, error) {
	f, err := os.Open(filepath.Join(d.Dir, "actions.log"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Action
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var a Action
		if json.Unmarshal(sc.Bytes(), &a) == nil {
			out = append(out, a)
		}
	}
	return out, sc.Err()
}

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func appendFile(path, s string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(s); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 512 {
		s = s[:512]
	}
	return s
}
