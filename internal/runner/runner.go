// Package runner executes one CLI invocation with bounded time and output,
// terminating the whole process group on timeout, overflow or shutdown.
package runner

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const TerminateGrace = 5 * time.Second

// Result is the outcome of one invocation. Err is empty on a clean exit 0.
type Result struct {
	Lines    []string
	Err      string
	Duration time.Duration
}

// Run starts argv in dir with exactly env, and waits for it. ctx cancellation
// reports "shutdown".
func Run(ctx context.Context, argv, env []string, dir string, timeout time.Duration, maxOutput int) Result {
	started := time.Now()
	finish := func(out []byte, errMsg string) Result {
		return Result{
			Lines:    strings.Split(strings.TrimRight(strings.ToValidUTF8(string(out), "\uFFFD"), "\n"), "\n"),
			Err:      errMsg,
			Duration: time.Since(started),
		}
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	pr, pw, err := os.Pipe()
	if err != nil {
		return finish(nil, fmt.Sprintf("Cannot start/read CLI: %v", err))
	}
	defer pr.Close()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		pw.Close()
		return finish(nil, fmt.Sprintf("Cannot start/read CLI: %v", err))
	}
	pw.Close()
	pgid := cmd.Process.Pid

	var buf []byte
	var overflow bool
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		chunk := make([]byte, 64*1024)
		for {
			n, err := pr.Read(chunk)
			if len(buf)+n > maxOutput {
				overflow = true
				return
			}
			buf = append(buf, chunk[:n]...)
			if err != nil {
				return
			}
		}
	}()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var errMsg string
	var waitErr error
	leaderDone, readerDone := false, false
	exitCh, readCh := exited, readDone
	for !(leaderDone && readerDone) && errMsg == "" {
		select {
		case waitErr = <-exitCh:
			leaderDone, exitCh = true, nil
		case <-readCh:
			readerDone, readCh = true, nil
			if overflow {
				errMsg = fmt.Sprintf("CLI output exceeded %d bytes", maxOutput)
			}
		case <-timer.C:
			errMsg = fmt.Sprintf("%d-second timeout", int(timeout.Seconds()))
		case <-ctx.Done():
			errMsg = "shutdown"
		}
	}

	// Always reap the whole group, including descendants of an exited leader.
	terminate(pgid, exited, leaderDone)
	pr.Close() // unblocks the reader if a straggler held the pipe
	<-readDone
	if errMsg == "" && waitErr != nil {
		errMsg = exitMessage(waitErr)
	}
	return finish(buf, errMsg)
}

func exitMessage(err error) string {
	if ee, ok := err.(*exec.ExitError); ok {
		return fmt.Sprintf("exit status %d", ee.ExitCode())
	}
	return err.Error()
}

// terminate sends SIGTERM to the group, waits up to TerminateGrace for the
// leader, then SIGKILLs everything left in the group.
func terminate(pgid int, exited chan error, leaderDone bool) {
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	if !leaderDone && exited != nil {
		select {
		case <-exited:
		case <-time.After(TerminateGrace):
		}
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	if !leaderDone && exited != nil {
		select {
		case <-exited:
		case <-time.After(TerminateGrace):
		}
	}
}

// Interactive is a long-lived child (login flow) whose merged output can be
// read incrementally and whose stdin accepts lines.
type Interactive struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	Done  chan struct{}
	buf   atomic.Pointer[[]byte]
	exit  atomic.Pointer[string]
}

// Start launches an interactive child in its own process group.
func Start(argv, env []string, dir string, maxOutput int) (*Interactive, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env, cmd.Dir = env, dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	stdin, err := cmd.StdinPipe()
	if err != nil {
		pr.Close()
		pw.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		return nil, err
	}
	pw.Close()
	it := &Interactive{cmd: cmd, stdin: stdin, Done: make(chan struct{})}
	empty := []byte{}
	it.buf.Store(&empty)
	go func() {
		chunk := make([]byte, 4096)
		for {
			n, err := pr.Read(chunk)
			if n > 0 {
				cur := *it.buf.Load()
				if len(cur)+n <= maxOutput {
					next := append(append([]byte{}, cur...), chunk[:n]...)
					it.buf.Store(&next)
				}
			}
			if err != nil {
				break
			}
		}
		pr.Close()
	}()
	go func() {
		err := cmd.Wait()
		msg := ""
		if err != nil {
			msg = exitMessage(err)
		}
		it.exit.Store(&msg)
		close(it.Done)
	}()
	return it, nil
}

// Output returns everything read so far.
func (i *Interactive) Output() string { return string(*i.buf.Load()) }

// Exit returns the exit message and whether the child has finished.
func (i *Interactive) Exit() (string, bool) {
	select {
	case <-i.Done:
		return *i.exit.Load(), true
	default:
		return "", false
	}
}

// WriteLine sends one line to the child's stdin.
func (i *Interactive) WriteLine(line string) error {
	_, err := io.WriteString(i.stdin, line+"\n")
	return err
}

// Kill terminates the child's whole process group.
func (i *Interactive) Kill() {
	_ = syscall.Kill(-i.cmd.Process.Pid, syscall.SIGKILL)
}
