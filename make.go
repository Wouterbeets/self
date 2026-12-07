package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const makeUsage = "usage: self make command|view <name> <summary…> [--consumes a.b,c.d] [--brief] [--stdin] [--atomic] [--resident <protocol>] < script — bare `self make` shows worked examples"

// makeFlag is one option of `self make`.
type makeFlag struct {
	only  kind   // the one kind it is for; empty for either
	wrong string // said when it is put on the other kind
	needs string // said when its value is missing; empty for a flag that takes none
	set   func(d *decl, value string) error
}

var makeFlags = map[string]makeFlag{
	"--brief": {only: kindView, wrong: "--brief is for views: a view is what `self` can print on arrival",
		set: func(d *decl, _ string) error { d.Brief = &briefSpec{}; return nil }},
	"--stdin": {only: kindCommand, wrong: "--stdin is for commands: a view already reads events on stdin",
		set: func(d *decl, _ string) error { d.Stdin = true; return nil }},
	"--atomic": {only: kindCommand, wrong: "--atomic is for commands: a view never appends",
		set: func(d *decl, _ string) error { d.Atomic = true; return nil }},
	"--resident": {only: kindCommand, wrong: "--resident is for commands: a caller keeps a command running and talks to it",
		needs: "--resident needs a protocol name, like jsonl or shm",
		set: func(d *decl, protocol string) error {
			if protocol == "" || !validResident(protocol) {
				return fmt.Errorf("--resident %q: protocol must be a lowercase name like jsonl or shm", protocol)
			}
			d.Resident = protocol
			return nil
		}},
	"--consumes": {needs: "--consumes needs a comma-separated list of event names",
		set: func(d *decl, list string) error {
			for name := range strings.SplitSeq(list, ",") {
				if name = strings.TrimSpace(name); name != "" {
					d.Consumes = append(d.Consumes, name)
				}
			}
			return nil
		}},
}

// option applies one --flag to the declaration and returns the arguments
// after it and its value.
func option(typ kind, d *decl, arg string, rest []string) ([]string, error) {
	name, value, inline := strings.Cut(arg, "=")
	f, known := makeFlags[name]
	valued := f.needs != ""
	switch {
	case !known || (inline && !valued):
		return nil, fmt.Errorf("unknown flag %q\n%s", arg, makeUsage)
	case f.only != "" && f.only != typ:
		return nil, errors.New(f.wrong)
	case valued && !inline && len(rest) == 0:
		return nil, errors.New(f.needs)
	case valued && !inline:
		value, rest = rest[0], rest[1:]
	}
	return rest, f.set(d, value)
}

// declaration reads what follows the name: flags, and the words that say what
// the capability is for.
func declaration(r ref, args []string) (decl, error) {
	d := decl{Name: r.Name}
	var words []string
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		switch {
		case arg == "--":
			words, args = append(words, args...), nil
		case strings.HasPrefix(arg, "--"):
			var err error
			if args, err = option(r.Type, &d, arg, args); err != nil {
				return d, err
			}
		default:
			words = append(words, arg)
		}
	}
	d.Summary = strings.Join(words, " ")
	d.Description = d.Summary
	if strings.TrimSpace(d.Summary) == "" {
		return d, fmt.Errorf("say in a line what %s is for, after its name: that line is all a later session sees of it\n%s", r.Name, makeUsage)
	}
	return d, nil
}

func readScript(script io.Reader) (string, error) {
	if f, ok := script.(*os.File); ok {
		if info, err := f.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
			return "", fmt.Errorf("the script arrives on stdin, and stdin is a terminal\n%s", makeUsage)
		}
	}
	body, err := io.ReadAll(script)
	switch {
	case err != nil:
		return "", fmt.Errorf("read the script from stdin: %w", err)
	case len(bytes.TrimSpace(body)) == 0:
		return "", fmt.Errorf("no script arrived on stdin\n%s", makeUsage)
	case !bytes.HasPrefix(body, []byte("#!")):
		return "#!/bin/sh\n" + string(body), nil
	}
	return string(body), nil
}

// cmdMake declares a capability and installs its script in one step.
func cmdMake(home string, args []string, script io.Reader, out io.Writer) error {
	if len(args) == 0 {
		if _, err := io.WriteString(out, protocolLayer("make")+"\n"); err != nil {
			return fmt.Errorf("print make examples: %w", err)
		}
		return nil
	}
	if len(args) < 2 || (kind(args[0]) != kindCommand && kind(args[0]) != kindView) {
		return errors.New(makeUsage)
	}
	r := ref{kind(args[0]), args[1]}
	if !r.valid() {
		return fmt.Errorf("%q cannot name a %s: use plain path segments, like notes or deploy/staging", r.Name, r.Type)
	}
	d, err := declaration(r, args[2:])
	if err != nil {
		return err
	}
	body, err := readScript(script)
	if err != nil {
		return err
	}
	by := callerClaim()
	made := batch{
		events:  []Event{event(string(r.Type)+".declared", d, doorCLI, by)},
		scripts: []authored{{Type: r.Type, Name: r.Name, Script: body}},
	}
	if err := ingest(home, made, by, io.Discard, nil); err != nil {
		return fmt.Errorf("make %s: %w", r.key(), err)
	}
	said := fmt.Sprintf("made %s — try it now: `self %s %s`.", r.key(), r.Type.verb(), r.Name)
	if d.Resident != "" {
		said = fmt.Sprintf("made %s (resident %s) — a caller starts %s and keeps it running.", r.key(), d.Resident, scriptPath(home, r.Type, r.Name))
	}
	if _, err := fmt.Fprintln(out, said, "Every later session finds it in the brief."); err != nil {
		return fmt.Errorf("report what was made: %w", err)
	}
	return nil
}
