package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

func head(events []Event) string {
	if len(events) == 0 {
		return "empty"
	}
	return events[len(events)-1].ID
}

// Watch returns the first matching batch, or each one with --follow. Its cursor
// is an event ID, not a sequence number that can be silently reused after a
// replaced or damaged log.
func cmdWatch(home string, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("watch", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	after := flags.String("after", "", "event ID; empty for all, omitted for current head")
	timeout := flags.Duration("timeout", 10*time.Minute, "maximum wait")
	follow := flags.Bool("follow", false, "keep printing batches until the timeout")
	if err := flags.Parse(args); err != nil || flags.NArg() > 1 || *timeout <= 0 {
		return fmt.Errorf("usage: self watch [--after <id|empty>] [--timeout 10m] [--follow] [event-prefix]")
	}
	deadline := time.Now().Add(*timeout)
	var previous os.FileInfo
	var offset int64
	seeded := false

	if *after == "" {
		id, off, info, err := tailHead(home)
		if err != nil {
			return err
		}
		*after, offset, previous, seeded = id, off, info, true
	}

	for {
		info, err := os.Stat(logPath(home))
		if err != nil && !os.IsNotExist(err) {
			return err
		}

		var batch []Event
		switch {
		case info == nil:
			if *after != "empty" {
				return fmt.Errorf("watch cursor %q missing; reread the log", *after)
			}
			previous, offset, seeded = nil, 0, true

		case seeded && previous != nil && os.SameFile(info, previous) && info.Size() >= offset:
			if info.Size() > offset {
				added, nextOff, err := readAppended(home, offset, info.Size())
				if err != nil {
					return err
				}
				batch, offset, previous = added, nextOff, info
			}

		default:
			events, off, err := readEventsOffset(home)
			if err != nil {
				return err
			}
			start := 0
			if *after != "empty" {
				for start < len(events) && events[start].ID != *after {
					start++
				}
				if start == len(events) {
					return fmt.Errorf("watch cursor %q missing; reread the log", *after)
				}
				start++
			}
			batch, offset, previous, seeded = events[start:], off, info, true
		}

		found := false
		for _, e := range batch {
			if strings.HasPrefix(e.Name, flags.Arg(0)) {
				if err := json.NewEncoder(out).Encode(e); err != nil {
					return err
				}
				found = true
			}
		}
		if len(batch) > 0 {
			*after = head(batch)
		}
		if found && !*follow {
			return nil
		}
		if remaining := time.Until(deadline); remaining > 0 {
			time.Sleep(min(remaining, 250*time.Millisecond))
		} else if *follow {
			return nil
		} else {
			return fmt.Errorf("watch timed out without matching events")
		}
	}
}

func readAppended(home string, offset, size int64) ([]Event, int64, error) {
	f, err := os.Open(logPath(home))
	if err != nil {
		return nil, offset, err
	}
	defer f.Close()
	buf := make([]byte, size-offset)
	n, err := f.ReadAt(buf, offset)
	if err != nil && err != io.EOF {
		return nil, offset, err
	}
	buf = buf[:n]
	nl := bytes.LastIndexByte(buf, '\n')
	if nl < 0 {
		return nil, offset, nil
	}
	events, err := parseEventBytes(buf[:nl+1], 0)
	if err != nil {
		return nil, offset, err
	}
	return events, offset + int64(nl) + 1, nil
}
