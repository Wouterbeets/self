package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// kind is what a capability is: a command acts and may append, a view reads.
type kind string

const (
	kindCommand kind = "command"
	kindView    kind = "view"
)

// verb is the CLI word that reaches a capability of this kind.
func (k kind) verb() string {
	switch k {
	case kindCommand:
		return "run"
	case kindView:
		return "view"
	}
	return "run"
}

func (k kind) other() kind {
	switch k {
	case kindCommand:
		return kindView
	case kindView:
		return kindCommand
	}
	return kindView
}

func (k kind) valid() bool {
	switch k {
	case kindCommand, kindView:
		return true
	}
	return false
}

// ref names one capability.
type ref struct {
	Type kind   `json:"type"`
	Name string `json:"name"`
}

func (r ref) key() string { return string(r.Type) + "/" + r.Name }

func (r ref) valid() bool {
	if !r.Type.valid() || r.Name == "" || len(r.Name) > 200 || strings.Contains(r.Name, `\`) {
		return false
	}
	// A leading dot also rules out "." and ".."; "run" is the script's own file.
	return !slices.ContainsFunc(strings.Split(r.Name, "/"), func(seg string) bool {
		return seg == "" || seg == "run" || strings.HasPrefix(seg, ".") || len(seg) > 64
	})
}

type decl struct {
	Name        string   `json:"name"`
	Summary     string   `json:"summary,omitempty"`
	Description string   `json:"description"`
	Consumes    []string `json:"consumes,omitempty"`
	// Atomic marks a command that only decides from the log it reads: its
	// batch commits only if what it consumes is unchanged, else it reruns.
	Atomic bool `json:"atomic,omitempty"`
	// Stdin hands a command the caller's stdin, and its log on fd 3.
	Stdin bool `json:"stdin,omitempty"`
	// Brief asks for this view to be read on arrival; see briefSections.
	Brief    *briefSpec `json:"brief,omitempty"`
	Resident string     `json:"resident,omitempty"`
}

var residentProtocol = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,31}$`)

func validResident(p string) bool { return p == "" || residentProtocol.MatchString(p) }

// atomicAttempts bounds reruns of an atomic command under contention.
const atomicAttempts = 8

const summaryBudget = 110

func (d decl) summary() string {
	return clip(cmp.Or(oneLine(d.Summary), firstSentence(cmp.Or(oneLine(d.Description), "(no description)"))), summaryBudget)
}

type capability struct {
	ref
	Decl    decl
	DeclSeq int
	Receipt *receipt
	RcptSeq int
	RcptAt  time.Time
	Reject  *rejection
}

func (c *capability) Pending() bool { return c.Receipt == nil || c.RcptSeq < c.DeclSeq }

// rejection is a refusal to install a script. Its type and name are whatever
// the script claimed, and may name no capability at all.
type rejection struct {
	Seq     int    `json:"-"`
	Type    kind   `json:"type,omitempty"`
	Name    string `json:"name,omitempty"`
	Reason  string `json:"reason"`
	Excerpt string `json:"excerpt,omitempty"`
}

func (r rejection) ref() ref { return ref{r.Type, r.Name} }

const excerptCap = 1024

type state struct {
	Events       []Event
	Key          []byte
	Caps         []*capability
	Reject       []*rejection
	Intents      []*intentItem
	BriefPrepend *string
	byRef        map[ref]*capability
	rejects      map[ref]*rejection
}

func loadState(home string) (*state, error) {
	events, err := readEvents(home)
	if err != nil {
		return nil, err
	}
	return replay(events, secret(home)), nil
}

func replay(events []Event, key []byte) *state {
	st := &state{Events: events[:0], Key: key, byRef: map[ref]*capability{}, rejects: map[ref]*rejection{}}
	st.apply(events)
	return st
}

// replayers is how each kernel event changes state. Every other event is
// domain data: kept, fed to the capabilities that consume it, never read here.
var replayers = map[string]func(*state, Event){
	"command.declared":  (*state).declare,
	"view.declared":     (*state).declare,
	evScriptInstalled:   (*state).install,
	evScriptRejected:    (*state).reject,
	evCapabilityRetired: (*state).retire,
	evBriefPrepend:      local((*state).setBriefPrepend),
	evIntentDeclared:    local((*state).declareIntent),
	evIntentClosed:      local((*state).closeIntent),
	evIntentKept:        local((*state).keepIntent),
}

func (st *state) setBriefPrepend(e Event) {
	var raw map[string]json.RawMessage
	if json.Unmarshal(e.Payload, &raw) != nil {
		return
	}
	val, ok := raw["text"]
	if !ok {
		return
	}
	var text *string
	if json.Unmarshal(val, &text) != nil {
		return
	}
	st.BriefPrepend = text
}

func (st *state) apply(events []Event) {
	st.Events = append(st.Events, events...)
	for _, e := range events {
		if replay := replayers[e.Name]; replay != nil {
			replay(st, e)
		}
	}
	for _, c := range st.Caps {
		c.Reject = st.rejects[c.ref]
	}
	st.Reject = slices.SortedFunc(maps.Values(st.rejects), func(a, b *rejection) int { return a.Seq - b.Seq })
}

func (st *state) live(r ref) *capability {
	if c, ok := st.byRef[r]; ok {
		return c
	}
	c := &capability{ref: r}
	st.byRef[r] = c
	st.Caps = append(st.Caps, c)
	return c
}

func (st *state) declare(e Event) {
	var d decl
	typ := kind(strings.TrimSuffix(e.Name, ".declared"))
	if json.Unmarshal(e.Payload, &d) != nil || !(ref{typ, d.Name}).valid() || !validResident(d.Resident) || (typ == kindView && d.Resident != "") {
		return
	}
	c := st.live(ref{typ, d.Name})
	c.Decl, c.DeclSeq = d, e.Seq
}

func (st *state) install(e Event) {
	r, ok := verifyReceipt(st.Key, e.Payload)
	if e.Via != doorKernel || !ok { // a genuine receipt replayed through hear would re-install
		return
	}
	c := st.live(r.ref())
	c.Receipt, c.RcptSeq, c.RcptAt = &r, e.Seq, e.OccurredAt
	// An install closes its own refusal, and every refusal that names nothing:
	// those cannot close on their own key.
	maps.DeleteFunc(st.rejects, func(k ref, rej *rejection) bool {
		return k == c.ref || !rej.ref().valid()
	})
}

func (st *state) reject(e Event) {
	var r rejection
	if e.Via != doorKernel || json.Unmarshal(e.Payload, &r) != nil || r.Reason == "" {
		return
	}
	r.Seq = e.Seq
	st.rejects[r.ref()] = &r
}

func (st *state) retire(e Event) {
	var r ref
	if json.Unmarshal(e.Payload, &r) != nil || !r.valid() {
		return
	}
	delete(st.byRef, r)
	delete(st.rejects, r)
	st.Caps = slices.DeleteFunc(st.Caps, func(c *capability) bool { return c.ref == r })
}

func (st *state) cap(typ kind, name string) *capability { return st.byRef[ref{typ, name}] }

func (st *state) list(typ kind) []*capability {
	return filter(st.Caps, func(c *capability) bool { return c.Type == typ })
}

func (st *state) pending() []*capability {
	return filter(st.Caps, (*capability).Pending)
}

func capDir(home string) string { return filepath.Join(home, "cap") }

func scriptPath(home string, typ kind, name string) string {
	return filepath.Join(capDir(home), string(typ), name, "run")
}

var errStaleCap = errors.New("capability changed in the log")

// materialize makes the installed script on disk the one the log holds, and
// returns its path. A file that differs is replaced: the log is the authority.
func materialize(home string, st *state, typ kind, name string) (string, error) {
	return materializeScript(home, st, typ, name, false)
}

func materializeScript(home string, st *state, typ kind, name string, locked bool) (string, error) {
	c := st.cap(typ, name)
	switch {
	case c == nil && st.cap(typ.other(), name) != nil:
		return "", fmt.Errorf("no %s %q in this log — but there is a %s by that name: try `self %s %s`", typ, name, typ.other(), typ.other().verb(), name)
	case c == nil:
		return "", fmt.Errorf("no %s %q in this log — declare it, or check `self brief`", typ, name)
	case c.Receipt == nil && st.Key == nil && len(st.Events) > 0:
		return "", fmt.Errorf("%s %q: no receipt verifies under this instance's key — is .secret missing next to events.jsonl?", typ, name)
	case c.Receipt == nil:
		return "", fmt.Errorf("%s %q is declared but pending: no script has been authored for it yet", typ, name)
	}
	path := scriptPath(home, typ, name)
	if c.onDisk(path) {
		return path, nil
	}
	return path, c.restore(home, path, locked)
}

func (c *capability) write(path string) error {
	return writeFileAtomic(path, []byte(c.Receipt.Script), 0755, os.Rename)
}

// onDisk reports whether path is an executable regular file holding the
// installed script.
func (c *capability) onDisk(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return false
	}
	have, err := os.ReadFile(path)
	return err == nil && string(have) == c.Receipt.Script
}

// restore writes the installed script to path. When the caller does not hold
// the log lock, it locks and checks that the log has not moved to a newer
// receipt, so a stale reader never overwrites a newer install or cries tamper.
func (c *capability) restore(home, path string, locked bool) error {
	if !locked {
		unlock, err := lockLog(home)
		if err != nil {
			return err
		}
		defer unlock()
		if c.onDisk(path) {
			return nil
		}
		live, err := loadState(home)
		if err != nil {
			return err
		}
		if cur := live.cap(c.Type, c.Name); cur == nil || cur.Receipt == nil || cur.RcptSeq != c.RcptSeq {
			return errStaleCap
		}
	}
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
		if have, err := os.ReadFile(path); err == nil && string(have) != c.Receipt.Script {
			fmt.Fprintf(os.Stderr, "self: %s: the script on disk did not match the log — restored from the receipt at seq %d\n", c.key(), c.RcptSeq)
		}
	}
	return c.write(path)
}

// rehydrate makes cap/ match the log exactly: every installed script written,
// everything else under its command and view trees removed.
func rehydrate(home string) error {
	unlock, err := lockLog(home)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := loadState(home)
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	var failures error
	installed, removed := 0, 0
	for _, c := range st.Caps {
		if c.Receipt == nil {
			continue
		}
		for path := scriptPath(home, c.Type, c.Name); path != capDir(home); path = filepath.Dir(path) {
			keep[path] = true
		}
		if _, err := materializeScript(home, st, c.Type, c.Name, true); err != nil {
			failures = errors.Join(failures, fmt.Errorf("%s: %w", c.key(), err))
			continue
		}
		installed++
	}
	// blob is where an earlier kernel kept script bytes; nothing points there now.
	for _, tree := range []string{string(kindCommand), string(kindView), "blob"} {
		n, err := prune(filepath.Join(capDir(home), tree), keep)
		removed += n
		failures = errors.Join(failures, err)
	}
	fmt.Fprintf(os.Stderr, "self: %d capabilit(ies) materialized from the log, %d stale path(s) removed\n", installed, removed)
	return failures
}

// prune removes everything under root that keep does not name.
func prune(root string, keep map[string]bool) (int, error) {
	removed := 0
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil || keep[path] {
			return err
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
		removed++
		if entry.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
	return removed, err
}

// environ is the caller's environment, narrowed to the keys keep admits and
// without the two variables the kernel sets itself.
func environ(keep func(key string) bool) []string {
	var env []string
	for _, kv := range os.Environ() {
		if k, _, ok := strings.Cut(kv, "="); ok && k != "SELF_HOME" && k != "SELF_CWD" && keep(k) {
			env = append(env, kv)
		}
	}
	return env
}

// commandEnv is the caller's world: a command acts in it.
func commandEnv(home string) []string {
	cwd, _ := os.Getwd()
	return append([]string{"SELF_HOME=" + home, "SELF_CWD=" + cwd}, environ(func(string) bool { return true })...)
}

// viewEnv is fixed, so the same events print the same bytes; only the caller's
// SELF_* configuration passes through.
func viewEnv(scratch string) []string {
	return append([]string{
		"HOME=" + scratch,
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"TZ=UTC",
		"LC_ALL=C",
		"PYTHONHASHSEED=0", // otherwise set iteration is per-process random
	}, environ(func(k string) bool { return strings.HasPrefix(k, "SELF_") })...)
}

func feed(w io.WriteCloser, events []Event) {
	go func() {
		defer w.Close()
		enc := json.NewEncoder(w)
		for i := range events {
			if enc.Encode(events[i]) != nil {
				return
			}
		}
	}()
}

// invocation is one `self run`: which command, with what, stamped how, and
// where the command's own words go.
type invocation struct {
	name    string
	args    []string
	via, by string
	stderr  io.Writer
	shown   io.Writer // stdout lines that are not events
}

func runCommand(home string, st *state, inv invocation) ([]Event, error) {
	var input []byte
	if c := st.cap(kindCommand, inv.name); c != nil && c.Decl.Stdin && c.Decl.Resident == "" {
		var err error
		if input, err = io.ReadAll(os.Stdin); err != nil {
			return nil, err
		}
	}
	for attempt := 1; ; attempt++ {
		out, err := runCommandOnce(home, st, inv, input)
		if (!errors.Is(err, errLogChanged) && !errors.Is(err, errStaleCap)) || attempt == atomicAttempts {
			return out, err
		}
		if st, err = loadState(home); err != nil {
			return nil, err
		}
	}
}

func runCommandOnce(home string, st *state, inv invocation, input []byte) ([]Event, error) {
	bin, err := materialize(home, st, kindCommand, inv.name)
	if err != nil {
		return nil, err
	}
	c := st.cap(kindCommand, inv.name)
	if c.Decl.Resident != "" {
		return nil, fmt.Errorf("command %q is resident (%s): the caller that needs it starts %s and keeps it running, so self does not run it", inv.name, c.Decl.Resident, bin)
	}
	events := consumed(st.Events, c.Receipt.Consumes)
	cmd := exec.Command(bin, inv.args...)
	cmd.Env, cmd.Dir, cmd.Stderr = commandEnv(home), home, inv.stderr
	log, cleanup, err := openCommandLog(cmd, c.Decl.Stdin, input)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = log.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = log.Close()
		return nil, err
	}
	feed(log, events)
	out, malformed, err := emitted(stdout, inv)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, fmt.Errorf("reading command %q output: %w (nothing appended)", inv.name, err)
	}
	if err := cmd.Wait(); err != nil {
		return nil, fmt.Errorf("command %q exited: %w (nothing appended)", inv.name, err)
	}
	if malformed != "" {
		return nil, fmt.Errorf("command %q printed a line with a name or a payload that is not an event (it needs both: a lowercase dotted name and a payload): %s (nothing appended)", inv.name, trunc(malformed, 120))
	}
	if err := ingest(home, batch{events: out}, inv.by, io.Discard, c.unchanged(events)); err != nil {
		return nil, err
	}
	return out, nil
}

// openCommandLog wires the command's event stream (stdin, or fd 3 when the
// command reads the caller's stdin) and returns the write end plus a cleanup.
func openCommandLog(cmd *exec.Cmd, keepStdin bool, input []byte) (io.WriteCloser, func(), error) {
	if !keepStdin {
		w, err := cmd.StdinPipe()
		return w, func() {}, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	cmd.Stdin, cmd.ExtraFiles = bytes.NewReader(input), []*os.File{r}
	return w, func() { r.Close() }, nil
}

// unchanged is the condition an atomic command's batch commits under: that
// the events it decided from are still all there is of what it consumes.
func (c *capability) unchanged(read []Event) *condition {
	if !c.Decl.Atomic {
		return nil
	}
	return &condition{head: head(read), consumes: c.Receipt.Consumes}
}

// emitted reads what a command printed: event lines become events, a line that
// opens like one and is not is malformed, and the rest is shown to the caller.
func emitted(stdout io.Reader, inv invocation) ([]Event, string, error) {
	var out []Event
	malformed := ""
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 1024*1024), lineLimit)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch p, ok := eventLine(line); {
		case ok:
			e := newEvent(p.Name, p.Payload)
			e.Via, e.By = inv.via, inv.by
			out = append(out, e)
		case nearEvent(line):
			malformed = line
		default:
			fmt.Fprintln(inv.shown, sc.Text())
		}
	}
	return out, malformed, sc.Err()
}

// runView replays a view over the events it consumes. The view gets a scratch
// directory and no path to the instance. The built-in log view answers when no
// view named log is declared.
func runView(ctx context.Context, home string, st *state, name string, args []string, diag io.Writer) ([]byte, error) {
	for attempt := 1; ; attempt++ {
		out, err := runViewOnce(ctx, home, st, name, args, diag)
		if !errors.Is(err, errStaleCap) || attempt == atomicAttempts {
			return out, err
		}
		if st, err = loadState(home); err != nil {
			return nil, err
		}
	}
}

func runViewOnce(ctx context.Context, home string, st *state, name string, args []string, diag io.Writer) ([]byte, error) {
	if name == "log" && st.cap(kindView, "log") == nil {
		return builtinLogView(st, args)
	}
	bin, err := materialize(home, st, kindView, name)
	if err != nil {
		return nil, err
	}
	scratch, err := os.MkdirTemp("", "self-view-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(scratch)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env, cmd.Dir, cmd.Stderr = viewEnv(scratch), scratch, diag
	if _, bounded := ctx.Deadline(); bounded {
		cmd.WaitDelay = 100 * time.Millisecond
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	feed(stdin, consumed(st.Events, st.cap(kindView, name).Receipt.Consumes))
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("view %q exited: %w", name, err)
	}
	return out, nil
}

func consumed(events []Event, consumes []string) []Event {
	if len(consumes) == 0 || slices.Contains(consumes, "*") {
		return events
	}
	return filter(events, func(e Event) bool { return slices.Contains(consumes, e.Name) })
}

const builtinLogTail = 10

func builtinLogView(st *state, args []string) ([]byte, error) {
	if slices.ContainsFunc(args, func(a string) bool { return a != "--all" }) {
		return nil, fmt.Errorf("built-in view %q takes only --all", "log")
	}
	events := st.Events
	var b strings.Builder
	if len(args) == 0 && len(events) > builtinLogTail {
		fmt.Fprintf(&b, "# last %d of %d events · `self view log --all` for the whole log\n", builtinLogTail, len(events))
		events = events[len(events)-builtinLogTail:]
	}
	for _, e := range events {
		fmt.Fprintf(&b, "%d\t%s\t%s\tvia=%s\tby=%s\t%s\n",
			e.Seq, e.OccurredAt.Format(time.RFC3339), e.Name, e.Via, cmp.Or(e.By, "-"),
			trunc(compact(e.Payload), 200))
	}
	return []byte(b.String()), nil
}

func nearEvent(line string) bool {
	if !strings.HasPrefix(line, "{") {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(line), &fields) != nil {
		return true
	}
	hasName, hasPayload := false, false
	for k := range fields {
		switch strings.ToLower(k) {
		case "name":
			hasName = true
		case "payload":
			hasPayload = true
		}
	}
	return hasPayload || (hasName && len(fields) == 1)
}
