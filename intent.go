package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Intent describes a desired outcome, not an execution type. Closing it records a mind's
// judgment; the kernel cannot certify that an arbitrary outcome was achieved.
type intentItem struct {
	Name        string         `json:"name"`
	Summary     string         `json:"summary,omitempty"`
	Description string         `json:"description"`
	Seq         int            `json:"-"`
	At          time.Time      `json:"-"` // when it was last declared, or kept on purpose
	Closure     *intentClosure `json:"-"`
}

// resolution is how an intent ended.
type resolution string

const (
	completed resolution = "completed"
	dropped   resolution = "dropped"
)

type intentClosure struct {
	Name    string     `json:"name"`
	Outcome resolution `json:"outcome"`
	Reason  string     `json:"reason"`
}

// named is the payload of an event that only points at something by name.
type named struct {
	Name string `json:"name"`
}

var intentName = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,200}$`)

func validIntentName(name string) bool { return intentName.MatchString(name) }

func (w *intentItem) declaration() decl {
	return decl{Name: w.Name, Summary: w.Summary, Description: w.Description}
}

func (st *state) intent(name string) *intentItem {
	for _, w := range st.Intents {
		if w.Name == name {
			return w
		}
	}
	return nil
}

// local keeps imported testimony from opening or closing local work.
func local(replay func(*state, Event)) func(*state, Event) {
	return func(st *state, e Event) {
		if !strings.HasPrefix(e.Via, doorLearn) {
			replay(st, e)
		}
	}
}

func (st *state) declareIntent(e Event) {
	var w intentItem
	if json.Unmarshal(e.Payload, &w) != nil || !validIntentName(w.Name) || strings.TrimSpace(w.Description) == "" {
		return
	}
	w.Seq, w.At = e.Seq, e.OccurredAt
	if old := st.intent(w.Name); old != nil {
		*old = w
	} else {
		st.Intents = append(st.Intents, &w)
	}
}

func (r resolution) valid() bool {
	switch r {
	case completed, dropped:
		return true
	}
	return false
}

func (st *state) closeIntent(e Event) {
	var c intentClosure
	if json.Unmarshal(e.Payload, &c) != nil || strings.TrimSpace(c.Reason) == "" || !c.Outcome.valid() {
		return
	}
	if w := st.intent(c.Name); w != nil {
		w.Closure = &c
	}
}

func (st *state) keepIntent(e Event) {
	var k named
	if json.Unmarshal(e.Payload, &k) != nil {
		return
	}
	if w := st.intent(k.Name); w != nil && e.OccurredAt.After(w.At) {
		w.At = e.OccurredAt
	}
}

func (st *state) openIntents() []*intentItem {
	return filter(st.Intents, func(w *intentItem) bool { return w.Closure == nil })
}

func intentIndex(items []*intentItem) string {
	var b strings.Builder
	for _, w := range items {
		fmt.Fprintf(&b, "- intent/%s — %s\n", w.Name, w.declaration().summary())
	}
	return b.String()
}

func intentBrief(st *state) string {
	open := st.openIntents()
	if len(open) == 0 {
		return ""
	}
	const limit = 12
	var b strings.Builder
	fmt.Fprintf(&b, "\n## wanted — %d open\n\n", len(open))
	b.WriteString("What this person, or an earlier session, wants to become possible. `self brief intent/<name>` says one in full.\n\n")
	b.WriteString(intentIndex(open[:min(len(open), limit)]))
	if len(open) > limit {
		fmt.Fprintf(&b, "\n%d more; `self brief intent/` lists all open intents.\n", len(open)-limit)
	}
	return b.String()
}

func intentDetail(st *state, name string) (string, error) {
	if name == "" {
		return cmp.Or(intentIndex(st.openIntents()), "No open intents.\n"), nil
	}
	w := st.intent(name)
	if w == nil {
		return "", fmt.Errorf("no intent %q in this log — `self brief intent/` lists open intents", name)
	}
	text := fmt.Sprintf("# intent/%s\n\n%s\n\ndeclared at seq %d", w.Name, w.Description, w.Seq)
	if w.Closure == nil {
		return text + " · open\n", nil
	}
	return text + fmt.Sprintf(" · %s\n\n%s\n", w.Closure.Outcome, w.Closure.Reason), nil
}
