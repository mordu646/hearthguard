// Package parent is the core of the main app: it manages the household (children,
// devices, rules) and distributes it to the managed PCs over SSH. The Qt interface and the
// command-line program both use this core.
package parent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Woitzi/hearthguard/internal/i18n"
	"github.com/Woitzi/hearthguard/internal/protocol"
)

const callTimeout = 15 * time.Second

type Child struct {
	ID    string              `json:"id"`
	Name  string              `json:"name"`
	Rules protocol.ChildRules `json:"rules"`
	// Bonus: extra seconds per day; BlockedDay: locked on that day.
	Bonus      map[string]int `json:"bonus"`
	BlockedDay string         `json:"blocked_day,omitempty"`
	// Key: key for the direct sync between the child's PCs (created at the first sync;
	// household.json is readable only by the parent user).
	Key []byte `json:"key,omitempty"`
}

type Device struct {
	ID      string   `json:"id"`              // device ID of the agent (from the first contact)
	Name    string   `json:"name"`            // display name
	Host    string   `json:"host"`            // SSH target: name or IP (the account is always root)
	Admin   string   `json:"admin,omitempty"` // admin account on the PC (for the console)
	ChildID string   `json:"child_id"`
	Version string   `json:"version,omitempty"` // last reported agent version
	Addrs   []string `json:"addrs,omitempty"`   // IPs reported by the device (for syncing)
	// Totals: last fetched totals per day – for the history and for the child's other
	// devices while this one is not reachable.
	Totals map[string]int            `json:"totals"`
	Games  map[string]map[string]int `json:"games,omitempty"` // day → AppID → seconds
	// ShutdownAt: scheduled shutdown (sent with every sync until the device reports it as
	// done).
	ShutdownAt *time.Time `json:"shutdown_at,omitempty"`
	Restart    bool       `json:"restart,omitempty"` // ShutdownAt is a restart
	LastSeen   time.Time  `json:"last_seen"`         // last successful contact
}

// live: last state and last error of a device (in memory only). The load comes separately
// (only from Poll) and has its own lifetime.
type live struct {
	status *protocol.Status
	err    string
	load   *protocol.Load
	noLoad bool // the agent does not know about load – stop asking
}

type data struct {
	Children []*Child  `json:"children"`
	Devices  []*Device `json:"devices"`
	// GameNames: Steam AppID → name (cache)
	GameNames map[string]string `json:"game_names"`
	Seq       int64             `json:"seq"` // last command number assigned
}

// Transport sends a command to a device (real: ssh; in tests: directly).
type Transport interface {
	Call(ctx context.Context, host string, req protocol.Request) (protocol.Status, error)
}

// Household holds the state of the main app (file household.json).
type Household struct {
	Path string
	Loc  *time.Location // time zone of the household (IANA, sent to the agents)
	T    Transport
	Now  func() time.Time

	// GameLookup: game name for a Steam AppID (nil = ask the Steam store).
	GameLookup func(appID string) (string, error)

	mu        sync.Mutex
	d         data
	loadedMod time.Time // modification time of the file as last read
	live      map[string]live
	lookedUp  map[string]time.Time // AppID → last attempt
}

func Open(path string, loc *time.Location, t Transport) (*Household, error) {
	h := &Household{Path: path, Loc: loc, T: t, Now: time.Now, live: map[string]live{}, lookedUp: map[string]time.Time{}}
	return h, h.load()
}

func (h *Household) today() (time.Time, string) {
	now := h.Now().In(h.Loc)
	return now, protocol.Day(now)
}

// ── Queries (copies, so that the interface cannot change anything by accident)
// ──

// ChildView: everything the interface shows about a child (copies – the interface may
// read them while a sync runs in the background).
type ChildView struct {
	Child
	UsedToday  int
	LimitToday int // limit + today's extra time
	Remaining  int
	Blocked    bool
	// OutsideWindow: currently outside the allowed time window
	OutsideWindow bool
	Devices       []DeviceView
	Games         map[string]int // today: game name → seconds
}

type DeviceView struct {
	Device
	Status *protocol.Status // last state (nil = not reached yet since the program started)
	Err    string           // last error
	// PeerWarning: both devices are reachable, but this one does not hear the other
	PeerWarning string
	Game        string // name of the game running right now ("" = none)
}

func (h *Household) Children() []ChildView {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.refresh()
	now, day := h.today()
	var out []ChildView
	for _, c := range h.d.Children {
		v := ChildView{Child: *c, Blocked: c.BlockedDay == day, Games: map[string]int{},
			LimitToday: c.Rules.LimitSeconds + c.Bonus[day]}
		v.Bonus = maps.Clone(c.Bonus)
		v.Key = nil // secret – stays in the core
		devs := h.devicesOf(c.ID)
		for _, d := range devs {
			v.UsedToday += d.Totals[day]
			for app, sec := range d.Games[day] {
				v.Games[h.gameName(app)] += sec
			}
			dv := DeviceView{Device: *d, Err: h.live[d.ID].err}
			dv.Totals = maps.Clone(d.Totals)
			dv.Games = map[string]map[string]int{}
			for day, g := range d.Games {
				dv.Games[day] = maps.Clone(g)
			}
			if st := h.live[d.ID].status; st != nil {
				cp := *st
				cp.Load = h.live[d.ID].load
				dv.Status = &cp
				if st.GameAppID != "" {
					dv.Game = h.gameName(st.GameAppID)
				}
				if !c.Rules.Office {
					dv.PeerWarning = h.peerWarning(d, devs, now)
				}
			}
			v.Devices = append(v.Devices, dv)
		}
		v.Remaining = protocol.Remaining(c.Rules, c.Bonus[day], v.Blocked, v.UsedToday, now)
		v.OutsideWindow = protocol.WindowRemaining(c.Rules.From, c.Rules.Until, now) == 0
		out = append(out, v)
	}
	return out
}

// peerWarning: if d and another device of the child are reachable right now, d must have
// been receiving its reports for a few minutes – otherwise the direct sync is failing
// (firewall, separate Wi-Fi, old agent).
func (h *Household) peerWarning(d *Device, devs []*Device, now time.Time) string {
	st := h.live[d.ID].status
	if st == nil || h.live[d.ID].err != "" {
		return ""
	}
	var deaf []string
	for _, o := range devs {
		if o == d || h.live[o.ID].status == nil || h.live[o.ID].err != "" {
			continue
		}
		last := st.PeerSeen[o.ID]
		if st.PeerSince.After(last) {
			last = st.PeerSince
		}
		if !last.IsZero() && now.Sub(last) > 3*time.Minute {
			deaf = append(deaf, o.Name)
		}
	}
	if len(deaf) == 0 {
		return ""
	}
	return i18n.T("receives nothing from ") + strings.Join(deaf, ", ") + i18n.T(" – check the firewall (UDP 47474) or network")
}

func (h *Household) child(id string) *Child {
	for _, c := range h.d.Children {
		if c.ID == id {
			return c
		}
	}
	return nil
}

func (h *Household) device(id string) *Device {
	for _, d := range h.d.Devices {
		if d.ID == id {
			return d
		}
	}
	return nil
}

func (h *Household) devicesOf(childID string) []*Device {
	var out []*Device
	for _, d := range h.d.Devices {
		if d.ChildID == childID {
			out = append(out, d)
		}
	}
	return out
}

var ErrNotFound = errors.New(i18n.T("not found"))

// ── Changes ──

func (h *Household) AddChild(name string, limitMin int) (string, error) {
	return h.addGroup(name, protocol.ChildRules{LimitSeconds: limitMin * 60})
}

// AddOffice adds an office group: PCs without time rules and without usage times.
func (h *Household) AddOffice(name string) (string, error) {
	return h.addGroup(name, protocol.ChildRules{Office: true, LimitSeconds: 24 * 60 * 60})
}

func (h *Household) addGroup(name string, rules protocol.ChildRules) (string, error) {
	name = cleanName(name)
	if name == "" {
		return "", errors.New(i18n.T("name missing"))
	}
	c := &Child{ID: protocol.NewID(6), Name: name, Rules: rules, Bonus: map[string]int{}}
	return c.ID, h.change(func() error { h.d.Children = append(h.d.Children, c); return nil })
}

// SetRules: daily limit in minutes and time window ("HH:MM", both empty = all day).
func (h *Household) SetRules(ctx context.Context, childID string, limitMin int, from, until string) error {
	if limitMin < 0 || limitMin > 24*60 {
		return errors.New(i18n.T("limit must be between 0 and 1440 minutes"))
	}
	_, okF := protocol.ParseHM(from)
	_, okU := protocol.ParseHM(until)
	if (from == "") != (until == "") || (from != "" && (!okF || !okU)) {
		return errors.New(i18n.T("time window: give both times as HH:MM or leave both empty"))
	}
	return h.withTimeRules(ctx, childID, func(c *Child) {
		c.Rules.LimitSeconds, c.Rules.From, c.Rules.Until = limitMin*60, from, until
	})
}

// AddTime gives (or, with negative minutes, takes) time for today. Giving time lifts
// "Lock now".
func (h *Household) AddTime(ctx context.Context, childID string, minutes int) error {
	_, day := h.today()
	return h.withTimeRules(ctx, childID, func(c *Child) {
		c.Bonus[day] += minutes * 60
		if minutes > 0 {
			c.BlockedDay = ""
		}
	})
}

// Block locks for the rest of the day (the child is logged out immediately); Unblock
// lifts that.
func (h *Household) Block(ctx context.Context, childID string) error {
	_, day := h.today()
	return h.withTimeRules(ctx, childID, func(c *Child) { c.BlockedDay = day })
}

func (h *Household) Unblock(ctx context.Context, childID string) error {
	return h.withChild(ctx, childID, func(c *Child) error { c.BlockedDay = ""; return nil })
}

func (h *Household) RemoveChild(childID string) error {
	return h.change(func() error {
		if h.child(childID) == nil {
			return ErrNotFound
		}
		if len(h.devicesOf(childID)) > 0 {
			return errors.New(i18n.T("remove the devices of this entry first"))
		}
		h.d.Children = slices.DeleteFunc(h.d.Children, func(c *Child) bool { return c.ID == childID })
		return nil
	})
}

// withChild changes a child, saves, and sends the new rules to its devices right away. An
// error after that means: saved, but not (yet) delivered to all devices – the next
// round catches up.
func (h *Household) withChild(ctx context.Context, id string, fn func(*Child) error) error {
	err := h.change(func() error {
		c := h.child(id)
		if c == nil {
			return ErrNotFound
		}
		return fn(c)
	})
	if err != nil {
		return err
	}
	return h.SyncChild(ctx, id)
}

// withTimeRules is withChild for time rules, which office groups do not have.
func (h *Household) withTimeRules(ctx context.Context, id string, fn func(*Child)) error {
	return h.withChild(ctx, id, func(c *Child) error {
		if c.Rules.Office {
			return errors.New(i18n.T("office groups have no time rules"))
		}
		fn(c)
		return nil
	})
}

// AddDevice registers a device that has been set up: ask over SSH once who it is (device
// ID), then assign it to the child and send the rules.
func (h *Household) AddDevice(ctx context.Context, host, childID string) error {
	host = strings.TrimSpace(host)
	if host == "" || strings.HasPrefix(host, "-") || strings.ContainsAny(host, " \t\n") {
		return errors.New(i18n.T("invalid address"))
	}
	h.mu.Lock()
	h.refresh()
	c := h.child(childID)
	ok, office := c != nil, c != nil && c.Rules.Office
	h.mu.Unlock()
	if !ok {
		return ErrNotFound
	}
	st, err := h.call(ctx, host, protocol.Request{})
	if err != nil {
		return err
	}
	if st.DeviceID == "" {
		return errors.New(i18n.T("device did not report an ID"))
	}
	if office && olderThan(st.Version, 0, 9) {
		return fmt.Errorf(i18n.T("agent %s would record usage times – update it first with \"Set up PC\""), st.Version)
	}
	oldChild := ""
	err = h.change(func() error {
		if h.child(childID) == nil {
			return ErrNotFound
		}
		if d := h.device(st.DeviceID); d != nil {
			// newly assigned or new address
			oldChild, d.Host, d.ChildID, d.Version = d.ChildID, host, childID, st.Version
			if c := h.child(oldChild); c != nil && oldChild != childID {
				c.Key = nil // new key for the previous child
			}
			if office { // forget usage times recorded before
				d.Totals, d.Games = map[string]int{}, map[string]map[string]int{}
			}
			return nil
		}
		// FindDevice resolves identical names (every Bazzite PC is called "bazzite") by
		// address
		h.d.Devices = append(h.d.Devices, &Device{ID: st.DeviceID, Name: cleanName(cmp.Or(st.Hostname, host)),
			Host: host, ChildID: childID, Version: st.Version, Totals: map[string]int{}, Games: map[string]map[string]int{}})
		return nil
	})
	if err != nil {
		return err
	}
	err = h.SyncChild(ctx, childID)
	if oldChild != "" && oldChild != childID {
		// the previous child's other devices forget its time
		err = errors.Join(err, h.SyncChild(ctx, oldChild))
	}
	if err != nil {
		return fmt.Errorf("%w – %w", ErrPartlySynced, err)
	}
	return nil
}

// ErrPartlySynced: the device is assigned, but not all of the child's devices were
// reachable (they get the state at the next sync).
var ErrPartlySynced = errors.New(i18n.T("device assigned, but not all devices were reachable"))

// RemoveDevice releases the device (the agent forgets the rules, the account is unlocked)
// and removes it. If it is not reachable, it stays registered – except with force (the
// agent there may then keep locking until it is uninstalled).
func (h *Household) RemoveDevice(ctx context.Context, id string, force bool) error {
	// Take a command number and unregister in the same step: a simultaneous sync (e.g. by
	// the app in the background) then sends nothing more to the device.
	var removed *Device
	var seq int64
	err := h.change(func() error {
		i := slices.IndexFunc(h.d.Devices, func(d *Device) bool { return d.ID == id })
		if i < 0 {
			return ErrNotFound
		}
		removed, seq = h.d.Devices[i], h.nextSeq(h.Now())
		if c := h.child(removed.ChildID); c != nil {
			c.Key = nil // new key: the removed device knows the old one
		}
		h.d.Devices = slices.Delete(h.d.Devices, i, i+1)
		return nil
	})
	if err != nil {
		return err
	}
	if _, err := h.call(ctx, removed.Host, protocol.Request{Seq: seq, DeviceID: id, Release: true}); err != nil && !force {
		// register it again (a later release needs a new number anyway)
		h.change(func() error {
			if h.device(id) == nil {
				h.d.Devices = append(h.d.Devices, removed)
			}
			return nil
		})
		return fmt.Errorf(i18n.T("device not reachable, not removed (use force to remove it anyway): %w"), err)
	}
	return h.SyncChild(ctx, removed.ChildID) // other devices forget its time
}

// UninstallDevice removes Hearthguard completely from the managed PC. The device is
// unregistered only after the confirmation; a sync in between does no harm (from then on
// the agent accepts no more rules).
func (h *Household) UninstallDevice(ctx context.Context, id string) error {
	childID, err := h.uninstall(ctx, id)
	if err != nil {
		return err
	}
	// The other devices forget its time. If one is not reachable, the next sync catches
	// up – it is uninstalled either way.
	h.SyncChild(ctx, childID)
	return nil
}

// UninstallAll removes Hearthguard from all managed PCs. The error names the devices where
// it failed – they stay registered.
func (h *Household) UninstallAll(ctx context.Context) error {
	h.mu.Lock()
	h.refresh()
	var ids, names []string
	for _, d := range h.d.Devices {
		ids, names = append(ids, d.ID), append(names, d.Name)
	}
	h.mu.Unlock()
	errs := make([]error, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() {
			if _, err := h.uninstall(ctx, id); err != nil {
				errs[i] = fmt.Errorf("%s: %w", names[i], err)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (h *Household) uninstall(ctx context.Context, id string) (childID string, err error) {
	var host string
	var seq int64
	err = h.change(func() error {
		d := h.device(id)
		if d == nil {
			return ErrNotFound
		}
		host, seq = d.Host, h.nextSeq(h.Now())
		return nil
	})
	if err != nil {
		return "", err
	}
	st, err := h.call(ctx, host, protocol.Request{Seq: seq, DeviceID: id, Uninstall: true})
	if err != nil {
		return "", fmt.Errorf(i18n.T("no confirmation, the device stays registered (if it has already uninstalled itself, ")+
			i18n.T("just force \"Remove\" here): %w"), err)
	}
	if !st.Uninstalling {
		return "", fmt.Errorf(i18n.T("agent %s cannot uninstall itself yet – run \"Set up PC\" ")+
			i18n.T("again (it updates the agent)"), st.Version)
	}
	err = h.change(func() error {
		if d := h.device(id); d != nil {
			childID = d.ChildID
			if c := h.child(childID); c != nil {
				c.Key = nil // new key: the removed device knows the old one
			}
		}
		h.d.Devices = slices.DeleteFunc(h.d.Devices, func(d *Device) bool { return d.ID == id })
		return nil
	})
	return childID, err
}

// olderThan: is version ("0.8.0") older than major.minor? Unknown versions count as old.
func olderThan(version string, major, minor int) bool {
	var a, b int
	fmt.Sscanf(version, "%d.%d", &a, &b)
	return a < major || a == major && b < minor
}

// EmergencyOff lifts all restrictions on a PC until further notice (on = true) or restores
// them. It needs a connection; without one it works at the PC itself.
func (h *Household) EmergencyOff(ctx context.Context, deviceID string, on bool) error {
	var host, name string
	err := h.change(func() error {
		d := h.device(deviceID)
		if d == nil {
			return ErrNotFound
		}
		if on {
			d.ShutdownAt = nil
		}
		host, name = d.Host, d.Name
		return nil
	})
	if err != nil {
		return err
	}
	st, err := h.call(ctx, host, protocol.Request{DeviceID: deviceID, EmergencyOff: &on})
	if err == nil && st.EmergencyOff != on {
		err = fmt.Errorf(i18n.T("agent %s does not know the emergency off – run \"Set up PC\" again (it updates the agent)"), st.Version)
	}
	if err != nil {
		if on {
			return fmt.Errorf(i18n.T("%s: %w\nEmergency off at the PC itself: log in with the admin account and run\n  sudo hearthguard-agent emergency-off"), name, err)
		}
		return fmt.Errorf("%s: %w", name, err)
	}
	h.mu.Lock()
	l := h.live[deviceID]
	l.status, l.err = &st, ""
	h.live[deviceID] = l
	h.mu.Unlock()
	return nil
}

// EmergencyOffAll does the same for all PCs at once; the error names those that failed.
func (h *Household) EmergencyOffAll(ctx context.Context, on bool) error {
	h.mu.Lock()
	h.refresh()
	var ids []string
	for _, d := range h.d.Devices {
		ids = append(ids, d.ID)
	}
	h.mu.Unlock()
	if len(ids) == 0 {
		return errors.New(i18n.T("No managed PC is registered."))
	}
	errs := make([]error, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() { errs[i] = h.EmergencyOff(ctx, id, on) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// AnswerAsk answers the child's question for more time on this device. Yes gives the time
// it asked for, for today.
func (h *Household) AnswerAsk(ctx context.Context, deviceID string, granted bool) error {
	var host, childID string
	err := h.change(func() error {
		d := h.device(deviceID)
		if d == nil {
			return ErrNotFound
		}
		host, childID = d.Host, d.ChildID
		return nil
	})
	if err != nil {
		return err
	}
	// Ask again first: if the question has been answered elsewhere, the time must not be
	// given twice.
	st, err := h.call(ctx, host, protocol.Request{DeviceID: deviceID})
	if err != nil {
		return err
	}
	ask := st.Ask
	if ask != nil {
		st, err = h.call(ctx, host, protocol.Request{DeviceID: deviceID, AnswerAsk: &protocol.AskAnswer{At: ask.At, Granted: granted}})
		if err != nil {
			return err
		}
	}
	h.mu.Lock()
	l := h.live[deviceID]
	l.status, l.err = &st, ""
	h.live[deviceID] = l
	h.mu.Unlock()
	if ask == nil {
		return errors.New(i18n.T("there is no open question (any more)"))
	}
	if granted {
		return h.AddTime(ctx, childID, ask.Minutes)
	}
	return nil
}

// ShutdownGroup schedules a shutdown for all PCs of a group.
func (h *Household) ShutdownGroup(ctx context.Context, childID string, minutes int) error {
	at := h.Now().Add(time.Duration(minutes) * time.Minute).Truncate(time.Second)
	return h.withChild(ctx, childID, func(*Child) error {
		for _, d := range h.devicesOf(childID) {
			d.ShutdownAt, d.Restart = &at, false
		}
		return nil
	})
}

// Shutdown schedules a shutdown in the given number of minutes (0 = now); CancelShutdown
// cancels it. Both are sent to the device right away.
func (h *Household) Shutdown(ctx context.Context, deviceID string, minutes int) error {
	at := h.Now().Add(time.Duration(minutes) * time.Minute).Truncate(time.Second)
	return h.setShutdown(ctx, deviceID, &at, false)
}

// Restart is like Shutdown, but the PC starts again. CancelShutdown cancels it, too.
func (h *Household) Restart(ctx context.Context, deviceID string, minutes int) error {
	at := h.Now().Add(time.Duration(minutes) * time.Minute).Truncate(time.Second)
	return h.setShutdown(ctx, deviceID, &at, true)
}

func (h *Household) CancelShutdown(ctx context.Context, deviceID string) error {
	return h.setShutdown(ctx, deviceID, nil, false)
}

func (h *Household) setShutdown(ctx context.Context, deviceID string, at *time.Time, restart bool) error {
	var childID string
	err := h.change(func() error {
		d := h.device(deviceID)
		if d == nil {
			return ErrNotFound
		}
		if restart && olderThan(d.Version, 0, 10) { // would shut down instead
			return fmt.Errorf(i18n.T("agent %s cannot restart the PC yet – run \"Set up PC\" again (it updates the agent)"), d.Version)
		}
		d.ShutdownAt, d.Restart, childID = at, restart, d.ChildID
		return nil
	})
	if err != nil {
		return err
	}
	return h.SyncChild(ctx, childID)
}

// ── Distribution ──

// SyncAll syncs all children at the same time. Errors are then in Device.Err; all devices
// that could not be reached are returned.
func (h *Household) SyncAll(ctx context.Context) error {
	h.mu.Lock()
	h.refresh()
	ids := make([]string, 0, len(h.d.Children))
	for _, c := range h.d.Children {
		ids = append(ids, c.ID)
	}
	h.mu.Unlock()
	errs := make([]error, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() { errs[i] = h.SyncChild(ctx, id) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// SyncChild sends every device of a child the desired state including the other devices'
// totals, and fetches their totals. If a device reports a new total, the others get it in
// a second pass (otherwise only at the next sync).
func (h *Household) SyncChild(ctx context.Context, childID string) error {
	again, err := h.syncOnce(ctx, childID, nil)
	if len(again) > 0 {
		_, err2 := h.syncOnce(ctx, childID, again)
		err = errors.Join(err, err2)
	}
	return err
}

// syncOnce syncs the child's devices (only != nil: just those). It returns the devices
// whose peer totals became outdated in the process.
func (h *Household) syncOnce(ctx context.Context, childID string, only []string) ([]string, error) {
	type job struct {
		devID, host, name string
		req               protocol.Request
		peers             map[string]int // today's totals of the others that were sent along
	}
	var jobs []job
	err := h.change(func() error { // fix the desired state, assign a command number
		c := h.child(childID)
		if c == nil {
			return ErrNotFound
		}
		now, day := h.today()
		protocol.PruneDays(c.Bonus, now)
		seq := h.nextSeq(now)
		devs := h.devicesOf(childID)
		if len(c.Key) == 0 {
			c.Key = make([]byte, 32)
			rand.Read(c.Key)
		}
		for _, d := range devs {
			if only != nil && !slices.Contains(only, d.ID) {
				continue
			}
			if d.ShutdownAt != nil && now.Sub(*d.ShutdownAt) > 10*time.Minute {
				d.ShutdownAt = nil // expired, the device was off
			}
			want := protocol.Desired{ParentTime: now, TimeZone: h.Loc.String(), Rules: c.Rules,
				Bonus: maps.Clone(c.Bonus), BlockedDay: c.BlockedDay, ShutdownAt: d.ShutdownAt, Restart: d.Restart,
				Peers: map[string]map[string]int{}, Own: map[string]int{day: d.Totals[day]},
				GroupKey: c.Key, PeerHosts: map[string][]string{}}
			if c.Rules.Office { // no usage times, so nothing to sync between the PCs
				want.Own, want.GroupKey, want.PeerHosts = nil, nil, nil
			}
			peers := map[string]int{}
			for _, o := range devs {
				if o != d && !c.Rules.Office {
					peers[o.ID] = o.Totals[day]
					want.Peers[o.ID] = map[string]int{day: o.Totals[day]}
					want.PeerHosts[o.ID] = append([]string{o.Host}, o.Addrs...)
				}
			}
			jobs = append(jobs, job{d.ID, d.Host, d.Name, protocol.Request{Seq: seq, DeviceID: d.ID, Desired: &want}, peers})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	results := make([]protocol.Status, len(jobs))
	errs := make([]error, len(jobs))
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Go(func() {
			results[i], errs[i] = h.call(ctx, j.host, j.req)
			if errs[i] != nil && strings.Contains(errs[i].Error(), "unknown field") {
				// agents before version 0.3.0 do not know peer sync: send without it
				d := *j.req.Desired
				d.GroupKey, d.PeerHosts = nil, nil
				j.req.Desired = &d
				results[i], errs[i] = h.call(ctx, j.host, j.req)
			}
		})
	}
	wg.Wait()

	var again []string
	err = h.change(func() error { // record the results
		now, day := h.today()
		fresh := map[string]int{} // new totals for today from the devices that were reached
		for i, j := range jobs {
			d, st := h.device(j.devID), results[i]
			if d == nil || d.ChildID != childID {
				errs[i] = nil // removed or assigned to another child in the meantime
				continue
			}
			if errs[i] == nil && st.DeviceID != d.ID {
				errs[i] = errors.New(i18n.T("a different device answers at this address – please add it again"))
			}
			if errs[i] != nil {
				l := h.live[d.ID]
				l.err = errs[i].Error()
				h.live[d.ID] = l
				errs[i] = fmt.Errorf("%s: %w", j.name, errs[i])
				continue
			}
			l := h.live[d.ID]
			l.status, l.err = &st, ""
			h.live[d.ID] = l
			d.LastSeen, d.Version, d.Addrs = now, st.Version, st.Addrs
			if c := h.child(childID); c != nil && c.Rules.Office {
				st.Totals, st.GamesToday = nil, nil
			}
			for day, sec := range st.Totals { // totals never go down (lost state ≠ new time)
				d.Totals[day] = max(d.Totals[day], sec)
			}
			protocol.PruneDays(d.Totals, now)
			fresh[d.ID] = d.Totals[day]
			if len(st.GamesToday) > 0 {
				d.Games[day] = st.GamesToday
			}
			protocol.PruneDays(d.Games, now)
			if d.ShutdownAt != nil && st.ShutdownDone != nil && d.ShutdownAt.Equal(*st.ShutdownDone) {
				d.ShutdownAt = nil // done
			}
		}
		for i, j := range jobs {
			if errs[i] != nil || len(fresh) < 2 {
				continue
			}
			for id, sent := range j.peers {
				if v, ok := fresh[id]; ok && v != sent {
					again = append(again, j.devID)
					break
				}
			}
		}
		return nil
	})
	return again, errors.Join(append(errs, err)...)
}

func (h *Household) call(ctx context.Context, host string, req protocol.Request) (protocol.Status, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return h.T.Call(ctx, host, req)
}

// SSH calls the agent through the normal ssh program: keys, known_hosts and ~/.ssh/config
// apply as in a terminal. On the managed PC, authorized_keys enforces "hearthguard-agent
// ssh" anyway.
type SSH struct {
	// Extra: additional ssh options (e.g. -i keyfile).
	Extra []string
}

func (s SSH) Call(ctx context.Context, host string, req protocol.Request) (protocol.Status, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return protocol.Status{}, err
	}
	args := []string{"-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5",
		// Remember the managed PC's key on first contact (like answering "yes" on the first
		// manual ssh); if it changes later, ssh refuses to connect.
		"-o", "StrictHostKeyChecking=accept-new", "-l", "root"}
	if dir, err := os.UserCacheDir(); err == nil {
		// Keep the connection open for 2 minutes: regular queries then avoid setting it
		// up again (and the managed PC another login).
		dir = filepath.Join(dir, "hearthguard")
		if os.MkdirAll(dir, 0o700) == nil {
			args = append(args, "-o", "ControlMaster=auto", "-o", "ControlPersist=120",
				"-o", "ControlPath="+filepath.Join(dir, "ssh-%C"))
		}
	}
	args = append(append(args, s.Extra...), "--", host, "hearthguard")
	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Stdin = bytes.NewReader(body)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		// ssh itself reports e.g. "ssh: connect to host … No route to host"
		return protocol.Status{}, errors.New(cmp.Or(msg, "ssh "+host+": "+err.Error()))
	}
	return protocol.DecodeStatus(out.Bytes())
}

// PollLoad queries only the load of a device (every few seconds for the expanded panel).
// Errors are not recorded on the device – that is the sync's job; the panel then simply
// shows "not available".
func (h *Household) PollLoad(ctx context.Context, id string) {
	h.mu.Lock()
	h.refresh()
	var host string
	if d := h.device(id); d != nil && !h.live[id].noLoad {
		host = d.Host
	}
	h.mu.Unlock()
	if host == "" {
		return
	}
	st, err := h.call(ctx, host, protocol.Request{DeviceID: id, Load: true})
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.live[id]
	l.load = nil
	if err == nil && st.DeviceID == id {
		l.load = st.Load
	}
	// agents before 0.3.0 reject the field: do not ask again every 3 s
	l.noLoad = err != nil && strings.Contains(err.Error(), "unknown field")
	h.live[id] = l
}
