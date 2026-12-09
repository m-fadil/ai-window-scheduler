package engine

import (
	"errors"
	"regexp"
	"sync"
	"time"

	"awsched/internal/runner"
)

const loginLifetime = 15 * time.Minute

var ansi = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(\x07|\x1b\\\\)")

type loginSession struct {
	it    *runner.Interactive
	timer *time.Timer
}

// Logins tracks one native login flow per account (device code or URL
// shown to the operator, optional code typed back).
type Logins struct {
	mu sync.Mutex
	m  map[string]*loginSession
}

func NewLogins() *Logins { return &Logins{m: map[string]*loginSession{}} }

// Start launches a login CLI, replacing any session for the account.
func (l *Logins) Start(id string, argv, env []string, dir string) error {
	it, err := runner.Start(argv, env, dir, 64*1024)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cancelLocked(id)
	s := &loginSession{it: it}
	s.timer = time.AfterFunc(loginLifetime, func() { l.Cancel(id) })
	l.m[id] = s
	return nil
}

// Status returns the ANSI-free output so far and whether the flow is over.
func (l *Logins) Status(id string) (output string, active bool, exit string, found bool) {
	l.mu.Lock()
	s := l.m[id]
	l.mu.Unlock()
	if s == nil {
		return "", false, "", false
	}
	msg, done := s.it.Exit()
	return ansi.ReplaceAllString(s.it.Output(), ""), !done, msg, true
}

// Send writes one line (for example a pasted authorization code).
func (l *Logins) Send(id, line string) error {
	l.mu.Lock()
	s := l.m[id]
	l.mu.Unlock()
	if s == nil {
		return errors.New("no login in progress")
	}
	return s.it.WriteLine(line)
}

// Cancel kills and forgets the session.
func (l *Logins) Cancel(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cancelLocked(id)
}

func (l *Logins) cancelLocked(id string) {
	if s := l.m[id]; s != nil {
		s.timer.Stop()
		s.it.Kill()
		delete(l.m, id)
	}
}
