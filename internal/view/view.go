// Package view prepares the household for display: texts, states, notifications. Pure Go
// (no Qt), so it can be tested.
package view

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/Woitzi/hearthguard/internal/i18n"
	"github.com/Woitzi/hearthguard/internal/parent"
	"github.com/Woitzi/hearthguard/internal/protocol"
)

// Kind: type of state (colors the display).
type Kind int

const (
	OK      Kind = iota // time left
	Low                 // at most 15 minutes left
	Blocked             // locked, outside the allowed hours or used up
)

// Color: display color (readable on light and dark backgrounds).
func (k Kind) Color() string {
	switch k {
	case Low:
		return "#ef6c00"
	case Blocked:
		return "#c62828"
	}
	return "#2e7d32"
}

type ChildState struct {
	Headline          string // e.g. "35 min left"
	Detail            string // limit and time window
	Kind              Kind
	UsedMin, LimitMin int
	Games             string // "Today: Dota 2 40 min, …" or ""
}

func Child(v parent.ChildView) ChildState {
	if v.Rules.Office {
		return ChildState{Headline: i18n.T("Office"), Detail: i18n.T("no time rules, usage times are not recorded")}
	}
	s := ChildState{UsedMin: v.UsedToday / 60, LimitMin: v.LimitToday / 60}
	switch {
	case v.Blocked:
		s.Headline, s.Kind = i18n.T("Locked for today"), Blocked
	case v.OutsideWindow:
		s.Headline, s.Kind = i18n.T("Outside allowed hours"), Blocked
	case v.Remaining == 0:
		s.Headline, s.Kind = i18n.T("Time used up"), Blocked
	default:
		s.Headline = fmt.Sprintf(i18n.T("%s left"), Duration(v.Remaining))
		if v.Remaining <= 15*60 {
			s.Kind = Low
		}
	}
	s.Detail = fmt.Sprintf(i18n.T("%d of %d min used · limit %d min"), s.UsedMin, s.LimitMin, v.Rules.LimitSeconds/60)
	if extra := (v.LimitToday - v.Rules.LimitSeconds) / 60; extra != 0 {
		s.Detail += fmt.Sprintf(i18n.T(" (%+d today)"), extra)
	}
	if v.Rules.From != "" {
		s.Detail += fmt.Sprintf(i18n.T(" · allowed %s–%s"), v.Rules.From, v.Rules.Until)
	}
	if len(v.Games) > 0 {
		names := slices.SortedFunc(maps.Keys(v.Games), func(a, b string) int { return v.Games[b] - v.Games[a] })
		var parts []string
		for _, n := range names {
			parts = append(parts, fmt.Sprintf("%s %s", n, Duration(v.Games[n])))
		}
		s.Games = i18n.T("Played today: ") + strings.Join(parts, ", ")
	}
	return s
}

// Duration: "1 h 5 min" or "35 min" (rounded down to minutes).
func Duration(sec int) string {
	m := sec / 60
	if m >= 60 {
		return fmt.Sprintf(i18n.T("%d h %d min"), m/60, m%60)
	}
	return fmt.Sprintf(i18n.T("%d min"), m)
}

type DeviceState struct {
	Line     string // "playing Dota 2", "not reachable (last seen …)"
	Error    string // error message if not reachable
	Online   bool
	Warning  string // e.g. the managed account is an administrator
	Shutdown string // "Shuts down at 20:15", "Restarts at 20:15" or ""
	Ask      string // "Asks for 15 more minutes" or ""
	Info     string // "Bazzite 45 · 120 of 476 GB free · …" or ""
}

// Device describes a device.
func Device(d parent.DeviceView, loc *time.Location) DeviceState {
	var s DeviceState
	switch {
	case d.Err != "":
		s.Line, s.Error = i18n.T("not reachable"), d.Err
		if !d.LastSeen.IsZero() {
			s.Line += i18n.T(" (last seen ") + d.LastSeen.In(loc).Format(i18n.T("Jan 2 15:04")) + ")"
		}
	case d.Status == nil:
		s.Line = i18n.T("not queried yet")
	case d.Game != "":
		s.Line, s.Online = i18n.T("playing ")+d.Game, true
	case d.Status.Active:
		s.Line, s.Online = i18n.T("logged in"), true
	default:
		s.Line, s.Online = i18n.T("on, nobody logged in"), true
	}
	if d.Status != nil {
		s.Info = info(d.Status.Info)
	}
	if ask := openAsk(d); ask != nil {
		s.Ask = fmt.Sprintf(i18n.T("Asks for %d more minutes"), ask.Minutes)
	}
	if d.Status != nil && d.Status.EmergencyOff {
		s.Warning = i18n.T("EMERGENCY OFF is active – no rules apply on this PC.")
	} else if strings.HasPrefix(d.Version, "0.5.") || strings.HasPrefix(d.Version, "0.6.") {
		// their program-start lock can deadlock and block every program start
		s.Warning = fmt.Sprintf(i18n.T("Agent %s can freeze this PC – run \"Set up PC\" again to update it."), d.Version)
	} else if d.Status != nil && d.Status.ChildIsAdmin {
		s.Warning = i18n.T("The account is an administrator. Admins are never locked, so no rules apply here.")
	} else if d.Status != nil && d.Status.PeerError != "" {
		s.Warning = i18n.T("Sync with the child's other PCs is failing: ") + d.Status.PeerError
	} else if d.PeerWarning != "" {
		s.Warning = i18n.T("Sync problem: ") + d.PeerWarning
	}
	if d.ShutdownAt != nil {
		s.Shutdown = i18n.T("Shuts down at ")
		if d.Restart {
			s.Shutdown = i18n.T("Restarts at ")
		}
		s.Shutdown += d.ShutdownAt.In(loc).Format("15:04")
	}
	return s
}

// openAsk: the child's unanswered question, if the device is reachable.
func openAsk(d parent.DeviceView) *protocol.Ask {
	if d.Status == nil || d.Err != "" {
		return nil
	}
	return d.Status.Ask
}

// info: overview of the PC in one line.
func info(i *protocol.SysInfo) string {
	if i == nil {
		return ""
	}
	var parts []string
	if i.OS != "" {
		parts = append(parts, i.OS)
	}
	if i.DiskTotal > 0 {
		parts = append(parts, fmt.Sprintf(i18n.T("%d of %d GB free"), i.DiskFree/1e9, i.DiskTotal/1e9))
	}
	switch h := i.UptimeSeconds / 3600; {
	case h >= 48:
		parts = append(parts, fmt.Sprintf(i18n.T("running for %d days"), h/24))
	case i.UptimeSeconds > 0:
		parts = append(parts, fmt.Sprintf(i18n.T("running for %d h"), h))
	}
	if i.RebootNeeded {
		parts = append(parts, i18n.T("⟳ restart needed (update installed)"))
	}
	return strings.Join(parts, " · ")
}

// Layout: identifies the children and devices. If it changes, the display is rebuilt;
// otherwise only texts are refreshed (open drop-down lists then stay open).
func Layout(children []parent.ChildView) string {
	var b strings.Builder
	for _, c := range children {
		b.WriteString(c.ID + "(")
		for _, d := range c.Devices {
			b.WriteString(d.ID + ",")
		}
		b.WriteString(")")
	}
	return b.String()
}

// Tooltip: short overview for the system tray icon.
func Tooltip(children []parent.ChildView) string {
	if len(children) == 0 {
		return i18n.T("Hearthguard – no children added yet")
	}
	lines := []string{"Hearthguard"}
	for _, c := range children {
		lines = append(lines, c.Name+": "+Child(c).Headline)
	}
	return strings.Join(lines, "\n")
}

// Notice: notification for the parents.
type Notice struct{ Title, Text string }

// Merge combines several notifications into one (the system tray usually shows only the
// last one).
func Merge(n []Notice) (Notice, bool) {
	switch len(n) {
	case 0:
		return Notice{}, false
	case 1:
		return n[0], true
	}
	texts := make([]string, len(n))
	for i, x := range n {
		texts[i] = x.Text
	}
	return Notice{"Hearthguard", strings.Join(texts, "\n")}, true
}

// Notices compares two states and reports what is new: time used up, device no longer
// reachable (it was reachable before), the child asks for more time.
func Notices(prev, cur []parent.ChildView) []Notice {
	before := map[string]parent.ChildView{}
	devBefore := map[string]parent.DeviceView{}
	for _, c := range prev {
		before[c.ID] = c
		for _, d := range c.Devices {
			devBefore[d.ID] = d
		}
	}
	var out []Notice
	for _, c := range cur {
		p, ok := before[c.ID]
		if ok && p.Remaining > 0 && c.Remaining == 0 && !c.Blocked && !c.OutsideWindow {
			out = append(out, Notice{i18n.T("Time is up"), c.Name + i18n.T(" has used up today's screen time.")})
		}
		for _, d := range c.Devices {
			if ask := openAsk(d); ask != nil {
				if p := devBefore[d.ID].Status; p == nil || p.Ask == nil || !p.Ask.At.Equal(ask.At) {
					out = append(out, Notice{i18n.T("More time?"), fmt.Sprintf(i18n.T("%s asks for %d more minutes."), c.Name, ask.Minutes)})
				}
			}
			if p, ok := devBefore[d.ID]; ok && p.Err == "" && p.Status != nil && d.Err != "" {
				out = append(out, Notice{i18n.T("Device not reachable"), d.Name + " (" + c.Name + i18n.T(") is not responding. ") +
					i18n.T("The rules still apply there; is it switched off or disconnected?")})
			}
		}
	}
	return out
}

// LoadBar: one line of the load display.
type LoadBar struct {
	Label   string
	Percent int    // 0–100
	Text    string // e.g. "6.1 of 16 GB"
}

// Loads: load display (empty if unknown). Values that cannot be measured (graphics card
// without an interface) are left out.
func Loads(l *protocol.Load) []LoadBar {
	if l == nil {
		return nil
	}
	pct := func(used, total uint64) int {
		if total == 0 {
			return 0
		}
		return int(used * 100 / total)
	}
	var out []LoadBar
	for _, b := range []struct {
		label string
		v     float64
	}{{i18n.T("CPU"), l.CPU}, {i18n.T("Graphics card"), l.GPU}} {
		if b.v >= 0 {
			p := int(math.Round(b.v))
			out = append(out, LoadBar{b.label, p, fmt.Sprintf("%d %%", p)})
		}
	}
	if l.MemTotal > 0 {
		out = append(out, LoadBar{i18n.T("Memory"), pct(l.MemUsed, l.MemTotal), gb(l.MemUsed, l.MemTotal)})
	}
	if l.VRAMTotal > 0 {
		out = append(out, LoadBar{i18n.T("Video memory"), pct(l.VRAMUsed, l.VRAMTotal), gb(l.VRAMUsed, l.VRAMTotal)})
	}
	return out
}

// Storage: bar for the system drive (nil if unknown). Its values come with every status, not
// with the load.
func Storage(i *protocol.SysInfo) []LoadBar {
	if i == nil || i.DiskTotal == 0 {
		return nil
	}
	used := i.DiskTotal - min(i.DiskFree, i.DiskTotal)
	return []LoadBar{{i18n.T("Storage"), int(used * 100 / i.DiskTotal),
		fmt.Sprintf(i18n.T("%d of %d GB used"), used/1e9, i.DiskTotal/1e9)}}
}

func gb(used, total uint64) string {
	f := func(b uint64) string {
		s := fmt.Sprintf("%.1f", float64(b)/(1<<30))
		if i18n.Lang() == "de" {
			s = strings.Replace(s, ".", ",", 1)
		}
		return s
	}
	return f(used) + i18n.T(" of ") + f(total) + " GB"
}

// LoadLine: load in a single line (command line).
func LoadLine(l *protocol.Load) string {
	var parts []string
	for _, b := range Loads(l) {
		parts = append(parts, b.Label+" "+b.Text)
	}
	return strings.Join(parts, " · ")
}
