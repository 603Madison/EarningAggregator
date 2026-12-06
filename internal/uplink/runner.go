package uplink

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// Runner runs host programs. Implementations never go through a shell: name
// is the program and args are passed as separate arguments.
type Runner interface {
	// Run runs name with args, feeding stdin (if non-empty), and returns
	// its stdout once it exits.
	Run(ctx context.Context, stdin, name string, args ...string) (stdout string, err error)
	// Stream starts name with args and sends each stdout line on the
	// returned channel. The channel is closed when the process exits or
	// ctx ends (which kills the process). The error is non-nil only if
	// the process could not be started.
	Stream(ctx context.Context, name string, args ...string) (<-chan string, error)
}

type execRunner struct{}

// ExecRunner returns a Runner backed by os/exec.
func ExecRunner() Runner { return execRunner{} }

func (execRunner) Run(ctx context.Context, stdin, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return stdout.String(), fmt.Errorf("%w: %s", err, msg)
		}
		return stdout.String(), err
	}
	return stdout.String(), nil
}

func (execRunner) Stream(ctx context.Context, name string, args ...string) (<-chan string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	out := make(chan string)
	go func() {
		defer close(out)
		defer cmd.Wait() //nolint:errcheck // the exit status is not reported; the channel closing is the signal
		sc := bufio.NewScanner(pipe)
		for sc.Scan() {
			select {
			case out <- sc.Text():
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}
