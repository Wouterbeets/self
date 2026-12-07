package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// untouchedAfter is how long a command or an intent sits before arrival
// mentions it.
const untouchedAfter = 30 * 24 * time.Hour

// lastUses is when each capability last appended an event, or was kept on
// purpose with a capability.kept event.
func lastUses(st *state) map[ref]time.Time {
	last := map[ref]time.Time{}
	note := func(r ref, at time.Time) {
		if at.After(last[r]) {
			last[r] = at
		}
	}
	for _, e := range st.Events {
		var kept ref
		if e.Name == evCapabilityKept {
			if json.Unmarshal(e.Payload, &kept) == nil {
				note(kept, e.OccurredAt)
			}
		} else if name, ok := strings.CutPrefix(e.Via, doorCLI+":"); ok {
			note(ref{kindCommand, name}, e.OccurredAt)
		}
	}
	return last
}

func viaCounts(st *state) map[string]int {
	counts := map[string]int{}
	for _, e := range st.Events {
		if e.Via != "" {
			counts[e.Via]++
		}
	}
	return counts
}

func names(caps []*capability) []string {
	var out []string
	for _, c := range caps {
		out = append(out, c.Name)
	}
	return out
}

// lately is the n commands used most recently, newest first.
func lately(st *state, last map[ref]time.Time, n int) []string {
	recent := filter(st.list(kindCommand), func(c *capability) bool {
		at, used := last[c.ref]
		return used && time.Since(at) < untouchedAfter
	})
	slices.SortStableFunc(recent, func(a, b *capability) int { return last[b.ref].Compare(last[a.ref]) })
	return names(recent[:min(len(recent), n)])
}

// untouched is the installed commands nobody has run or kept for a month, on
// an instance old enough for that to mean something.
func untouched(st *state, last map[ref]time.Time) []string {
	if len(st.Events) == 0 || time.Since(st.Events[0].OccurredAt) < untouchedAfter {
		return nil
	}
	return names(filter(st.list(kindCommand), func(c *capability) bool {
		return c.Receipt != nil && c.Decl.Resident == "" &&
			time.Since(c.RcptAt) >= untouchedAfter && time.Since(last[c.ref]) >= untouchedAfter
	}))
}

func untouchedLine(st *state, last map[ref]time.Time) string {
	idle := untouched(st, last)
	if len(idle) == 0 {
		return ""
	}
	const shown = 8
	more := ""
	if len(idle) > shown {
		more = fmt.Sprintf(" and %d more", len(idle)-shown)
		idle = idle[:shown]
	}
	return fmt.Sprintf("Untouched for 30 days: %s%s. Rework, retire, or keep one on purpose with a capability.kept event and its reason.\n", strings.Join(idle, " · "), more)
}

func wantedLine(st *state) string {
	open := st.openIntents()
	if len(open) == 0 {
		return ""
	}
	line := fmt.Sprintf("%d wanted (`self brief intent/`)", len(open))
	stale := filter(open, func(w *intentItem) bool { return !w.At.IsZero() && time.Since(w.At) >= untouchedAfter })
	if len(stale) > 0 {
		oldest := slices.MinFunc(stale, func(a, b *intentItem) int { return a.Seq - b.Seq })
		line += fmt.Sprintf("; %d open over 30 days, oldest intent/%s. Pursue, close, or keep one with an intent.kept event and its reason", len(stale), oldest.Name)
	}
	return line + ".\n"
}
