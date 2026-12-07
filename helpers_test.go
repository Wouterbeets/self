package main

import (
	"context"
	"io"
	"os"
)

// The kernel's own functions take every choice explicitly. Tests mostly want
// the defaults, so these fill them in.

func appendEvents(home string, evs []Event) error {
	if err := os.MkdirAll(home, 0755); err != nil {
		return err
	}
	unlock, err := lockLog(home)
	if err != nil {
		return err
	}
	defer unlock()
	return appendLocked(home, evs)
}

// logTail scans the end of the log and, when mend is set, repairs it the way
// the next append would.
func logTail(home string, mend bool) (tail, error) {
	f, err := os.OpenFile(logPath(home), os.O_RDWR|os.O_APPEND, 0644)
	if os.IsNotExist(err) {
		return tail{}, nil
	}
	if err != nil {
		return tail{}, err
	}
	defer f.Close()
	t, err := scanTail(f)
	if err == nil && mend {
		_, err = t.mend(f)
	}
	return t, err
}

func lastSeq(home string) (int, error) {
	t, err := logTail(home, false)
	return t.seq, err
}

func dropFragment(home string) error {
	_, err := logTail(home, true)
	return err
}

func (st *state) capabilitiesReady() bool { return len(st.pending()) == 0 && len(st.Reject) == 0 }

func testRun(home string, st *state, name string, args []string, via, by string) ([]Event, error) {
	return runCommand(home, st, invocation{name: name, args: args, via: via, by: by, stderr: os.Stderr, shown: io.Discard})
}

func testView(home string, st *state, name string, args ...string) ([]byte, error) {
	return runView(context.Background(), home, st, name, args, os.Stderr)
}
