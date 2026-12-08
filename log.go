package main

import (
	"bytes"
	"cmp"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

type Event struct {
	ID         string          `json:"id"`
	Origin     string          `json:"origin,omitempty"` // foreign identity, never authority
	Seq        int             `json:"seq"`
	Name       string          `json:"name"`
	OccurredAt time.Time       `json:"occurred_at"`
	Via        string          `json:"via,omitempty"`
	By         string          `json:"by,omitempty"`
	Payload    json.RawMessage `json:"payload"`
}

// The doors an event can come in by, stamped into its via.
const (
	doorCLI    = "cli"
	doorHear   = "hear"
	doorKernel = "kernel"
	doorLearn  = "learn:"
)

// The kernel's own vocabulary. Every other name is a domain event.
const (
	evIntentDeclared    = "intent.declared"
	evIntentClosed      = "intent.closed"
	evIntentKept        = "intent.kept"
	evScriptAuthored    = "script.authored"
	evScriptInstalled   = "script.installed"
	evScriptRejected    = "script.rejected"
	evCapabilityRetired = "capability.retired"
	evCapabilityKept    = "capability.kept"
	evBriefPrepend      = "brief.prepend"
	evLessonLearned     = "lesson.learned"
	evAccountGiven      = "account.given"
)

// noHead is the head of a log that holds no event.
const noHead = "empty"

var eventName = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z0-9_]+)+$`)

func validEventName(s string) bool { return eventName.MatchString(s) }

func callerClaim() string {
	if c := os.Getenv("SELF_CALLER"); c != "" {
		return c
	}
	if a := os.Getenv("AI_AGENT"); a != "" {
		name, _, _ := strings.Cut(a, "_")
		return name
	}
	if os.Getenv("CLAUDECODE") != "" {
		return "claude-code"
	}
	return ""
}

func newEvent(name string, payload json.RawMessage) Event {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails: crypto/rand aborts the program instead
	if len(payload) == 0 || string(bytes.TrimSpace(payload)) == "null" {
		payload = json.RawMessage(`{}`)
	}
	return Event{ID: hex.EncodeToString(b), Name: name, OccurredAt: time.Now().UTC(), Payload: payload}
}

// event builds one from a typed payload, stamped with the door it came in by
// and who claimed it.
func event(name string, payload any, via, by string) Event {
	raw, _ := json.Marshal(payload) // payloads are the kernel's own structs
	e := newEvent(name, raw)
	e.Via, e.By = via, by
	return e
}

func head(events []Event) string {
	if len(events) == 0 {
		return noHead
	}
	return events[len(events)-1].ID
}

func homeDir() string {
	home := cmp.Or(os.Getenv("SELF_HOME"), defaultHome())
	if abs, err := filepath.Abs(home); err == nil {
		return abs
	}
	return home
}

func defaultHome() string {
	if _, err := os.Stat(logPath(".")); err == nil {
		return "."
	}
	if user, err := os.UserHomeDir(); err == nil {
		return filepath.Join(user, ".self")
	}
	return "."
}

func logPath(home string) string { return filepath.Join(home, "events.jsonl") }

func readEvents(home string) ([]Event, error) {
	data, err := os.ReadFile(logPath(home))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return parseEvents(data)
}

func parseEvents(data []byte) ([]Event, error) {
	var events []Event
	for n := 1; len(data) > 0; n++ {
		line, rest, terminated := bytes.Cut(data, []byte{'\n'})
		data = rest
		if line = bytes.TrimSpace(line); len(line) == 0 {
			continue
		}
		var e Event
		if err := json.Unmarshal(line, &e); err != nil {
			if !terminated {
				fmt.Fprintf(os.Stderr, "self: ignoring an unterminated, incomplete final line in events.jsonl (%d bytes) — it was never committed\n", len(line))
				break
			}
			return nil, fmt.Errorf("events.jsonl line %d is not a readable event: %w — the log is authoritative, so fix that line (the rest of the file is intact)", n, err)
		}
		events = append(events, e)
	}
	return events, nil
}

// tail is the end of the log: all an append or a watch needs of it.
type tail struct {
	head string // the last event's id, noHead when there is none
	seq  int    // the highest seq among the last events
	end  int64  // just past the last newline
	size int64
	torn bool // the bytes after end are no event: a write that never finished
}

// scanTail reads back from the end of the log until it has seen an event, in
// windows, so its cost does not grow with the log. It takes the highest seq in
// the window, not the last line's: a hand-appended out-of-order record would
// otherwise have its number reused.
func scanTail(f *os.File) (tail, error) {
	info, err := f.Stat()
	if err != nil {
		return tail{}, err
	}
	t := tail{head: noHead, size: info.Size()}
	for window := int64(64 << 10); ; window *= 4 {
		window = min(window, t.size)
		buf := make([]byte, window)
		if _, err := f.ReadAt(buf, t.size-window); err != nil {
			return tail{}, err
		}
		whole := window == t.size
		lines := bytes.Split(buf, []byte{'\n'})
		if !whole {
			lines = lines[1:] // the window cut this one short
		}
		if len(lines) == 0 {
			continue
		}
		rest := lines[len(lines)-1]
		t.end = t.size - int64(len(rest))
		t.torn = len(rest) > 0 && json.Unmarshal(bytes.TrimSpace(rest), &Event{}) != nil
		for _, line := range lines {
			var e Event
			if json.Unmarshal(bytes.TrimSpace(line), &e) != nil {
				continue
			}
			t.seq = max(t.seq, e.Seq)
			t.head = cmp.Or(e.ID, t.head)
		}
		if whole || t.head != noHead {
			return t, nil
		}
	}
}

// mend makes the log end on a newline and returns its new size. An event that
// lacks only its newline is a record and gets one. Bytes that parse as no event
// were never a record and are dropped: they hold no newline, so no complete
// line can go with them.
func (t tail) mend(f *os.File) (int64, error) {
	switch {
	case t.end == t.size:
		return t.size, nil
	case !t.torn:
		_, err := f.Write([]byte{'\n'})
		return t.size + 1, err
	}
	if t.end == 0 {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return 0, err
		}
		all, err := io.ReadAll(f)
		if err != nil {
			return 0, err
		}
		if bytes.IndexByte(all, '\n') >= 0 {
			return 0, fmt.Errorf("refusing to truncate events.jsonl to 0: file contains committed lines")
		}
	}
	fmt.Fprintf(os.Stderr, "self: dropping %d incomplete byte(s) from the end of events.jsonl — they parse as no event, so they were never a record\n", t.size-t.end)
	return t.end, f.Truncate(t.end)
}

func validAppend(e Event) error {
	switch {
	case !validEventName(e.Name):
		return fmt.Errorf("event name %q is not lowercase dotted (see self help)", e.Name)
	case e.Name == evScriptAuthored:
		return fmt.Errorf("script.authored is a wire message, not an event: it is heard by `self hear`, never appended")
	case !utf8.Valid(e.Payload):
		return fmt.Errorf("event %q carries a payload that is not valid UTF-8", e.Name)
	}
	return nil
}

// appendLocked numbers the events and writes them as one batch. The caller
// holds the log lock. A batch that cannot be written whole is not written.
func appendLocked(home string, evs []Event) error {
	if len(evs) == 0 {
		return nil
	}
	for _, e := range evs {
		if err := validAppend(e); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(logPath(home), os.O_CREATE|os.O_RDWR|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	defer f.Close()
	t, err := scanTail(f)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	for i := range evs {
		evs[i].Seq = t.seq + 1 + i
		line, err := json.Marshal(evs[i])
		if err != nil {
			return err
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	size, err := t.mend(f)
	if err != nil {
		return err
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		return errors.Join(err, f.Truncate(size))
	}
	return f.Close()
}

// lockLog holds the log for one writer at a time. It has no timeout.
func lockLog(home string) (func(), error) {
	lf, err := os.OpenFile(logPath(home), os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return nil, errors.Join(err, lf.Close())
	}
	return func() {
		_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
		lf.Close()
	}, nil
}

func secretPath(home string) string { return filepath.Join(home, ".secret") }

func secret(home string) []byte {
	data, err := os.ReadFile(secretPath(home))
	if err != nil {
		return nil
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(key) == 0 {
		return nil
	}
	return key
}

func ensureSecret(home string) ([]byte, error) {
	if key := secret(home); key != nil {
		return key, nil
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	err := writeFileAtomic(secretPath(home), []byte(hex.EncodeToString(key)), 0600, os.Link)
	if existing := secret(home); os.IsExist(err) && existing != nil {
		return existing, nil // another writer published its key first
	}
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(os.Stderr, "self: new instance %s\n", home)
	return key, nil
}

// writeFileAtomic writes beside path and publishes with os.Rename, which
// replaces, or os.Link, which refuses to.
func writeFileAtomic(path string, data []byte, mode os.FileMode, publish func(string, string) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err := errors.Join(err, tmp.Chmod(mode), tmp.Close()); err != nil {
		return err
	}
	return publish(tmp.Name(), path)
}

type receipt struct {
	Type     kind     `json:"type"`
	Name     string   `json:"name"`
	Script   string   `json:"script"`
	Consumes []string `json:"consumes,omitempty"`
	By       string   `json:"by,omitempty"`
	Sig      string   `json:"sig"`
}

func (r receipt) ref() ref { return ref{r.Type, r.Name} }

func sign(key []byte, r receipt) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("self.receipt.v4\x00"))
	field := func(s string) {
		fmt.Fprintf(m, "%d:", len(s))
		m.Write([]byte(s))
	}
	field(string(r.Type))
	field(r.Name)
	field(r.Script)
	field(r.By)
	fmt.Fprintf(m, "consumes=%d:", len(r.Consumes))
	for _, c := range r.Consumes {
		field(c)
	}
	return hex.EncodeToString(m.Sum(nil))
}

func verifyReceipt(key []byte, payload json.RawMessage) (receipt, bool) {
	var r receipt
	if key == nil || json.Unmarshal(payload, &r) != nil {
		return r, false
	}
	if r.Sig == "" || r.Script == "" || !r.ref().valid() {
		return r, false
	}
	return r, hmac.Equal([]byte(sign(key, r)), []byte(r.Sig))
}
