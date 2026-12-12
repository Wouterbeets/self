package main

import (
	"bufio"
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

//go:embed PROTOCOL.md
var protocolDoc string

func protocolLayer(name string) string {
	_, rest, _ := strings.Cut(protocolDoc, "<!-- prompt:"+name+":begin -->")
	body, _, ok := strings.Cut(rest, "<!-- prompt:"+name+":end -->") // a missing begin leaves rest empty
	if !ok {
		return ""
	}
	return strings.TrimSpace(body)
}

// errRefused marks a batch in which one or more authored scripts were refused.
var errRefused = errors.New("authored script(s) refused")

// errLogChanged reports a conditional batch whose expected head moved.
var errLogChanged = errors.New("log changed")

const defaultAsk = `No specific ask. Orient from this instance, explore its views, and act only if something warrants durable action. Silence is valid.`

const lineLimit = 64 * 1024 * 1024

func cmdOrient(home string, out io.Writer) error {
	st, err := loadState(home)
	if err != nil {
		return err
	}
	var head string
	if st.BriefPrepend != nil {
		head = strings.TrimSpace(*st.BriefPrepend)
	} else {
		layers := []string{protocolLayer("core"), protocolLayer("session")}
		if len(st.Events) == 0 {
			layers = append(layers, protocolLayer("first"))
		}
		head = strings.Join(layers, "\n\n")
	}
	body := orientBrief(home, st) + briefSections(home, st)
	if head != "" {
		body = head + "\n\n" + body
	}
	_, err = io.WriteString(out, body)
	return err
}

func cmdSituate(home string, ask string, out io.Writer) error {
	if strings.TrimSpace(ask) == "" {
		ask = defaultAsk
	}
	st, err := loadState(home)
	if err != nil {
		return err
	}
	_, err = io.WriteString(out, situate(home, st, ask))
	return err
}

func cmdHear(home string, input []byte, out io.Writer, unchanged *condition) error {
	b, err := wire(string(input))
	if err != nil {
		return err
	}
	if len(b.events) == 0 && len(b.scripts) == 0 {
		if hint := wireHint(input); hint != "" {
			fmt.Fprintf(os.Stderr, "self: heard no events — %s\n", hint)
		} else if strings.TrimSpace(string(input)) != "" {
			fmt.Fprintf(os.Stderr, "self: heard no events — passed %d line(s) through and wrote nothing\n", len(b.prose))
		}
		_, err := out.Write(input)
		return err
	}
	by := callerClaim()
	for i := range b.events {
		b.events[i].Via, b.events[i].By = doorHear, by
	}
	return ingest(home, b, by, out, unchanged)
}

type authored struct {
	Type   kind   `json:"type"`
	Name   string `json:"name"`
	Script string `json:"script"`
}

// batch is what one body of wire text holds. Prose is every line that is
// neither an event nor a script: reported, never kept.
type batch struct {
	events  []Event
	scripts []authored
	prose   []string
}

func wire(body string) (batch, error) {
	var b batch
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 1024*1024), lineLimit)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		probe, ok := eventLine(strings.TrimSpace(strings.Trim(line, "`")))
		switch {
		case !ok:
			b.prose = append(b.prose, line)
		case probe.Name == evScriptAuthored:
			var a authored
			_ = json.Unmarshal(probe.Payload, &a) // a payload of the wrong shape is refused by name at install
			b.scripts = append(b.scripts, a)
		default:
			b.events = append(b.events, newEvent(probe.Name, probe.Payload))
		}
	}
	if err := sc.Err(); err != nil {
		return batch{}, fmt.Errorf("reading the wire: %w (nothing was heard — a line longer than %dMB cannot be one)", err, lineLimit/(1024*1024))
	}
	return b, nil
}

func wireHint(input []byte) string {
	var whole wireLine
	if json.Unmarshal(input, &whole) != nil {
		return ""
	}
	switch {
	case whole.Name != "" && whole.Payload == nil:
		return `that object has a "name" but no "payload" — the wire needs both keys.`
	case whole.Name == "":
		return `that object has no "name" — the wire needs a lowercase dotted name and a payload.`
	case !validEventName(whole.Name):
		return fmt.Sprintf("%q is not a lowercase dotted event name (like note.added).", whole.Name)
	case bytes.Contains(bytes.TrimSpace(input), []byte("\n")):
		return "the body is ONE pretty-printed JSON object, and the wire is one object per line. Re-emit it compact (jq -c, or json.dumps without indent)."
	}
	return ""
}

type wireLine struct {
	Name    string          `json:"name"`
	Payload json.RawMessage `json:"payload"`
}

func eventLine(line string) (wireLine, bool) {
	var w wireLine
	err := json.Unmarshal([]byte(line), &w)
	return w, err == nil && validEventName(w.Name) && w.Payload != nil
}

// condition makes a batch commit only if the log, or the part of it that
// consumes names, still ends at head.
type condition struct {
	head     string
	consumes []string
}

// ingest is the shared commit path for validated input. Entry points retain
// their parsing policy and assign provenance before handing over the batch.
// The report is written after unlocking: flock has no timeout, and a slow
// stdout consumer would otherwise block every other writer.
func ingest(home string, b batch, by string, out io.Writer, unchanged *condition) error {
	if len(b.events) == 0 && len(b.scripts) == 0 && len(b.prose) == 0 {
		return nil
	}
	key, err := ensureSecret(home)
	if err != nil {
		return err
	}
	unlock, err := lockLog(home)
	if err != nil {
		return err
	}
	var report bytes.Buffer
	err = ingestLocked(home, key, b, by, unchanged, &report)
	unlock()
	if _, werr := out.Write(report.Bytes()); werr != nil && err == nil {
		return werr
	}
	return err
}

func ingestLocked(home string, key []byte, b batch, by string, unchanged *condition, out io.Writer) error {
	if unchanged != nil {
		events, err := readEvents(home)
		if err != nil {
			return err
		}
		if have := head(consumed(events, unchanged.consumes)); have != unchanged.head {
			return fmt.Errorf("%w: expected %s, have %s; reread before retrying", errLogChanged, unchanged.head, have)
		}
	}
	if err := appendLocked(home, b.events); err != nil {
		return err
	}
	var o outcome
	changesCapabilities := func(e Event) bool {
		_, declares := declared(e)
		return declares || e.Name == evCapabilityRetired
	}
	if len(b.scripts) > 0 || slices.ContainsFunc(b.events, changesCapabilities) {
		var err error
		if o, err = settle(home, key, b, by); err != nil {
			return err
		}
	}
	o.report(out, b)
	if len(o.refused) > 0 {
		return fmt.Errorf("%d %w", len(o.refused), errRefused)
	}
	return nil
}

// declared reports which kind of capability an event declares, if it is a
// declaration at all.
func declared(e Event) (kind, bool) {
	typ, ok := strings.CutSuffix(e.Name, ".declared")
	return kind(typ), ok && (kind(typ) == kindCommand || kind(typ) == kindView)
}

// outcome is what a batch did to the capabilities, for the report.
type outcome struct {
	installed, refused, retired, pending []string
}

// settle is the kernel's half of a batch: each authored script is installed
// under a receipt or refused with a reason, and retired capabilities leave
// cap/.
func settle(home string, key []byte, b batch, by string) (outcome, error) {
	var o outcome
	events, err := readEvents(home)
	if err != nil {
		return o, err
	}
	st := replay(events, key)
	retired := retiredIn(b.events)
	warnDroppedDeclarations(st, b.events, retired)
	for _, a := range b.scripts {
		if r := (ref{kind(strings.TrimSpace(string(a.Type))), strings.TrimSpace(a.Name)}); retired[r] && st.byRef[r] == nil {
			continue
		}
		r, refusal := install(st, a, by)
		verdict := []Event{event(evScriptInstalled, r, doorKernel, "")}
		if refusal != nil {
			verdict[0] = event(evScriptRejected, rejection{Type: a.Type, Name: a.Name, Reason: refusal.Error(), Excerpt: trunc(a.Script, excerptCap)}, doorKernel, "")
		}
		if err := appendLocked(home, verdict); err != nil {
			return o, err
		}
		st.apply(verdict)
		if refusal != nil {
			o.refused = append(o.refused, fmt.Sprintf("%s/%s: %s", a.Type, a.Name, refusal))
			continue
		}
		if err := st.byRef[r.ref()].write(scriptPath(home, r.Type, r.Name)); err != nil {
			fmt.Fprintf(os.Stderr, "self: installed %s but could not write cap/: %s (a later run re-derives it)\n", r.ref().key(), err)
		}
		o.installed = append(o.installed, r.ref().key())
	}
	o.retired = applyRetirements(home, st, b.events)
	for _, c := range st.pending() {
		o.pending = append(o.pending, c.key())
	}
	return o, nil
}

func (o outcome) report(out io.Writer, b batch) {
	if n := len(b.events); n > 0 {
		fmt.Fprintf(out, "heard %d event(s): seq %d-%d\n", n, b.events[0].Seq, b.events[n-1].Seq)
	}
	for _, k := range o.installed {
		fmt.Fprintf(out, "installed %s under a signed receipt\n", k)
	}
	for _, r := range o.refused {
		fmt.Fprintf(out, "REFUSED %s\n", r)
	}
	for _, k := range o.retired {
		fmt.Fprintf(out, "retired %s\n", k)
	}
	if len(b.prose) > 0 {
		fmt.Fprintf(os.Stderr, "self: IGNORED %d line(s) — not events. First: %q\n", len(b.prose), trunc(b.prose[0], 120))
		for _, line := range b.prose {
			fmt.Fprintf(os.Stderr, "self:   ignored | %s\n", trunc(line, 200))
		}
		fmt.Fprintf(os.Stderr, "self: a line is an event only with a dotted lowercase name AND a payload key (see self help)\n")
	}
	if len(o.pending) > 0 {
		fmt.Fprintf(out, "pending: %s\n", strings.Join(o.pending, ", "))
	}
}

func retiredIn(evs []Event) map[ref]bool {
	out := map[ref]bool{}
	for _, e := range evs {
		var r ref
		if e.Name == evCapabilityRetired && json.Unmarshal(e.Payload, &r) == nil {
			out[r] = true
		}
	}
	return out
}

func warnDroppedDeclarations(st *state, evs []Event, retired map[ref]bool) {
	for _, e := range evs {
		typ, ok := declared(e)
		if !ok {
			continue
		}
		var d decl
		if json.Unmarshal(e.Payload, &d) == nil && (st.cap(typ, d.Name) != nil || retired[ref{typ, d.Name}]) {
			continue
		}
		switch {
		case typ == kindView && d.Resident != "":
			fmt.Fprintf(os.Stderr, "self: %s at seq %d declared resident %q on a view — views cannot be resident, so it was ignored\n", e.Name, e.Seq, d.Resident)
		case d.Resident != "" && !validResident(d.Resident):
			fmt.Fprintf(os.Stderr, "self: %s at seq %d has unusable resident protocol %q — it was ignored\n", e.Name, e.Seq, d.Resident)
		default:
			fmt.Fprintf(os.Stderr, "self: %s at seq %d declares no usable name — it is in the log but names no capability, so any script for it will be refused as undeclared\n", e.Name, e.Seq)
		}
	}
}

func install(st *state, a authored, by string) (receipt, error) {
	r := ref{kind(strings.TrimSpace(string(a.Type))), strings.TrimSpace(a.Name)}
	switch {
	case r.Type == "" || r.Name == "":
		return receipt{}, fmt.Errorf("script.authored needs both type and name")
	case !r.valid():
		return receipt{}, fmt.Errorf("script.authored for an unusable %s name %q (lowercase path segments; a trailing \"run\" segment is reserved)", r.Type, r.Name)
	case strings.TrimSpace(a.Script) == "":
		return receipt{}, fmt.Errorf("script.authored carries no script")
	case !strings.HasPrefix(a.Script, "#!"):
		return receipt{}, fmt.Errorf("script has no shebang: its first line must name an interpreter, like #!/bin/sh or #!/usr/bin/env python3")
	}
	c := st.byRef[r]
	if c == nil {
		return receipt{}, fmt.Errorf("%s is not declared in this log — declare it in the same body, before the script", r.key())
	}
	signed := receipt{Type: r.Type, Name: r.Name, Script: a.Script, Consumes: c.Decl.Consumes, By: by}
	signed.Sig = sign(st.Key, signed)
	return signed, nil
}

// applyRetirements unlinks from replayed state, not from the tombstone alone:
// a later declaration in the same body revives the capability.
func applyRetirements(home string, st *state, evs []Event) []string {
	var out []string
	for _, e := range evs {
		var r ref
		if e.Name != evCapabilityRetired || json.Unmarshal(e.Payload, &r) != nil || !r.valid() || st.byRef[r] != nil {
			continue
		}
		if err := os.Remove(scriptPath(home, r.Type, r.Name)); err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "self: retired %s but could not remove its script: %s (self rehydrate retries cleanup)\n", r.key(), err)
		}
		out = append(out, r.key())
	}
	return out
}

func situate(home string, st *state, ask string) string {
	head := protocolLayer("core")
	if st.BriefPrepend != nil {
		head = strings.TrimSpace(*st.BriefPrepend)
	}
	parts := make([]string, 0, 7)
	if head != "" {
		parts = append(parts, head)
	}
	parts = append(parts,
		protocolLayer("execution"),
		strings.TrimSpace(brief(home, st)+briefSections(home, st)),
		"## Intent\n\n"+protocolLayer("intent"),
		strings.TrimSpace(pendingSection(st)),
		"## The ask\n\n"+strings.TrimSpace(ask),
	)
	return strings.Join(parts, "\n\n") + "\n"
}

func pendingSection(st *state) string {
	pending := st.pending()
	if len(pending) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n## Pending — declared, awaiting a script\n\n%s\n", protocolLayer("growth"))
	for _, c := range pending {
		d, _ := json.Marshal(c.Decl)
		fmt.Fprintf(&b, "\n%s %q declared at seq %d:\n%s\n", c.Type, c.Name, c.DeclSeq, d)
		if c.Reject != nil {
			fmt.Fprintf(&b, "Your previous attempt was REFUSED: %s\nDo not repeat that mistake.\n", c.Reject.Reason)
		}
	}
	return b.String()
}
