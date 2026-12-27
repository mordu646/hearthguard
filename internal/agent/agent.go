// Package agent runs on the managed PC: it counts time, detects games and enforces rules.
// The main app sends rules over SSH (see Serve/Forward). They keep applying locally
// while the main PC is off; the app fetches the counted time at the next contact.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Woitzi/hearthguard/internal/fsutil"
	"github.com/Woitzi/hearthguard/internal/i18n"
	"github.com/Woitzi/hearthguard/internal/protocol"
)

// Version of the agent (reported to the main app).
const Version = "0.11.0"

const (
	saveEvery = time.Minute // write pure counter changes at most this often
	// A scheduled shutdown that is long past (the PC was off) expires.
	shutdownGrace = 10 * time.Minute
)

// Config is stored in /etc/hearthguard/agent.json (created by "setup").
type Config struct {
	DeviceID string `json:"device_id"`
	User     string `json:"user"`
	// Lockdown: locked down (polkit rule, user Flatpaks are closed).
	Lockdown bool `json:"lockdown,omitempty"`
	// GrubPassword: "setup" has set the boot menu password (then "uninstall" removes it
	// again).
	GrubPassword bool `json:"grub_password,omitempty"`
}

// State survives restarts (/var/lib/hearthguard/state.json), so that pulling the plug or
// the network cable does not give new time. Rules come from the main app and keep
// applying while its PC is off.
type State struct {
	DeviceID   string                    `json:"device_id"`  // the state belongs to this device
	Configured bool                      `json:"configured"` // has received rules at least once
	TimeZone   string                    `json:"time_zone"`  // time zone of the household
	Rules      protocol.ChildRules       `json:"rules"`
	Bonus      map[string]int            `json:"bonus"`                // day → extra seconds
	BlockedDay string                    `json:"blocked_day"`          // locked on this day
	Peers      map[string]map[string]int `json:"peers"`                // the child's other devices: device → day → seconds
	GroupKey   []byte                    `json:"group_key,omitempty"`  // key for syncing (peers.go)
	PeerHosts  map[string][]string       `json:"peer_hosts,omitempty"` // device → addresses according to the main app
	PeerHeard  map[string]PeerAddr       `json:"peer_heard,omitempty"` // device → address last heard from
	Totals     map[string]int            `json:"totals"`               // counted on this device: day → seconds
	Games      map[string]map[string]int `json:"games"`                // day → Steam AppID → seconds
	Locked     bool                      `json:"locked"`
	// Scheduled shutdown; ShutdownDone = last one completed (do not repeat it)
	ShutdownAt   *time.Time `json:"shutdown_at,omitempty"`
	ShutdownDone *time.Time `json:"shutdown_done,omitempty"`
	Restart      bool       `json:"restart,omitempty"` // ShutdownAt is a restart
	// Clock: time of the last parent message together with the boot ID and the uptime.
	// Within the same boot the time is derived from that – changing the PC clock then
	// has no effect. After a restart, PC clock + ClockOffset applies, but never earlier
	// than LastKnown.
	SyncTime    time.Time     `json:"sync_time"`
	SyncBoot    string        `json:"sync_boot"`
	SyncUptime  time.Duration `json:"sync_uptime"`
	ClockOffset time.Duration `json:"clock_offset"` // parent clock − PC clock (whole seconds)
	LastKnown   time.Time     `json:"last_known"`
	// Removing: uninstalling has been requested – accept no new rules, and start it
	// again after a restart (if the PC was switched off in between).
	Removing bool  `json:"removing,omitempty"`
	WasOff   bool  `json:"was_off,omitempty"` // emergency off at the last check
	LastSeq  int64 `json:"last_seq"`          // number of the last command applied
	// Ask: the child's last question for more time (see session.go)
	Ask *protocol.Ask `json:"ask,omitempty"`
}

// Agent is the main loop. Tick (timer) and Handle (commands from the main app) may
// arrive at the same time – mu protects the state.
type Agent struct {
	Cfg       Config
	StatePath string
	OffPath   string // emergency off ("" = next to StatePath)
	Sys       System
	Interval  time.Duration
	Now       func() time.Time

	mu          sync.Mutex
	user        *user.User
	uid         uint32
	hostname    string
	childAdm    bool
	loc         *time.Location
	st          State
	lastTick    time.Time
	carry       time.Duration // fraction of a second carried over from the last tick
	lastBoot    string        // boot ID and uptime at the last tick
	lastUp      time.Duration
	active      bool
	game        string
	lockSure    bool            // the account lock has already been set/checked during this run
	gamePID     int             // process ID of the last game found
	warned      map[string]bool // warnings already shown (the key contains the event)
	warnDay     string
	saved       []byte // state as last written
	savedKey    []byte // … without pure counters
	savedAt     time.Time
	peerErr     string         // sync with the other PCs is failing (see RunPeers)
	peerSince   time.Time      // since when the current key has been in use (this run)
	load        loadMeter      // has its own lock: measures without a.mu (nvidia-smi can take a while)
	flatpakScan atomic.Bool    // a Flatpak scan is running
	flatpakWG   sync.WaitGroup // for tests: wait for the scan
	lockApplied *bool          // state of the polkit rule as last written
}

func (a *Agent) Init() error {
	u, err := user.Lookup(a.Cfg.User)
	if err != nil {
		return fmt.Errorf(i18n.T("managed account %q: %w"), a.Cfg.User, err)
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return err
	}
	a.user, a.uid = u, uint32(uid)
	if a.Now == nil {
		a.Now = time.Now
	}
	if a.Interval == 0 {
		a.Interval = 15 * time.Second
	}
	if a.OffPath == "" {
		a.OffPath = filepath.Join(filepath.Dir(a.StatePath), filepath.Base(OffPath))
	}
	if a.childAdm = a.Sys.IsAdmin(u); a.childAdm {
		log.Printf("WARNING: %s is an administrator – admins are never locked, no rules apply!", u.Username)
	}
	a.hostname, _ = os.Hostname()
	if err := fsutil.ReadJSON(a.StatePath, &a.st); err != nil && !errors.Is(err, os.ErrNotExist) {
		// Corrupt state must not mean "no rules": better to lock until the main app
		// sends new rules (limit 0 also applies to the following days).
		// Not in an office: no time rules there.
		log.Printf("State not readable – locking as a precaution (not in an office) until new rules arrive: %v", err)
		_, noOffice := os.Stat(a.officeFile())
		a.st = State{DeviceID: a.Cfg.DeviceID, Configured: true, Rules: protocol.ChildRules{Office: noOffice == nil}}
	}
	if a.st.DeviceID != a.Cfg.DeviceID {
		// newly set up: the old state belongs to a different device
		a.st = State{DeviceID: a.Cfg.DeviceID}
	}
	a.noticeOff()
	a.st.ensureMaps()
	a.setZone(a.st.TimeZone)
	a.warned = map[string]bool{}
	a.lastTick = a.Now()
	a.lastBoot, a.lastUp = a.Sys.BootClock()
	a.applyLockdown()
	return nil
}

// noticeOff: pressing the emergency off (remotely or at the PC) also cancels a shutdown
// planned before. One ordered afterwards still works, also across restarts.
func (a *Agent) noticeOff() {
	off := a.off()
	if off && !a.st.WasOff {
		log.Printf("Emergency off is active: nothing is restricted")
		if a.st.ShutdownAt != nil {
			a.st.ShutdownDone, a.st.ShutdownAt = a.st.ShutdownAt, nil
		}
	}
	a.st.WasOff = off
}

// officeFile marks an office PC outside the state file: if that is damaged, nobody may be
// locked out there.
func (a *Agent) officeFile() string { return filepath.Join(filepath.Dir(a.StatePath), "office") }

func (a *Agent) setZone(name string) {
	a.loc = time.Local
	if name == "" {
		return
	}
	if loc, err := time.LoadLocation(name); err == nil {
		a.loc = loc
	} else {
		log.Printf("Time zone %q unknown, using the local one: %v", name, err)
	}
}

func (st *State) ensureMaps() {
	for _, m := range []*map[string]int{&st.Bonus, &st.Totals} {
		if *m == nil {
			*m = map[string]int{}
		}
	}
	for _, m := range []*map[string]map[string]int{&st.Peers, &st.Games} {
		if *m == nil {
			*m = map[string]map[string]int{}
		}
	}
	if st.PeerHosts == nil {
		st.PeerHosts = map[string][]string{}
	}
	if st.PeerHeard == nil {
		st.PeerHeard = map[string]PeerAddr{}
	}
}

// clock: parent time in the household's time zone (see State.SyncTime).
func (a *Agent) clock(now time.Time) time.Time {
	t := now.Add(a.st.ClockOffset)
	if boot, up := a.Sys.BootClock(); boot != "" && boot == a.st.SyncBoot {
		t = a.st.SyncTime.Add(up - a.st.SyncUptime)
	}
	if t.Before(a.st.LastKnown) {
		t = a.st.LastKnown // turning the clock back has no effect
	}
	return t.In(a.loc)
}

// Run runs until ctx is done.
func (a *Agent) Run(ctx context.Context) {
	t := time.NewTicker(a.Interval)
	defer t.Stop()
	if a.st.Removing {
		if err := a.Sys.Uninstall(); err != nil {
			log.Printf("Continue uninstall: %v", err)
		}
	}
	a.Tick()
	Watchdog()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.Tick()
			Watchdog() // only if Tick got through (no stuck lock)
		}
	}
}

// Tick: measure, enforce and save once.
func (a *Agent) Tick() {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.Now()
	a.noticeOff()
	a.measure(now)
	a.enforce(now)
	a.applyLockdown() // the emergency off or admin rights may have changed
	a.save(false)
	if a.lockedDown() && a.active {
		a.blockUserFlatpaks()
	}
}

// measure counts the time since the last call. At most two intervals are counted – no
// huge jumps after suspend or the like. Fractions of a second are carried over, not cut
// off. It uses the uptime, not the PC clock, which can be changed.
func (a *Agent) measure(now time.Time) {
	boot, up := a.Sys.BootClock()
	d := now.Sub(a.lastTick)
	if boot != "" && boot == a.lastBoot {
		d = up - a.lastUp
	}
	a.carry += min(max(d, 0), 2*a.Interval)
	a.lastTick, a.lastBoot, a.lastUp = now, boot, up
	elapsed := int(a.carry / time.Second)
	a.carry -= time.Duration(elapsed) * time.Second

	local := a.clock(now)
	a.st.LastKnown = local
	a.childAdm = a.Sys.IsAdmin(a.user) // may have become an admin in the meantime
	a.active = a.Sys.SessionActive(a.uid)
	a.game = ""
	if !a.active || !a.st.Configured || a.st.Rules.Office || a.off() {
		// office or removed: nothing is recorded; emergency off: does not use up time
		return
	}
	day := protocol.Day(local)
	a.st.Totals[day] += elapsed
	a.game, a.gamePID = a.Sys.RunningGame(a.uid, a.gamePID)
	if a.game != "" {
		if a.st.Games[day] == nil {
			a.st.Games[day] = map[string]int{}
		}
		a.st.Games[day][a.game] += elapsed
	}
}

// Handle applies a command from the main app, enforces it immediately and answers with
// the current state. Without Desired/Release it only reports the state.
func (a *Agent) Handle(req protocol.Request) protocol.Status {
	var load *protocol.Load
	if req.Load {
		load = a.load.read() // before taking the lock: never holds up time control
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.Now()
	if req.DeviceID != "" && req.DeviceID != a.Cfg.DeviceID {
		return protocol.Status{DeviceID: a.Cfg.DeviceID, Error: i18n.T("command is meant for a different device")}
	}
	a.measure(now) // count the time up to now under the old rule
	stale := req.Seq != 0 && req.Seq < a.st.LastSeq
	if !stale && req.Seq != 0 {
		a.st.LastSeq = req.Seq
	}
	// applies even if a newer sync has just arrived (no "stale") and when repeated: the
	// first attempt may have failed
	uninstall := req.Uninstall && req.DeviceID != ""
	if uninstall { // first: if this fails, the rules stay in force unchanged
		if err := a.Sys.Uninstall(); err != nil {
			return protocol.Status{DeviceID: a.Cfg.DeviceID, Error: i18n.T("uninstall not started: ") + err.Error()}
		}
	}
	// Emergency off: independent of the command number, whoever presses it wins.
	if on := req.EmergencyOff; on != nil && req.DeviceID != "" {
		log.Printf("Emergency off from the main app: %v", *on)
		if err := setFlag(a.OffPath, *on); err != nil {
			return protocol.Status{DeviceID: a.Cfg.DeviceID, Error: err.Error()}
		}
		a.noticeOff()
	}
	if req.AnswerAsk != nil && req.DeviceID != "" {
		a.answerAsk(req.AnswerAsk)
	}
	switch d := req.Desired; {
	case a.st.Removing && !uninstall:
		// is being removed right now
	case stale && !uninstall:
		// arrived late – a newer command already applies
	case req.Release || uninstall:
		log.Printf("Removed by the main app – rules deleted.")
		a.st.Configured, a.st.Rules, a.st.Bonus, a.st.BlockedDay = false, protocol.ChildRules{}, map[string]int{}, ""
		a.st.Peers, a.st.ShutdownAt = map[string]map[string]int{}, nil
		a.st.GroupKey, a.st.PeerHosts, a.st.PeerHeard = nil, map[string][]string{}, map[string]PeerAddr{}
	case d != nil:
		a.apply(d, now)
	}
	a.enforce(now)
	a.applyLockdown()
	a.st.Removing = a.st.Removing || uninstall
	a.save(req.Release || uninstall) // save writes rule changes immediately anyway
	st := a.status(now)
	st.Stale, st.Load, st.Uninstalling = stale, load, a.st.Removing
	return st
}

func (a *Agent) apply(d *protocol.Desired, now time.Time) {
	a.st.ClockOffset = d.ParentTime.Sub(now).Round(time.Second)
	a.st.SyncTime, a.st.LastKnown = d.ParentTime, d.ParentTime
	a.st.SyncBoot, a.st.SyncUptime = a.Sys.BootClock()
	if d.TimeZone != "" && d.TimeZone != a.st.TimeZone {
		a.st.TimeZone = d.TimeZone
		a.setZone(d.TimeZone)
	}
	a.st.Configured, a.st.Rules, a.st.BlockedDay = true, d.Rules, d.BlockedDay
	a.st.Bonus = maps.Clone(d.Bonus)
	a.st.ensureMaps()
	// Replace the device list; the highest total ever reported per device and day counts.
	peers := map[string]map[string]int{}
	for dev, days := range d.Peers {
		if dev == a.Cfg.DeviceID {
			continue
		}
		peers[dev] = map[string]int{}
		for day, sec := range days {
			peers[dev][day] = max(a.st.Peers[dev][day], min(max(sec, 0), 86400))
		}
	}
	a.st.Peers = peers
	if !bytes.Equal(a.st.GroupKey, d.GroupKey) || a.peerSince.IsZero() {
		a.peerSince = a.clock(now) // (new) key: syncing starts now
	}
	a.st.GroupKey, a.st.PeerHosts = d.GroupKey, maps.Clone(d.PeerHosts)
	a.st.ensureMaps()
	maps.DeleteFunc(a.st.PeerHeard, func(dev string, _ PeerAddr) bool { _, ok := peers[dev]; return !ok })
	for day, sec := range d.Own {
		a.st.Totals[day] = max(a.st.Totals[day], min(max(sec, 0), 86400))
	}
	if err := setFlag(a.officeFile(), d.Rules.Office); err != nil {
		log.Printf("Office marker: %v", err)
	}
	if d.Rules.Office { // also forget what was counted before
		a.st.Totals, a.st.Games, a.st.Peers = map[string]int{}, map[string]map[string]int{}, map[string]map[string]int{}
	}
	a.st.ShutdownAt, a.st.Restart = d.ShutdownAt, d.Restart
	if d.ShutdownAt != nil && a.st.ShutdownDone != nil && d.ShutdownAt.Equal(*a.st.ShutdownDone) {
		a.st.ShutdownAt = nil // already done
	}
}

func (a *Agent) status(now time.Time) protocol.Status {
	_, up := a.Sys.BootClock()
	return protocol.Status{
		DeviceID: a.Cfg.DeviceID, Hostname: a.hostname, Version: Version, ChildIsAdmin: a.childAdm,
		Active: a.active, GameAppID: a.game, Locked: a.st.Locked, PeerError: a.peerErr,
		PeerSince: a.peerSince, PeerSeen: a.peerSeen(), Addrs: localAddrs(),
		Totals: maps.Clone(a.st.Totals), GamesToday: maps.Clone(a.st.Games[protocol.Day(a.clock(now))]),
		ShutdownAt: a.st.ShutdownAt, ShutdownDone: a.st.ShutdownDone,
		EmergencyOff: a.off(), Info: sysInfo("", up), Ask: a.openAsk(now),
	}
}

// used: seconds used today by the child on all of its devices.
func (a *Agent) used(day string) int {
	used := a.st.Totals[day]
	for _, days := range a.st.Peers {
		used += days[day]
	}
	return used
}

// remaining uses the same rule as the main app – also offline.
func (a *Agent) remaining(local time.Time) int {
	today := protocol.Day(local)
	return protocol.Remaining(a.st.Rules, a.st.Bonus[today], a.st.BlockedDay == today, a.used(today), local)
}

func (a *Agent) notify(title, body string) {
	log.Printf("Notice to %s: %s – %s", a.Cfg.User, title, body)
	go a.Sys.Notify(a.user, title, body) // may hang (D-Bus) without holding up the agent
}

// warnOnce shows a warning only once per key. The key contains the event (e.g. the
// shutdown time): a new event warns again.
func (a *Agent) warnOnce(key, title, body string) {
	if !a.warned[key] {
		a.warned[key] = true
		a.notify(title, body)
	}
}

// setLocked sets the account lock. After every start it is set once to be sure – the
// saved value could come from a dry run or a deleted state file and not match the real
// account.
func (a *Agent) setLocked(locked bool) {
	if a.lockSure && a.st.Locked == locked {
		return
	}
	if err := a.Sys.SetLocked(a.Cfg.User, locked); err != nil {
		log.Printf("Lock/unlock account: %v", err)
		return
	}
	a.st.Locked, a.lockSure = locked, true
}

// lockedDown: locked down AND restrictions apply (device removed, emergency off or admin
// account → rule gone).
func (a *Agent) lockedDown() bool { return a.Cfg.Lockdown && a.restricted() }

// applyLockdown writes the polkit rule – only when the state changes (always once at
// startup).
func (a *Agent) applyLockdown() {
	on := a.lockedDown()
	if a.lockApplied != nil && *a.lockApplied == on {
		return
	}
	if err := a.Sys.SetLockdown(a.Cfg.User, on); err != nil {
		log.Printf("Lockdown rule: %v", err)
		return
	}
	a.lockApplied = &on
}

// blockUserFlatpaks closes programs the child has installed without an admin (flatpak
// --user) – installing needs no rights, but running them must not work. The scan reads
// files from the child's processes; it therefore runs in the background without the lock
// and never twice – if it hangs, time control is not affected.
func (a *Agent) blockUserFlatpaks() {
	// The scan cannot hang: every read has a time limit.
	if !a.flatpakScan.CompareAndSwap(false, true) {
		return
	}
	a.flatpakWG.Go(func() {
		defer a.flatpakScan.Store(false)
		for _, app := range a.Sys.KillUserFlatpaks(a.uid) {
			a.mu.Lock()
			a.warnOnce("flatpak:"+app, i18n.T("Program not allowed"),
				app+i18n.T(" was installed without permission and has therefore been closed."))
			a.mu.Unlock()
		}
	})
}

// CheckFlatpaksForTest starts the Flatpak scan and waits for it.
func (a *Agent) CheckFlatpaksForTest() {
	a.blockUserFlatpaks()
	a.flatpakWG.Wait()
}

func (a *Agent) logout() {
	if err := a.Sys.Logout(a.Cfg.User); err != nil {
		log.Printf("Log out: %v", err)
	}
}

func (a *Agent) enforce(now time.Time) {
	active := a.active
	local := a.clock(now)
	if day := protocol.Day(local); day != a.warnDay {
		a.warnDay = day
		clear(a.warned)
		a.pruneDays(local)
	}
	if !a.restricted() {
		a.setLocked(false)   // new, removed, emergency off or an admin: never locked
		if a.st.Configured { // a shutdown is a command, not a restriction
			a.handleShutdown(now)
		}
		return
	}
	rem := a.remaining(local)
	// End of the allowed time as a clock time – stays the same while playing and
	// changes with extra time or a lock: so every new end warns again.
	end := local.Add(time.Duration(rem) * time.Second).Truncate(time.Minute).Format("15:04")
	switch {
	case rem <= 0:
		a.setLocked(true)
		if active {
			a.warnOnce("timeup", i18n.T("Time is up"), i18n.T("Your screen time for today is used up."))
			a.logout()
		}
	default:
		a.setLocked(false)
		delete(a.warned, "timeup")
		if active && rem <= 60 {
			a.warnOnce("time1@"+end, i18n.T("1 minute left"), i18n.T("Your time is almost up – please save!"))
		} else if active && rem <= 300 {
			a.warnOnce("time5@"+end, i18n.T("5 minutes left"), i18n.T("Your screen time is ending soon."))
		}
	}
	a.handleShutdown(now)
}

func (a *Agent) handleShutdown(now time.Time) {
	at := a.st.ShutdownAt
	if at == nil {
		return
	}
	key := strconv.FormatInt(at.Unix(), 10)
	left := at.Sub(a.clock(now))
	restart := a.st.Restart
	switch {
	case left < -shutdownGrace:
		log.Printf("Scheduled shutdown %s has expired (PC was off)", at.In(a.loc).Format("15:04"))
		a.st.ShutdownDone, a.st.ShutdownAt = at, nil
	case left <= 0:
		if restart {
			a.notify(i18n.T("Restart"), i18n.T("The PC is restarting now."))
		} else {
			a.notify(i18n.T("Shut down"), i18n.T("The PC is shutting down now."))
		}
		if a.active {
			a.logout()
		}
		a.st.ShutdownDone, a.st.ShutdownAt = at, nil
		a.save(true) // make sure it is saved before shutting down
		if restart {
			if err := a.Sys.Reboot(); err != nil {
				log.Printf("Restart: %v", err)
			}
		} else if err := a.Sys.Poweroff(); err != nil {
			log.Printf("Shut down: %v", err)
		}
	case left <= time.Minute && restart:
		a.warnOnce("off1@"+key, i18n.T("PC is about to restart"), i18n.T("The PC will restart in one minute – please save!"))
	case left <= time.Minute:
		a.warnOnce("off1@"+key, i18n.T("PC is about to shut down"), i18n.T("The PC will shut down in one minute – please save!"))
	case left <= 5*time.Minute && restart:
		a.warnOnce("off5@"+key, i18n.T("PC will restart soon"), i18n.T("The PC will restart in 5 minutes."))
	case left <= 5*time.Minute:
		a.warnOnce("off5@"+key, i18n.T("PC will shut down soon"), i18n.T("The PC will shut down in 5 minutes."))
	}
}

// save writes the state only if it has changed. If only counters change, at most once per
// minute (spares the SSD; at worst one minute of counting is lost after a power failure).
// force: immediately.
func (a *Agent) save(force bool) {
	now := a.Now()
	full, err := json.Marshal(&a.st)
	if err != nil {
		log.Printf("State: %v", err)
		return
	}
	if bytes.Equal(full, a.saved) {
		return
	}
	keyState := a.st
	// Counters and clock anchors change with every command – on their own they do not
	// trigger an immediate write (an older anchor is just as valid).
	keyState.Totals, keyState.Games, keyState.Peers, keyState.PeerHeard, keyState.LastKnown = nil, nil, nil, nil, time.Time{}
	keyState.SyncTime, keyState.SyncUptime, keyState.ClockOffset = time.Time{}, 0, 0
	key, _ := json.Marshal(&keyState)
	if !force && bytes.Equal(key, a.savedKey) && now.Sub(a.savedAt) < saveEvery {
		return
	}
	if err := fsutil.WriteJSON(a.StatePath, &a.st); err != nil {
		log.Printf("Save state: %v", err)
		return
	}
	a.saved, a.savedKey, a.savedAt = full, key, now
}

// RemainingNow: current time left in seconds (for tests and diagnosis).
func (a *Agent) RemainingNow() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.remaining(a.clock(a.Now()))
}

// pruneDays forgets old daily values.
func (a *Agent) pruneDays(local time.Time) {
	protocol.PruneDays(a.st.Totals, local)
	protocol.PruneDays(a.st.Bonus, local)
	protocol.PruneDays(a.st.Games, local)
	for _, days := range a.st.Peers {
		protocol.PruneDays(days, local)
	}
}
