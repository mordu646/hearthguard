package parent

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Woitzi/hearthguard/internal/agent"
	"github.com/Woitzi/hearthguard/internal/agent/agenttest"
)

// The child asks for more time: "yes" gives it exactly once, "no" gives nothing.
func TestAnswerAsk(t *testing.T) {
	ctx := context.Background()
	clk := agenttest.NewClock(at("15:00"))
	a, _ := newAgent(t, "pc", clk)
	h, _ := Open(filepath.Join(t.TempDir(), "h.json"), time.Local, newNet(t, map[string]*agent.Agent{"pc": a}))
	h.Now = clk.Now
	mia, _ := h.AddChild("Mia", 60)
	if err := h.AddDevice(ctx, "pc", mia); err != nil {
		t.Fatal(err)
	}
	if h.AnswerAsk(ctx, "pc", true) == nil {
		t.Error("answered without a question")
	}
	a.HandleSession(agent.SessionRequest{Ask: 15})
	h.SyncAll(ctx)
	if ask := h.Children()[0].Devices[0].Status.Ask; ask == nil || ask.Minutes != 15 {
		t.Fatalf("question not shown: %+v", ask)
	}
	if err := h.AnswerAsk(ctx, "pc", true); err != nil {
		t.Fatal(err)
	}
	if h.AnswerAsk(ctx, "pc", true) == nil {
		t.Error("answered twice")
	}
	c := h.Children()[0]
	if c.LimitToday != 75*60 || a.RemainingNow() != 75*60 || c.Devices[0].Status.Ask != nil {
		t.Fatalf("after yes: limit %d, left %d, %+v", c.LimitToday, a.RemainingNow(), c.Devices[0].Status.Ask)
	}
	clk.Add(11 * time.Minute)
	a.HandleSession(agent.SessionRequest{Ask: 15})
	if err := h.AnswerAsk(ctx, "pc", false); err != nil {
		t.Fatal(err)
	}
	if c := h.Children()[0]; c.LimitToday != 75*60 || c.Devices[0].Status.Ask != nil {
		t.Fatalf("after no: %+v", c)
	}
	if st := a.HandleSession(agent.SessionRequest{}); st.Ask == nil || st.Ask.Answer != "no" {
		t.Errorf("the child does not see the answer: %+v", st.Ask)
	}
}
