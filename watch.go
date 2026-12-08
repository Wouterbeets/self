package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
)

// watcher follows the log from a cursor. The cursor is an event id, not a
// sequence number that can be silently reused after a replaced or damaged log.
type watcher struct {
	home   string
	after  string      // the last event seen; noHead for none
	file   os.FileInfo // the log as last read; nil before the first read, and while there is no log
	offset int64       // how far into it
}

// newWatcher starts at the given cursor, or, given none, at the end of the log.
func newWatcher(home, after string) (*watcher, error) {
	w := &watcher{home: home, after: cmp.Or(after, noHead)}
	if after != "" {
		return w, nil
	}
	f, err := os.Open(logPath(home))
	if os.IsNotExist(err) {
		return w, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	t, err := scanTail(f)
	if err != nil {
		return nil, err
	}
	w.after, w.offset = t.head, t.size
	if t.torn {
		w.offset = t.end
	}
	w.file, err = f.Stat()
	return w, err
}

// gone is the log having no file: nothing to read for a watcher that has seen
// nothing, and a lost cursor for any other.
func (w *watcher) gone() error {
	if w.after != noHead {
		return w.lost()
	}
	w.file, w.offset = nil, 0
	return nil
}

func (w *watcher) lost() error {
	return fmt.Errorf("watch cursor %q missing; reread the log", w.after)
}

// poll returns the events after the cursor and moves it past them. A log that
// is the same file, only longer, is read from where the last poll stopped;
// any other is read whole and must still hold the cursor.
func (w *watcher) poll() ([]Event, error) {
	f, info, err := w.open()
	if f == nil || err != nil {
		return nil, err
	}
	defer f.Close()
	resumed := w.file != nil && os.SameFile(info, w.file) && info.Size() >= w.offset
	if resumed && info.Size() == w.offset {
		return nil, nil
	}
	if !resumed {
		w.offset = 0
	}
	events, read, err := readLines(f, w.offset)
	if err != nil {
		return nil, err
	}
	events, err = w.afterCursor(events, resumed)
	if err != nil {
		return nil, err
	}
	w.file, w.offset = info, w.offset+read
	if len(events) > 0 {
		w.after = head(events)
	}
	return events, nil
}

func (w *watcher) open() (*os.File, os.FileInfo, error) {
	f, err := os.Open(logPath(w.home))
	if os.IsNotExist(err) {
		return nil, nil, w.gone()
	}
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func (w *watcher) afterCursor(events []Event, resumed bool) ([]Event, error) {
	if resumed || w.after == noHead {
		return events, nil
	}
	at := slices.IndexFunc(events, func(e Event) bool { return e.ID == w.after })
	if at < 0 {
		return nil, w.lost()
	}
	return events[at+1:], nil
}

// readLines parses the log from offset on and says how many bytes it read as
// events. A last line still being written is left for the next read; one that
// lacks only its newline is a record, as it is to every other reader.
func readLines(f *os.File, offset int64) ([]Event, int64, error) {
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, 0, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, 0, err
	}
	last := data[bytes.LastIndexByte(data, '\n')+1:]
	if json.Unmarshal(bytes.TrimSpace(last), &Event{}) != nil {
		data = data[:len(data)-len(last)]
	}
	events, err := parseEvents(data)
	return events, int64(len(data)), err
}

// cmdWatch prints the first batch of matching events, or with --follow every
// batch until the timeout. It appends nothing.
func cmdWatch(home string, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("watch", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	after := flags.String("after", "", "event ID; empty for all, omitted for current head")
	timeout := flags.Duration("timeout", 10*time.Minute, "maximum wait")
	follow := flags.Bool("follow", false, "keep printing batches until the timeout")
	if err := flags.Parse(args); err != nil || flags.NArg() > 1 || *timeout <= 0 {
		return fmt.Errorf("usage: self watch [--after <id|empty>] [--timeout 10m] [--follow] [event-prefix]")
	}
	w, err := newWatcher(home, *after)
	if err != nil {
		return err
	}
	return w.print(out, flags.Arg(0), *follow, time.Now().Add(*timeout))
}

// print writes each matching event as a line until one batch has matched, or
// with follow until the deadline.
func (w *watcher) print(out io.Writer, prefix string, follow bool, deadline time.Time) error {
	enc := json.NewEncoder(out)
	for {
		events, err := w.poll()
		if err != nil {
			return err
		}
		matched := filter(events, func(e Event) bool { return strings.HasPrefix(e.Name, prefix) })
		for _, e := range matched {
			if err := enc.Encode(e); err != nil {
				return err
			}
		}
		remaining := time.Until(deadline)
		switch {
		case len(matched) > 0 && !follow:
			return nil
		case remaining > 0:
			time.Sleep(min(remaining, 250*time.Millisecond))
		case follow:
			return nil
		default:
			return fmt.Errorf("watch timed out without matching events")
		}
	}
}
