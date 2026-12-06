package uplink

import (
	"context"
	"strings"
	"sync"
)

// FakeCall is one command a FakeRunner was asked to run.
type FakeCall struct {
	Line  string // name and args joined by spaces
	Stdin string
}

type fakeRule struct {
	prefix string
	stdout string
	lines  []string
	stream bool
	err    error
}

// FakeRunner is a Runner for tests. Commands are matched by prefix of the
// space-joined "name args..."; the longest matching prefix wins, and an
// unmatched command succeeds with empty output (or, for Stream, no lines).
type FakeRunner struct {
	mu    sync.Mutex
	log   func(string)
	rules []fakeRule
	calls []FakeCall
}

// NewFakeRunner returns a FakeRunner that reports each command line to log
// (which may be nil).
func NewFakeRunner(log func(string)) *FakeRunner { return &FakeRunner{log: log} }

// Respond makes Run of commands starting with prefix return stdout.
func (f *FakeRunner) Respond(prefix, stdout string) {
	f.add(fakeRule{prefix: prefix, stdout: stdout})
}

// RespondLines makes Stream of commands starting with prefix send lines and
// then, like ip monitor, stay open until ctx ends.
func (f *FakeRunner) RespondLines(prefix string, lines ...string) {
	f.add(fakeRule{prefix: prefix, lines: lines, stream: true})
}

// Fail makes Run and Stream of commands starting with prefix return err.
func (f *FakeRunner) Fail(prefix string, err error) {
	f.add(fakeRule{prefix: prefix, err: err})
}

// Calls returns every command run or streamed so far, in order.
func (f *FakeRunner) Calls() []FakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]FakeCall(nil), f.calls...)
}

func (f *FakeRunner) add(r fakeRule) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// A later rule for the same prefix replaces the earlier one.
	for i := range f.rules {
		if f.rules[i].prefix == r.prefix {
			f.rules[i] = r
			return
		}
	}
	f.rules = append(f.rules, r)
}

func (f *FakeRunner) record(stdin, name string, args []string) (fakeRule, bool) {
	line := strings.Join(append([]string{name}, args...), " ")
	f.mu.Lock()
	f.calls = append(f.calls, FakeCall{Line: line, Stdin: stdin})
	var best fakeRule
	found := false
	for _, r := range f.rules {
		if strings.HasPrefix(line, r.prefix) && (!found || len(r.prefix) > len(best.prefix)) {
			best, found = r, true
		}
	}
	log := f.log
	f.mu.Unlock()
	if log != nil {
		log(line)
	}
	return best, found
}

// Run implements Runner.
func (f *FakeRunner) Run(_ context.Context, stdin, name string, args ...string) (string, error) {
	r, _ := f.record(stdin, name, args)
	if r.err != nil {
		return "", r.err
	}
	return r.stdout, nil
}

// Stream implements Runner.
func (f *FakeRunner) Stream(ctx context.Context, name string, args ...string) (<-chan string, error) {
	r, _ := f.record("", name, args)
	if r.err != nil {
		return nil, r.err
	}
	out := make(chan string)
	go func() {
		defer close(out)
		for _, l := range r.lines {
			select {
			case out <- l:
			case <-ctx.Done():
				return
			}
		}
		<-ctx.Done()
	}()
	return out, nil
}
