package uplink

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// These exercise ExecRunner with harmless standard tools only (cat, echo,
// false, printf); no ip, nft or routing is involved.

func needTool(t *testing.T, name string) {
	t.Helper()
	if _, err := exec.LookPath(name); err != nil {
		t.Skipf("%s not available", name)
	}
}

func TestExecRunner_RunFeedsStdinAndNoShell(t *testing.T) {
	needTool(t, "cat")
	needTool(t, "echo")
	r := ExecRunner()
	out, err := r.Run(context.Background(), "hello\nworld\n", "cat")
	if err != nil || out != "hello\nworld\n" {
		t.Fatalf("cat: %q, %v", out, err)
	}
	out, err = r.Run(context.Background(), "", "echo", "a b", "$HOME;", "'q'")
	if err != nil || out != "a b $HOME; 'q'\n" {
		t.Fatalf("echo args not passed verbatim: %q, %v", out, err)
	}
}

func TestExecRunner_RunError(t *testing.T) {
	needTool(t, "false")
	if _, err := ExecRunner().Run(context.Background(), "", "false"); err == nil {
		t.Fatal("expected error")
	}
	if _, err := ExecRunner().Run(context.Background(), "", "/nonexistent/prog"); err == nil {
		t.Fatal("expected error")
	}
}

func TestExecRunner_Stream(t *testing.T) {
	needTool(t, "printf")
	ch, err := ExecRunner().Stream(context.Background(), "printf", `one\ntwo\n`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	timeout := time.After(5 * time.Second)
	for {
		select {
		case l, ok := <-ch:
			if !ok {
				if strings.Join(got, ",") != "one,two" {
					t.Fatalf("got %q", got)
				}
				return
			}
			got = append(got, l)
		case <-timeout:
			t.Fatal("timeout")
		}
	}
}

func TestExecRunner_StreamStartError(t *testing.T) {
	if _, err := ExecRunner().Stream(context.Background(), "/nonexistent/prog"); err == nil {
		t.Fatal("expected start error")
	}
}

func TestExecRunner_StreamClosesOnCancel(t *testing.T) {
	needTool(t, "sleep")
	ctx, cancel := context.WithCancel(context.Background())
	ch, err := ExecRunner().Stream(ctx, "sleep", "60")
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-drain(ch):
	case <-time.After(5 * time.Second):
		t.Fatal("stream not closed after cancel")
	}
}

func drain(ch <-chan string) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		for range ch {
		}
		close(done)
	}()
	return done
}
