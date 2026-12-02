package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

func addConsumes(dst *[]string, raw string) {
	for _, c := range strings.Split(raw, ",") {
		if c = strings.TrimSpace(c); c != "" {
			*dst = append(*dst, c)
		}
	}
}

func cmdMake(home string, args []string, script io.Reader, out io.Writer) error {
	if len(args) == 0 {
		if _, err := io.WriteString(out, protocolLayer("make")+"\n"); err != nil {
			return fmt.Errorf("print make examples: %w", err)
		}
		return nil
	}
	const usage = "usage: self make command|view <name> <summary…> [--consumes a.b,c.d] [--brief] [--stdin] [--atomic] [--resident <protocol>] < script — bare `self make` shows worked examples"
	if len(args) < 2 || (args[0] != kindCommand && args[0] != kindView) {
		return errors.New(usage)
	}
	typ, name := args[0], args[1]
	if !validCapability(typ, name) {
		return fmt.Errorf("%q cannot name a %s: use plain path segments, like notes or deploy/staging", name, typ)
	}
	d := decl{Name: name}
	var words []string
	endFlags := false
	for rest := args[2:]; len(rest) > 0; rest = rest[1:] {
		arg := rest[0]
		if endFlags {
			words = append(words, arg)
			continue
		}
		switch {
		case arg == "--":
			endFlags = true
		case arg == "--brief":
			if typ != kindView {
				return fmt.Errorf("--brief is for views: a view is what `self` can print on arrival")
			}
			d.Brief = &briefSpec{}
		case arg == "--stdin":
			if typ != kindCommand {
				return fmt.Errorf("--stdin is for commands: a view already reads events on stdin")
			}
			d.Stdin = true
		case arg == "--atomic":
			if typ != kindCommand {
				return fmt.Errorf("--atomic is for commands: a view never appends")
			}
			d.Atomic = true
		case arg == "--resident" || strings.HasPrefix(arg, "--resident="):
			if typ != kindCommand {
				return fmt.Errorf("--resident is for commands: a caller keeps a command running and talks to it")
			}
			if p, ok := strings.CutPrefix(arg, "--resident="); ok {
				d.Resident = p
			} else if len(rest) > 1 {
				d.Resident, rest = rest[1], rest[1:]
			} else {
				return fmt.Errorf("--resident needs a protocol name, like jsonl or shm")
			}
			if d.Resident == "" || !validResident(d.Resident) {
				return fmt.Errorf("--resident %q: protocol must be a lowercase name like jsonl or shm", d.Resident)
			}
		case arg == "--consumes" || strings.HasPrefix(arg, "--consumes="):
			if raw, ok := strings.CutPrefix(arg, "--consumes="); ok {
				addConsumes(&d.Consumes, raw)
			} else if len(rest) > 1 {
				addConsumes(&d.Consumes, rest[1])
				rest = rest[1:]
			} else {
				return fmt.Errorf("--consumes needs a comma-separated list of event names")
			}
		case strings.HasPrefix(arg, "--"):
			return fmt.Errorf("unknown flag %q\n%s", arg, usage)
		default:
			words = append(words, arg)
		}
	}
	d.Summary = strings.Join(words, " ")
	d.Description = d.Summary
	if strings.TrimSpace(d.Summary) == "" {
		return fmt.Errorf("say in a line what %s is for, after its name: that line is all a later session sees of it\n%s", name, usage)
	}

	if f, ok := script.(*os.File); ok {
		if info, err := f.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
			return fmt.Errorf("the script arrives on stdin, and stdin is a terminal\n%s", usage)
		}
	}
	body, err := io.ReadAll(script)
	if err != nil {
		return fmt.Errorf("read the script from stdin: %w", err)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return fmt.Errorf("no script arrived on stdin\n%s", usage)
	}
	if !bytes.HasPrefix(body, []byte("#!")) {
		body = append([]byte("#!/bin/sh\n"), body...)
	}

	payload, err := json.Marshal(d)
	if err != nil {
		return fmt.Errorf("encode the %s declaration: %w", typ, err)
	}
	by := callerClaim()
	e := newEvent(typ+".declared", payload)
	e.Via, e.By = doorCLI, by
	if err := ingest(home, []Event{e}, []authored{{Type: typ, Name: name, Script: string(body)}}, nil, by, io.Discard); err != nil {
		return fmt.Errorf("make %s/%s: %w", typ, name, err)
	}
	if d.Resident != "" {
		if _, err := fmt.Fprintf(out, "made %s/%s (resident %s) — a caller starts %s and keeps it running. Every later session finds it in the brief.\n", typ, name, d.Resident, linkPath(home, typ, name)); err != nil {
			return fmt.Errorf("report what was made: %w", err)
		}
		return nil
	}
	verb := map[string]string{kindCommand: "run", kindView: "view"}[typ]
	if _, err := fmt.Fprintf(out, "made %s/%s — try it now: `self %s %s`. Every later session finds it in the brief.\n", typ, name, verb, name); err != nil {
		return fmt.Errorf("report what was made: %w", err)
	}
	return nil
}
