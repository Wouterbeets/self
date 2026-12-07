package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
)

// A view may ask to be read on arrival: its declaration carries a brief
// section, and the orienting surfaces (bare `self`, `self prompt`) run it and
// splice its output under its own heading. The kernel knows nothing of what
// the view says; it only orders, bounds and isolates it. A section is a read:
// it appends nothing, and a view that fails or overruns its time costs one
// line, never the brief.
type briefSpec struct {
	Order int `json:"order,omitempty"`
	Bytes int `json:"bytes,omitempty"`
}

const (
	sectionBytes    = 2000
	sectionBytesMax = 16000
	sectionTimeout  = 3 * time.Second
)

func (s briefSpec) budget() int {
	if s.Bytes <= 0 {
		return sectionBytes
	}
	return min(s.Bytes, sectionBytesMax)
}

// briefSections renders every section view in order. Views run concurrently
// so the slowest one, not their sum, bounds the wait.
func briefSections(home string, st *state) string {
	views := filter(st.list(kindView), func(c *capability) bool { return c.Decl.Brief != nil && c.Receipt != nil })
	slices.SortStableFunc(views, func(a, b *capability) int {
		return cmp.Or(cmp.Compare(a.Decl.Brief.Order, b.Decl.Brief.Order), cmp.Compare(a.Name, b.Name))
	})
	pages := make([]string, len(views))
	var running sync.WaitGroup
	for i, c := range views {
		running.Go(func() { pages[i] = section(home, st, c) })
	}
	running.Wait()
	return strings.Join(pages, "")
}

func section(home string, st *state, c *capability) string {
	head := fmt.Sprintf("\n## %s — `self view %s`\n\n", c.Name, c.Name)
	ctx, cancel := context.WithTimeout(context.Background(), sectionTimeout)
	defer cancel()
	out, err := runView(ctx, home, st, c.Name, nil, io.Discard)
	body := strings.TrimRight(string(out), "\n")
	switch {
	case ctx.Err() != nil:
		return head + fmt.Sprintf("(unavailable: no answer within %s)\n", sectionTimeout)
	case err != nil:
		return head + fmt.Sprintf("(unavailable: %s)\n", oneLine(err.Error()))
	case strings.TrimSpace(body) == "":
		return ""
	}
	return head + clipLines(body, c.Decl.Brief.budget(), c.Name) + "\n"
}

// clipLines keeps whole lines within n bytes and says where the rest is.
func clipLines(s string, n int, name string) string {
	if len(s) <= n {
		return s
	}
	more := fmt.Sprintf("… clipped at %d bytes; `self view %s` prints all of it", n, name)
	keep := max(n-len(more)-1, 0)
	if cut := strings.LastIndexByte(s[:keep], '\n'); cut >= 0 {
		return s[:cut] + "\n" + more
	}
	return trunc(s, keep) + "\n" + more
}
