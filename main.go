package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const cliUsage = `self — local-first event-sourced runtime

Usage:
  self                        reconnect with your persistent self for the current task
  self setup                  print what to offer so every session starts with self
  self make <kind> <name> <summary...> < script   declare and install a capability in one step
  self prompt [ask...]         print a prompt for an event-producing mind
  self hear [--after <head>]     ingest event JSONL or authored scripts from stdin
  self brief [name]             the state; with a name or intent/<name>, full detail
  self run <command> [args...]  execute a command capability and append its events
  self view <name> [args...]    replay a pure view; built-in log is always available
  self learn [--into <intent>] <dir|file|->  deposit and interpret an account
  self watch [opts] [prefix]   wait for events without appending
  self give <selector> <dir|->  write an event or capability account
  self rehydrate                rebuild derived capability files from the log
  self help                     print the complete protocol

Environment:
  SELF_HOME, SELF_CALLER`

func main() {
	home := homeDir()
	args := os.Args[1:]
	word := ""
	if len(args) > 0 {
		word, args = args[0], args[1:]
	}
	err := dispatch(home, word, args, os.Stdout)
	if err == nil {
		return
	}
	fmt.Fprintf(os.Stderr, "self: %s\n", err)
	var exit *exec.ExitError
	if (word == "run" || word == "view") && errors.As(err, &exit) && exit.ExitCode() > 0 {
		os.Exit(exit.ExitCode())
	}
	os.Exit(1)
}

// verb is one word of the CLI. max bounds its arguments; a verb that reads
// its own leaves it at anyArgs.
type verb struct {
	max int
	run func(home string, args []string, out io.Writer) error
}

const anyArgs = -1

var verbs = map[string]verb{
	"":      {0, func(home string, _ []string, out io.Writer) error { return cmdOrient(home, out) }},
	"setup": {0, say(func() string { return protocolLayer("setup") + "\n" })},
	"make": {anyArgs, func(home string, args []string, out io.Writer) error {
		return cmdMake(home, args, os.Stdin, out)
	}},
	"prompt": {anyArgs, func(home string, args []string, out io.Writer) error {
		return cmdSituate(home, strings.Join(args, " "), out)
	}},
	"hear":      {anyArgs, hear},
	"watch":     {anyArgs, cmdWatch},
	"brief":     {1, briefVerb},
	"run":       {anyArgs, capabilityVerb(kindCommand, "command")},
	"view":      {anyArgs, capabilityVerb(kindView, "name")},
	"learn":     {anyArgs, learn},
	"give":      {anyArgs, give},
	"rehydrate": {0, func(home string, _ []string, _ io.Writer) error { return rehydrate(home) }},
	"help":      {0, say(func() string { return protocolDoc })},
	"-h":        {0, say(usagePage)},
	"--help":    {0, say(usagePage)},
}

func dispatch(home, word string, args []string, out io.Writer) error {
	v, known := verbs[word]
	switch {
	case !known:
		fmt.Fprintf(os.Stderr, "%s\n\n", cliUsage)
		return fmt.Errorf("unknown verb %q — to make an ask, use: self prompt %q", word, strings.Join(append([]string{word}, args...), " "))
	case v.max != anyArgs && len(args) > v.max:
		return fmt.Errorf("self %s accepts at most %d argument(s); see self --help", word, v.max)
	}
	return v.run(home, args, out)
}

func say(page func() string) func(string, []string, io.Writer) error {
	return func(_ string, _ []string, out io.Writer) error {
		_, err := io.WriteString(out, page())
		return err
	}
}

func usagePage() string {
	return protocolLayer("core") + "\n\n" +
		"Run `self` with no arguments to arrive: it only reads, and prints this with everything the instance holds.\n\n" + cliUsage + "\n"
}

func hear(home string, args []string, out io.Writer) error {
	var unchanged *condition
	switch {
	case len(args) == 2 && args[0] == "--after":
		unchanged = &condition{head: args[1]}
	case len(args) != 0:
		return fmt.Errorf("usage: self hear [--after <head-id|empty>]")
	}
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		return fmt.Errorf("read stdin: %w", err)
	}
	return cmdHear(home, input, out, unchanged)
}

func briefVerb(home string, args []string, out io.Writer) error {
	st, err := loadState(home)
	if err != nil {
		return err
	}
	page := brief(home, st) + "\n`self` with no arguments says what this instance is for and what to keep in it.\n"
	if len(args) > 0 {
		if page, err = briefOne(st, args[0]); err != nil {
			return err
		}
	}
	_, err = io.WriteString(out, page)
	return err
}

func learn(home string, args []string, out io.Writer) error {
	into := ""
	if len(args) == 3 && args[0] == "--into" && validIntentName(args[1]) {
		into, args = args[1], args[2:]
	}
	if len(args) != 1 {
		return fmt.Errorf("usage: self learn [--into <intent-name>] <account-dir|file|->")
	}
	return cmdLearn(home, args[0], os.Stdin, out, into)
}

func give(home string, args []string, out io.Writer) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: self give <event-prefix | command/<name> | view/<name>> <dir|->")
	}
	return cmdGive(home, args[0], args[1], out)
}

// capabilityVerb is `self run` or `self view`: with no name it lists what
// there is, and a name that fails says what the capability is for.
func capabilityVerb(typ kind, operand string) func(string, []string, io.Writer) error {
	return func(home string, args []string, out io.Writer) error {
		st, err := loadState(home)
		if err != nil {
			return err
		}
		if len(args) == 0 {
			_, err := fmt.Fprintf(out, "usage: self %s <%s> [args...]\n\n%s", typ.verb(), operand, capabilityList(st, typ, viaCounts(st)))
			return err
		}
		fmt.Fprint(os.Stderr, unfoldMissing(st, typ, args[0]))
		said := &tally{w: os.Stderr}
		page, err := invoke(home, st, ref{typ, args[0]}, args[1:], said, out)
		if err != nil {
			fmt.Fprint(os.Stderr, unfoldFailed(st, typ, args[0], said.n == 0))
			return err
		}
		_, err = out.Write(page)
		return err
	}
}

// invoke runs one capability and returns the page to print: a view's output,
// or the events a command appended.
func invoke(home string, st *state, r ref, args []string, said, out io.Writer) ([]byte, error) {
	if r.Type == kindView {
		return runView(context.Background(), home, st, r.Name, args, said)
	}
	events, err := runCommand(home, st, invocation{name: r.Name, args: args, via: doorCLI + ":" + r.Name, by: callerClaim(), stderr: said, shown: out})
	var page []byte
	for _, e := range events {
		page = fmt.Appendf(page, "%d\t%s\t%s\n", e.Seq, e.Name, trunc(compact(e.Payload), 160))
	}
	return page, err
}

// tally counts what a script said on stderr, so a silent failure can be told
// from one that explained itself.
type tally struct {
	w io.Writer
	n int
}

func (t *tally) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	t.n += n
	return n, err
}

const listedInSession = 12

func caller() string {
	return cmp.Or(callerClaim(), "unnamed — set SELF_CALLER to sign what you make")
}

func unkeyed(st *state) string {
	if len(st.Events) > 0 && st.Key == nil {
		return "**no .secret beside this log** — no receipt can verify, so this instance has no capabilities.\n\n"
	}
	return ""
}

// listing is every capability by name, then what is pending or refused.
func listing(home string, st *state) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# self — %s\n\nlog: %d events    caller: %s\nhead: %s\n", home, len(st.Events), caller(), head(st.Events))
	if slices.ContainsFunc(st.Caps, func(c *capability) bool { return strings.HasSuffix(c.Decl.summary(), "…") }) {
		b.WriteString("lines below are clipped; `self brief <name>` prints one declaration in full\n")
	}
	b.WriteString(unkeyed(st))
	counts := viaCounts(st)
	fmt.Fprintf(&b, "\n## commands — `self run <name> [args…]`\n\n%s\n## views — `self view <name> [args…]`\n\n%s",
		capabilityList(st, kindCommand, counts), capabilityList(st, kindView, counts))
	if p := st.pending(); len(p) > 0 {
		b.WriteString("\n## pending — declared, no script yet\n\n")
		for _, c := range p {
			fmt.Fprintf(&b, "- %s (declared at seq %d)\n", c.key(), c.DeclSeq)
		}
	}
	if len(st.Reject) > 0 {
		b.WriteString("\n## refused — standing, until authored or retired\n\n")
		for _, r := range st.Reject {
			fmt.Fprintf(&b, "- %s (seq %d): %s\n", cmp.Or(strings.Trim(r.ref().key(), "/"), "(unnamed)"), r.Seq, oneLine(r.Reason))
		}
	}
	return b.String()
}

func brief(home string, st *state) string {
	return listing(home, st) + intentBrief(st) + "\n## where\n\n" +
		"`events.jsonl` the log, authoritative · `cap/` installed scripts, to read · `.secret` the signing key\n" +
		"`self view log` what happened lately\n"
}

// orientBrief is what arrival prints: the listing while it is short, and past
// that only counts, what was used lately, and what is being neglected.
func orientBrief(home string, st *state) string {
	last := lastUses(st)
	if len(st.Caps) <= listedInSession {
		nag := untouchedLine(st, last)
		if nag != "" {
			nag = "\n" + nag
		}
		return listing(home, st) + nag + intentBrief(st)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# self · %s · %d events · caller %s\n\n%s", home, len(st.Events), caller(), unkeyed(st))
	fmt.Fprintf(&b, "%d commands, %d views: `self brief` says what each is for.\n", len(st.list(kindCommand)), len(st.list(kindView)))
	if names := lately(st, last, 10); len(names) > 0 {
		fmt.Fprintf(&b, "Used lately: %s\n", strings.Join(names, " · "))
	}
	b.WriteString(untouchedLine(st, last))
	if p, r := len(st.pending()), len(st.Reject); p+r > 0 {
		fmt.Fprintf(&b, "%d declared without a script, %d refused: `self brief` lists them.\n", p, r)
	}
	b.WriteString(wantedLine(st))
	return b.String()
}

func unfoldMissing(st *state, typ kind, name string) string {
	if st.cap(typ, name) != nil || st.cap(typ.other(), name) != nil || (typ == kindView && name == "log") {
		return ""
	}
	return fmt.Sprintf("self: no %s %q in this log. What there is:\n\n%s\n", typ, name, capabilityList(st, typ, viaCounts(st)))
}

func unfoldFailed(st *state, typ kind, name string, silent bool) string {
	c := st.cap(typ, name)
	if c == nil || c.Receipt == nil {
		return ""
	}
	if silent {
		return "\n" + c.detail()
	}
	return fmt.Sprintf("\nself: `self brief %s` — what %s is for, and what its arguments mean\n", name, c.key())
}

func briefOne(st *state, selector string) (string, error) {
	if name, ok := strings.CutPrefix(selector, "intent/"); ok {
		return intentDetail(st, name)
	}
	refs := []ref{{kindCommand, selector}, {kindView, selector}}
	if typ, name, ok := strings.Cut(selector, "/"); ok && (kind(typ) == kindCommand || kind(typ) == kindView) {
		refs = []ref{{kind(typ), name}}
	}
	var pages []string
	for _, r := range refs {
		if c := st.byRef[r]; c != nil {
			pages = append(pages, c.detail()+c.fencedScript())
		}
	}
	if len(pages) == 0 {
		return "", fmt.Errorf("no capability %q in this log — `self brief` lists what there is", selector)
	}
	return strings.Join(pages, "\n"), nil
}

// detail is one declaration in full.
func (c *capability) detail() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n%s\n", c.key(), strings.TrimSpace(c.Decl.Description))
	if c.Decl.Resident != "" {
		fmt.Fprintf(&b, "\nresident: %s\n", c.Decl.Resident)
	}
	if c.Type == kindView || len(c.Decl.Consumes) > 0 {
		fmt.Fprintf(&b, "\nconsumes: %s\n", cmp.Or(strings.Join(c.Decl.Consumes, ", "), "the whole log"))
		if s := c.Decl.Brief; s != nil {
			fmt.Fprintf(&b, "brief section: order %d, %d bytes\n", s.Order, s.budget())
		}
	}
	fmt.Fprintf(&b, "declared at seq %d", c.DeclSeq)
	if c.Receipt != nil {
		fmt.Fprintf(&b, " · installed at seq %d", c.RcptSeq)
	}
	if c.Pending() {
		b.WriteString(" · " + strings.Trim(oneLine(pendingMark(c)), "*() "))
	}
	b.WriteString("\n")
	if c.Reject != nil {
		fmt.Fprintf(&b, "refused at seq %d: %s\n", c.Reject.Seq, oneLine(c.Reject.Reason))
	}
	return b.String()
}

func (c *capability) fencedScript() string {
	if c.Receipt == nil || c.Receipt.Script == "" {
		return ""
	}
	fence := codeFence(c.Receipt.Script)
	body := c.Receipt.Script
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return fmt.Sprintf("\n%s\n%s%s\n", fence, body, fence)
}

func codeFence(s string) string {
	longest, cur := 0, 0
	for i := range len(s) {
		if s[i] == '`' {
			cur++
			longest = max(longest, cur)
		} else {
			cur = 0
		}
	}
	return strings.Repeat("`", max(3, longest+1))
}

func capabilityList(st *state, typ kind, counts map[string]int) string {
	var b strings.Builder
	caps := st.list(typ)
	for _, c := range caps {
		fmt.Fprintf(&b, "- %s — %s%s%s\n", c.Name, c.Decl.summary(), provenance(c, counts), pendingMark(c))
	}
	switch {
	case typ == kindView && st.cap(kindView, "log") == nil:
		fmt.Fprintf(&b, "- log — the last %d events; `--all` for every one (built in, shadowable)\n", builtinLogTail)
	case typ == kindCommand && len(caps) == 0 && len(st.Events) == 0:
		b.WriteString("nothing yet: the first one is yours to make\n")
	case typ == kindCommand && len(caps) == 0:
		b.WriteString("none yet\n")
	}
	return b.String()
}

// provenance says who installed a capability, when, and how much a command
// has been used since.
func provenance(c *capability, counts map[string]int) string {
	if c.Receipt == nil {
		return ""
	}
	parts := []string{ago(time.Since(c.RcptAt))}
	if who := c.Receipt.By; who != "" {
		if who == callerClaim() {
			who = "you"
		}
		parts[0] = "by " + who + ", " + parts[0]
	}
	switch n := counts[doorCLI+":"+c.Name]; {
	case c.Type != kindCommand || n == 0:
	case n == 1:
		parts = append(parts, "1 event since")
	default:
		parts = append(parts, fmt.Sprintf("%d events since", n))
	}
	return "  (" + strings.Join(parts, " · ") + ")"
}

func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

func pendingMark(c *capability) string {
	switch {
	case !c.Pending():
		return ""
	case c.Receipt != nil:
		return "  *(re-declared, running the older script until re-authored)*"
	}
	return "  *(pending — no script yet)*"
}

func filter[T any](items []T, keep func(T) bool) []T {
	var out []T
	for _, item := range items {
		if keep(item) {
			out = append(out, item)
		}
	}
	return out
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func firstSentence(s string) string {
	if i := strings.Index(s, ". "); i >= 0 {
		return s[:i+1]
	}
	return s
}

// upTo is s cut to at most n bytes without splitting a rune.
func upTo(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// clip shortens s to about n bytes at a word, for prose.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := upTo(s, n)
	if sp := strings.LastIndexByte(cut, ' '); sp > n/2 {
		cut = cut[:sp]
	}
	return strings.TrimRight(cut, " ,;:.—-") + "…"
}

// trunc shortens s to n bytes exactly, for data.
func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return upTo(s, n) + "…"
}

func compact(raw json.RawMessage) string {
	var buf bytes.Buffer
	if json.Compact(&buf, raw) != nil {
		return string(raw)
	}
	return buf.String()
}
