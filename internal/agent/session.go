package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Woitzi/hearthguard/internal/i18n"
	"github.com/Woitzi/hearthguard/internal/protocol"
)

// Session path: a second Unix socket that belongs to the managed
// account. Through it the child can see the time left and ask for more – nothing else.
// Rules, locks and the control socket stay out of reach: whoever asks still needs a parent
// to say yes.

// SessionSocket is outside of /run/hearthguard, which only root may enter.
const SessionSocket = "/run/hearthguard-session/agent.sock"

const (
	maxSessionRequest = 1 << 10
	sessionConns      = 4                // at the same time; more have to wait
	askAgain          = 10 * time.Minute // at the earliest after the last question
)

// SessionStatus is what the child gets to see.
type SessionStatus struct {
	Error string `json:"error,omitempty"`
	// Rules: time rules apply right now (false = emergency off, office, not set up).
	Rules     bool   `json:"rules"`
	Remaining int    `json:"remaining"` // seconds
	Used      int    `json:"used"`
	Allowed   int    `json:"allowed"`
	From      string `json:"from,omitempty"`
	Until     string `json:"until,omitempty"`
	// Ask: today's last question; AskFrom: when the next one is possible.
	Ask     *protocol.Ask `json:"ask,omitempty"`
	AskFrom *time.Time    `json:"ask_from,omitempty"`
}

// SessionRequest: minutes the child asks for (0 = only show the state).
type SessionRequest struct {
	Ask int `json:"ask"`
}

// ListenSession opens the socket for the managed account. The folder belongs to root, so
// the child cannot put a socket of its own there.
func (a *Agent) ListenSession(path string) (net.Listener, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o755); err != nil { // whatever the umask says
		return nil, err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	err = os.Chmod(path, 0o600)
	if err == nil && os.Geteuid() == 0 {
		err = os.Chown(path, int(a.uid), -1)
	}
	if err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// Session is the child's side ("hearthguard-agent time" and "ask"): it sends a request to
// the running agent.
func Session(req SessionRequest, socket string) (SessionStatus, error) {
	var st SessionStatus
	conn, err := net.DialTimeout("unix", socket, connTimeout)
	if errors.Is(err, os.ErrPermission) {
		return st, errors.New(i18n.T("Hearthguard does not manage this account."))
	} else if err != nil {
		return st, fmt.Errorf(i18n.T("agent not running? %w"), err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(connTimeout))
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return st, err
	}
	if err := json.NewDecoder(io.LimitReader(conn, maxRequest)).Decode(&st); err != nil {
		return st, fmt.Errorf(i18n.T("cannot read the agent's answer: %w"), err)
	}
	if st.Error != "" {
		return st, errors.New(st.Error)
	}
	return st, nil
}

// Text: the state in words, for the child.
func (st SessionStatus) Text() string {
	if !st.Rules {
		return i18n.T("There is no time limit right now.")
	}
	lines := []string{fmt.Sprintf(i18n.T("%d min left today."), st.Remaining/60)}
	if st.Until != "" {
		lines = append(lines, fmt.Sprintf(i18n.T("The PC is allowed from %s to %s."), st.From, st.Until))
	}
	if ask := st.Ask; ask != nil {
		switch ask.Answer {
		case "":
			lines = append(lines, fmt.Sprintf(i18n.T("You have asked for %d more minutes – no answer yet."), ask.Minutes))
		case "yes":
			lines = append(lines, fmt.Sprintf(i18n.T("You got %d more minutes."), ask.Minutes))
		default:
			lines = append(lines, i18n.T("Your parents said no to more time."))
		}
	}
	return strings.Join(lines, "\n")
}

// ServeSession answers the child until ctx ends.
func (a *Agent) ServeSession(ctx context.Context, ln net.Listener) {
	go func() { <-ctx.Done(); ln.Close() }()
	free := make(chan struct{}, sessionConns)
	for {
		free <- struct{}{}
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("Session socket: %v", err)
			}
			return
		}
		go func() {
			defer func() { conn.Close(); <-free }()
			conn.SetDeadline(time.Now().Add(connTimeout))
			var req SessionRequest
			if err := json.NewDecoder(io.LimitReader(conn, maxSessionRequest)).Decode(&req); err != nil {
				json.NewEncoder(conn).Encode(SessionStatus{Error: i18n.T("invalid command: ") + err.Error()})
				return
			}
			json.NewEncoder(conn).Encode(a.HandleSession(req))
		}()
	}
}

// HandleSession notes a question and answers with the time left.
func (a *Agent) HandleSession(req SessionRequest) SessionStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.Now()
	a.measure(now)
	local := a.clock(now)
	today := protocol.Day(local)
	st := SessionStatus{Rules: a.restricted() && !a.st.Rules.Office}
	if !st.Rules {
		return st
	}
	if req.Ask != 0 {
		switch last := a.todaysAsk(local); {
		case req.Ask < 5 || req.Ask > 120:
			st.Error = i18n.T("you can ask for 5 to 120 minutes")
		case last != nil && (last.Answer == "" || local.Before(last.At.Add(askAgain))):
			st.Error = i18n.T("you have already asked – wait for the answer, and at least 10 minutes")
		default:
			a.st.Ask = &protocol.Ask{At: local.UTC().Truncate(time.Second), Minutes: req.Ask}
			log.Printf("%s asks for %d more minutes", a.Cfg.User, req.Ask)
		}
	}
	st.Remaining, st.Used = a.remaining(local), a.used(today)
	st.Allowed = max(a.st.Rules.LimitSeconds+a.st.Bonus[today], 0)
	st.From, st.Until = a.st.Rules.From, a.st.Rules.Until
	if ask := a.todaysAsk(local); ask != nil {
		copied, from := *ask, ask.At.Add(askAgain)
		st.Ask, st.AskFrom = &copied, &from
	}
	a.save(false)
	return st
}

// todaysAsk: the last question, unless it is from another day.
func (a *Agent) todaysAsk(local time.Time) *protocol.Ask {
	if a.st.Ask == nil || protocol.Day(a.st.Ask.At.In(a.loc)) != protocol.Day(local) {
		return nil
	}
	return a.st.Ask
}

// openAsk: a question still waiting for an answer, for the main app.
func (a *Agent) openAsk(now time.Time) *protocol.Ask {
	if ask := a.todaysAsk(a.clock(now)); ask != nil && ask.Answer == "" && a.restricted() && !a.st.Rules.Office {
		copied := *ask
		return &copied
	}
	return nil
}

// answerAsk: the parent has decided. Extra time itself arrives as a bonus.
func (a *Agent) answerAsk(ans *protocol.AskAnswer) {
	ask := a.st.Ask
	if ask == nil || ask.Answer != "" || !ask.At.Equal(ans.At) {
		return // answered already, perhaps by another parent
	}
	next := *ask
	if next.Answer = "no"; ans.Granted {
		next.Answer = "yes"
	}
	a.st.Ask = &next
	if ans.Granted {
		a.notify(i18n.T("You get more time"), i18n.T("Your parents said yes."))
	} else {
		a.notify(i18n.T("Not this time"), i18n.T("Your parents said no to more time."))
	}
}

// removeSession is part of Uninstall.
func removeSession(path func(string) string) error {
	return os.RemoveAll(filepath.Dir(path(SessionSocket)))
}
