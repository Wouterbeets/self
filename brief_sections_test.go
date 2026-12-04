package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func sectionView(t *testing.T, name string, spec *briefSpec, script string) string {
	t.Helper()
	return line(t, "view.declared", decl{Name: name, Description: "a section", Brief: spec}) +
		line(t, "script.authored", authored{Type: "view", Name: name, Script: "#!/bin/sh\ncat >/dev/null\n" + script})
}

// A view that asks for a brief section is read on arrival, under its own
// heading, in declared order; the kernel adds nothing of its own.
func TestBriefSectionsRunInOrderOnBareSelf(t *testing.T) {
	h := home(t)
	heard(t, h, sectionView(t, "later", &briefSpec{Order: 2}, "echo LATER\n")+
		sectionView(t, "sooner", &briefSpec{Order: 1}, "echo SOONER\n")+
		sectionView(t, "quiet", &briefSpec{}, "true\n")+
		sectionView(t, "plain", nil, "echo PLAIN\n"))
	before := stateRevision(replayed(t, h))

	var out bytes.Buffer
	if err := dispatch(h, "", nil, &out); err != nil {
		t.Fatal(err)
	}
	p := out.String()
	s, l := strings.Index(p, "## sooner — `self view sooner`\n\nSOONER"), strings.Index(p, "## later — `self view later`\n\nLATER")
	if s < 0 || l < 0 || s > l {
		t.Fatalf("sections missing or out of order:\n%s", p)
	}
	if strings.Contains(p, "PLAIN") || strings.Contains(p, "## quiet") {
		t.Fatalf("an undeclared or empty section was shown:\n%s", p)
	}
	if after := stateRevision(replayed(t, h)); after != before {
		t.Fatalf("reading the brief appended: %v -> %v", before, after)
	}
}

// A section is bounded: it keeps whole lines within its budget and points at
// the full view.
func TestBriefSectionIsClipped(t *testing.T) {
	h := home(t)
	heard(t, h, sectionView(t, "long", &briefSpec{Bytes: 200}, "i=0; while [ $i -lt 100 ]; do echo line-$i; i=$((i+1)); done\n"))
	got := briefSections(h, replayed(t, h))
	if !strings.Contains(got, "line-0\n") || strings.Contains(got, "line-99") {
		t.Fatalf("section not clipped:\n%s", got)
	}
	if !strings.Contains(got, "`self view long` prints all of it") {
		t.Fatalf("clipped section does not say where the rest is:\n%s", got)
	}
	body := got[strings.Index(got, "\n\n")+2:]
	if len(strings.TrimRight(body, "\n")) > 200 {
		t.Fatalf("section body is %d bytes, budget 200", len(body))
	}
}

// A failing section costs one line, never the brief.
func TestBriefSectionFailureIsOneLine(t *testing.T) {
	h := home(t)
	heard(t, h, sectionView(t, "broken", &briefSpec{Order: 1}, "echo boom >&2; exit 3\n")+
		sectionView(t, "fine", &briefSpec{Order: 2}, "echo FINE\n"))
	got := briefSections(h, replayed(t, h))
	if !strings.Contains(got, "## broken") || !strings.Contains(got, "(unavailable:") || !strings.Contains(got, "FINE") {
		t.Fatalf("a failing section broke the others:\n%s", got)
	}
}

// A declared section without a script is pending, not run.
func TestPendingBriefSectionIsNotRun(t *testing.T) {
	h := home(t)
	heard(t, h, line(t, "view.declared", decl{Name: "soon", Description: "later", Brief: &briefSpec{}}))
	if got := briefSections(h, replayed(t, h)); got != "" {
		t.Fatalf("a pending section rendered: %q", got)
	}
}

// `self brief <name>` says a view is a section and what it may spend.
func TestBriefOneNamesTheSection(t *testing.T) {
	h := home(t)
	heard(t, h, sectionView(t, "s", &briefSpec{Order: 4, Bytes: 99999}, "echo x\n"))
	got, err := briefOne(replayed(t, h), "s")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "brief section: order 4, 16000 bytes") {
		t.Fatalf("section budget not reported or not capped:\n%s", got)
	}
}

// A slow section is cut off at the timeout and the rest of the brief arrives.
func TestBriefSectionTimeoutIsContained(t *testing.T) {
	h := home(t)
	heard(t, h, sectionView(t, "slow", &briefSpec{Order: 1}, "sleep 30\n")+
		sectionView(t, "fine", &briefSpec{Order: 2}, "echo FINE\n"))
	got := briefSections(h, replayed(t, h))
	if !strings.Contains(got, "(unavailable: no answer within") || !strings.Contains(got, "FINE") {
		t.Fatalf("a slow section held up the brief:\n%s", got)
	}
}

// Execution prompts carry the sections; `self brief` runs nothing.
func TestBriefSectionsReachPromptsNotTheCard(t *testing.T) {
	h := home(t)
	heard(t, h, sectionView(t, "open", &briefSpec{}, "echo OPEN-WORK\n"))
	var prompt, card bytes.Buffer
	if err := dispatch(h, "prompt", []string{"do it"}, &prompt); err != nil {
		t.Fatal(err)
	}
	if err := dispatch(h, "brief", nil, &card); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt.String(), "OPEN-WORK") {
		t.Fatal("an execution prompt lacks the sections")
	}
	if strings.Contains(card.String(), "OPEN-WORK") {
		t.Fatal("`self brief` ran a view; it should stay a pure read of declarations")
	}
}

// Bare self says what each capability is for while there are few enough to
// read; past that it names them, and `self brief` keeps what each is for.
func TestBareSelfNamesCapabilitiesTersely(t *testing.T) {
	h := home(t)
	heard(t, h, line(t, "command.declared", decl{Name: "entry", Summary: "append a journal entry", Description: "x"}))
	var few bytes.Buffer
	if err := dispatch(h, "", nil, &few); err != nil {
		t.Fatal(err)
	}
	if p := few.String(); !strings.Contains(p, "append a journal entry") {
		t.Fatalf("bare self should say what a few capabilities are for:\n%s", p)
	}
	var many string
	for i := range listedInSession {
		many += line(t, "command.declared", decl{Name: fmt.Sprintf("filler%d", i), Description: "x"})
	}
	heard(t, h, many)
	var out bytes.Buffer
	if err := dispatch(h, "", nil, &out); err != nil {
		t.Fatal(err)
	}
	if p := out.String(); !strings.Contains(p, "commands, 0 views: `self brief`") || strings.Contains(p, "append a journal entry") || strings.Contains(p, "filler3") {
		t.Fatalf("bare self should count capabilities, not list them:\n%s", p)
	}
	if !strings.Contains(brief(h, replayed(t, h)), "append a journal entry") {
		t.Fatal("`self brief` lost the summaries")
	}
}

func TestBriefPrependReplacesOpeningLayers(t *testing.T) {
	h := home(t)
	heard(t, h, sectionView(t, "body", &briefSpec{}, "echo BODY-SECTION\n"))

	// Default: binary's core + session layers appear.
	var def bytes.Buffer
	if err := dispatch(h, "", nil, &def); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(def.String(), protocolLayer("core")) || !strings.Contains(def.String(), protocolLayer("session")) {
		t.Fatalf("default bare self missing binary opening:\n%s", def.String())
	}

	// Custom text replaces core + session in bare self and core in self prompt.
	custom := "`self make` adds or replaces the tools you have."
	heard(t, h, line(t, "brief.prepend", map[string]any{"text": custom}))
	var orient, prompt bytes.Buffer
	if err := dispatch(h, "", nil, &orient); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(orient.String(), custom+"\n\n# self") || strings.Contains(orient.String(), "person's files") || !strings.Contains(orient.String(), "BODY-SECTION") {
		t.Fatalf("custom brief.prepend did not replace opening:\n%s", orient.String())
	}
	if err := dispatch(h, "prompt", []string{"act"}, &prompt); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(prompt.String(), custom+"\n\n") || strings.Contains(prompt.String(), "person's files") {
		t.Fatalf("custom brief.prepend did not reach prompt:\n%s", prompt.String())
	}

	// Empty string omits the opening cleanly with no leading blank line.
	heard(t, h, line(t, "brief.prepend", map[string]any{"text": ""}))
	orient.Reset()
	if err := dispatch(h, "", nil, &orient); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(orient.String(), "# self") || strings.Contains(orient.String(), "person's files") {
		t.Fatalf("empty brief.prepend did not suppress opening:\n%s", orient.String())
	}

	// Null restores the binary default.
	heard(t, h, line(t, "brief.prepend", map[string]any{"text": nil}))
	orient.Reset()
	if err := dispatch(h, "", nil, &orient); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(orient.String(), protocolLayer("core")) {
		t.Fatalf("null brief.prepend did not restore default:\n%s", orient.String())
	}

	// Imported accounts quarantine brief.prepend under lineage.
	if got := lineageName("brief.prepend"); got != "lineage.brief.prepend" {
		t.Fatalf("brief.prepend not quarantined in accounts: got %q", got)
	}
}

func TestBriefOnePrintsInstalledScript(t *testing.T) {
	h := home(t)
	script := "#!/bin/sh\n# when: always\necho '```ok```'\n"
	made(t, h, script, "command", "walk", "step forward")
	page, err := briefOne(replayed(t, h), "command/walk")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(page, "\n````\n"+script+"````\n") {
		t.Fatalf("briefOne did not print installed script with safe fence:\n%s", page)
	}
}
