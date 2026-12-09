package runner

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func sh(script string) []string { return []string{"sh", "-c", script} }

func TestCleanExitReturnsOutput(t *testing.T) {
	r := Run(context.Background(), sh("echo hello; echo err >&2"), os.Environ(), t.TempDir(), 5*time.Second, 4096)
	if r.Err != "" || len(r.Lines) != 2 {
		t.Fatalf("%+v", r)
	}
}

func TestNonZeroExitIsReported(t *testing.T) {
	r := Run(context.Background(), sh("exit 3"), os.Environ(), t.TempDir(), 5*time.Second, 4096)
	if r.Err != "exit status 3" {
		t.Fatalf("%+v", r)
	}
}

func TestOutputWithoutNewlineIsBoundedAndStopsTheProcess(t *testing.T) {
	start := time.Now()
	r := Run(context.Background(), sh("yes | tr -d '\\n'"), os.Environ(), t.TempDir(), 30*time.Second, 64*1024)
	if !strings.Contains(r.Err, "output exceeded") {
		t.Fatalf("%+v", r.Err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("process was not stopped promptly")
	}
}

func TestTimeoutKillsTermResistantDescendantAfterParentExits(t *testing.T) {
	pidFile := t.TempDir() + "/pid"
	// The child ignores SIGTERM and outlives the parent, holding the pipe.
	script := `sh -c 'trap "" TERM; echo $$ > ` + pidFile + `; sleep 60' & sleep 0.2; exit 0`
	start := time.Now()
	r := Run(context.Background(), sh(script), os.Environ(), t.TempDir(), 2*time.Second, 4096)
	if !strings.Contains(r.Err, "timeout") {
		t.Fatalf("expected timeout, got %+v", r)
	}
	if time.Since(start) > 15*time.Second {
		t.Fatal("run did not return promptly")
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !alive(pid) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("descendant %d still running", pid)
}

func TestContextCancelReportsShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	r := Run(ctx, sh("sleep 30"), os.Environ(), t.TempDir(), 30*time.Second, 4096)
	if r.Err != "shutdown" {
		t.Fatalf("%+v", r)
	}
}

func TestMissingBinaryIsReported(t *testing.T) {
	r := Run(context.Background(), []string{"/nonexistent/cli"}, nil, t.TempDir(), time.Second, 4096)
	if !strings.Contains(r.Err, "Cannot start") {
		t.Fatalf("%+v", r)
	}
}

func TestInteractiveLoginCanBeFedAndKilled(t *testing.T) {
	it, err := Start(sh(`echo "visit https://x.test"; read code; echo "got $code"`), os.Environ(), t.TempDir(), 4096)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if !strings.Contains(it.Output(), "https://x.test") {
		t.Fatalf("output=%q", it.Output())
	}
	if err := it.WriteLine("1234"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-it.Done:
	case <-time.After(3 * time.Second):
		t.Fatal("did not finish")
	}
	if !strings.Contains(it.Output(), "got 1234") {
		t.Fatalf("output=%q", it.Output())
	}
}

// alive is false for a vanished or zombie process; a reaped-by-nobody zombie
// has been killed already.
func alive(pid int) bool {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	s := string(raw)
	return s[strings.LastIndexByte(s, ')')+2] != 'Z'
}
