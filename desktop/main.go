// hearthguard-app: main app (Qt) with a system tray icon. Uses the same core as the
// command-line program (internal/parent, internal/view).
package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata"

	qt "github.com/mappu/miqt/qt6"
	"github.com/mappu/miqt/qt6/mainthread"

	"github.com/Woitzi/hearthguard/internal/i18n"
	"github.com/Woitzi/hearthguard/internal/parent"
	"github.com/Woitzi/hearthguard/internal/protocol"
	"github.com/Woitzi/hearthguard/internal/view"
)

//go:embed icon.svg
var iconSVG []byte

const (
	title        = "Hearthguard"
	syncInterval = 30 * time.Second
	actionTime   = 2 * time.Minute // also long enough for setup (transferring the agent)
)

// All fields are used only on the Qt main thread (background work reports back through
// mainthread.Start).
type app struct {
	h        *parent.Household
	win      *qt.QMainWindow
	scroll   *qt.QScrollArea
	tray     *qt.QSystemTrayIcon
	retry    *qt.QTimer // catches up on a postponed rebuild
	lockIcon *qt.QIcon
	openIcon *qt.QIcon
	cards    map[string]*card
	layout   string // view.Layout of the content currently shown
	prev     []parent.ChildView
	syncing  bool
	polling  bool            // load is being queried right now
	expanded map[string]bool // devices whose load panel is expanded
	running  int             // parent actions in the background
	restart  bool            // start again after quitting (new language)
	trayHint bool            // the "keeps running in the background" hint was already shown
	shot     string          // for tests only: picture of the window after the first sync
}

type card struct {
	headline, detail, games *qt.QLabel
	bar                     *qt.QProgressBar
	block, remove           *qt.QPushButton
	devices                 map[string]*deviceRow
}

type deviceRow struct {
	line, warn, off   *qt.QLabel
	info              *qt.QLabel
	ask               *qt.QLabel
	askBox            *qt.QWidget // question for more time with Yes/No
	emergency         *qt.QPushButton
	isOff             bool // emergency off is active
	combo             *qt.QComboBox
	offBtn, cancelBtn *qt.QPushButton
	restartBtn        *qt.QPushButton
	loadBtn           *qt.QPushButton
	loadPanel         *qt.QWidget
	loadRows          []loadRow
}

// loadRow: one line of the load display (CPU, GPU, …).
type loadRow struct {
	box   *qt.QWidget
	label *qt.QLabel
	bar   *qt.QProgressBar
}

const loadPoll = 3 * time.Second // query interval while a load panel is expanded

func main() {
	if parent.AskPassMain() { // started by ssh to ask for the password
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "cli" {
		// Command line inside the AppImage: "Hearthguard-x86_64.AppImage cli status"
		exe, _ := os.Executable()
		cli := filepath.Join(filepath.Dir(exe), "hearthguard")
		fmt.Fprintln(os.Stderr, "hearthguard:", syscall.Exec(cli, append([]string{cli}, os.Args[2:]...), os.Environ()))
		os.Exit(1)
	}
	hidden := flag.Bool("hidden", false, i18n.T("start in the background only (system tray icon), e.g. for autostart"))
	flag.BoolVar(hidden, "versteckt", false, "old name of -hidden")
	flag.Parse()
	sysLanguage := os.Getenv("LANGUAGE")
	os.Setenv("LANGUAGE", i18n.Lang()) // the desktop theme (KDE) loads its own button texts
	qt.NewQApplication(os.Args)
	qt.QGuiApplication_SetQuitOnLastWindowClosed(false)
	if i18n.Lang() == "de" { // standard buttons: Yes, Cancel, Close …
		tr := qt.NewQTranslator()
		dirs := []string{qt.QLibraryInfo_Path(qt.QLibraryInfo__TranslationsPath)}
		if exe, err := os.Executable(); err == nil { // inside the AppImage
			dirs = append([]string{filepath.Join(filepath.Dir(exe), "..", "translations")}, dirs...)
		}
		for _, dir := range dirs {
			if tr.Load(filepath.Join(dir, "qtbase_de.qm")) {
				qt.QCoreApplication_InstallTranslator(tr)
				break
			}
		}
	}
	qt.QCoreApplication_SetApplicationName("hearthguard")
	qt.QGuiApplication_SetApplicationDisplayName(title)

	h, err := parent.OpenDefault(os.Getenv("HEARTHGUARD_TZ"), parent.SSH{})
	if err != nil {
		qt.QMessageBox_Critical(nil, title, i18n.T("Cannot open the household:\n")+err.Error())
		os.Exit(1)
	}
	a := &app{h: h, cards: map[string]*card{}, layout: "\x00", shot: os.Getenv("HEARTHGUARD_SCREENSHOT"),
		expanded: map[string]bool{}}
	a.build()
	if !*hidden || !qt.QSystemTrayIcon_IsSystemTrayAvailable() {
		a.win.Show()
	}
	a.render()
	a.syncNow()
	timer := qt.NewQTimer2(a.win.QObject)
	timer.OnTimeout(a.syncNow)
	timer.Start(int(syncInterval / time.Millisecond))
	poll := qt.NewQTimer2(a.win.QObject)
	poll.OnTimeout(func() { a.pollLoads(nil) })
	poll.Start(int(loadPoll / time.Millisecond))
	qt.QApplication_Exec()
	if a.restart {
		a.tray.Hide()
		os.Setenv("LANGUAGE", sysLanguage) // "Automatic" needs the original value
		if exe, err := os.Executable(); err == nil {
			fmt.Fprintln(os.Stderr, "hearthguard:", syscall.Exec(exe, []string{exe}, os.Environ()))
		}
	}
}

// languageMenu: choose the language; it applies after a restart of the app.
func (a *app) languageMenu(menu *qt.QMenu) {
	sub := menu.AddMenuWithTitle("Language / Sprache")
	group := qt.NewQActionGroup(sub.QObject)
	for _, l := range i18n.Languages {
		name := map[string]string{i18n.Auto: i18n.T("Automatic (system language)"), "de": "Deutsch", "en": "English"}[l]
		act := sub.AddActionWithText(name)
		act.SetCheckable(true)
		act.SetChecked(l == i18n.Setting())
		group.AddAction(act)
		act.OnTriggered(func() {
			if l == i18n.Setting() {
				return
			}
			if err := i18n.SaveSetting(l); err != nil {
				qt.QMessageBox_Warning(a.win.QWidget, title, plain(err.Error()))
				return
			}
			if a.running > 0 { // e.g. a managed PC is being set up: do not cut it off
				qt.QMessageBox_Information(a.win.QWidget, title, i18n.T("The language changes when Hearthguard is started again."))
				return
			}
			if a.confirm(i18n.T("The language changes when Hearthguard is started again. Restart it now?")) && a.running == 0 {
				a.restart = true
				qt.QCoreApplication_Exit()
			}
		})
	}
}

func (a *app) build() {
	icon := qt.QIcon_FromTheme("security-high")
	if pm := qt.NewQPixmap(); pm.LoadFromData4(iconSVG, "SVG") {
		icon = qt.NewQIcon2(pm)
	}
	a.lockIcon, a.openIcon = qt.QIcon_FromTheme("object-locked"), qt.QIcon_FromTheme("object-unlocked")
	a.win = qt.NewQMainWindow2()
	a.win.SetWindowTitle(title)
	a.win.SetWindowIcon(icon)
	a.win.Resize(960, 720)
	if a.shot != "" {
		a.win.Resize(960, 890) // docs/app-*.png: two entries without scrolling
	}

	tb := a.win.AddToolBarWithTitle(i18n.T("Actions"))
	tb.SetToolButtonStyle(qt.ToolButtonTextBesideIcon)
	tb.SetMovable(false)
	for _, t := range []struct {
		text, icon string
		fn         func()
	}{
		{i18n.T("EMERGENCY OFF (all)"), "process-stop", a.emergencyOffAll},
		{i18n.T("Refresh"), "view-refresh", a.syncNow},
		{i18n.T("Add child / office"), "list-add-user", func() { a.addGroupDialog(false) }},
		{i18n.T("Add device"), "list-add", a.addDeviceDialog},
		{i18n.T("Set up PC"), "network-connect", a.installDialog},
		{i18n.T("Uninstall all"), "edit-delete", a.uninstallAll},
	} {
		tb.AddAction2(qt.QIcon_FromTheme(t.icon), t.text).OnTriggered(t.fn)
	}

	a.scroll = qt.NewQScrollArea2()
	a.scroll.SetWidgetResizable(true)
	a.win.SetCentralWidget(a.scroll.QWidget)

	a.retry = qt.NewQTimer2(a.win.QObject)
	a.retry.SetSingleShot(true)
	a.retry.OnTimeout(a.render)

	// closing the window = minimize to the system tray
	a.win.OnCloseEvent(func(super func(*qt.QCloseEvent), ev *qt.QCloseEvent) {
		if !qt.QSystemTrayIcon_IsSystemTrayAvailable() {
			super(ev)
			qt.QCoreApplication_Exit()
			return
		}
		ev.Ignore()
		a.win.Hide()
		if !a.trayHint {
			a.trayHint = true
			a.tray.ShowMessage2(title, i18n.T("Hearthguard keeps running in the background. Quit it from the system tray icon."))
		}
	})

	menu := qt.NewQMenu(a.win.QWidget)
	menu.AddActionWithText(i18n.T("Open")).OnTriggered(a.showWindow)
	menu.AddActionWithText(i18n.T("Refresh")).OnTriggered(a.syncNow)
	auto := menu.AddActionWithText(i18n.T("Start at login"))
	auto.SetCheckable(true)
	auto.SetChecked(parent.Autostart())
	auto.OnTriggeredWithChecked(func(on bool) {
		if err := parent.SetAutostart(on); err != nil {
			auto.SetChecked(parent.Autostart())
			qt.QMessageBox_Warning(a.win.QWidget, title, plain("Autostart: "+err.Error()))
		}
	})
	a.languageMenu(menu)
	menu.AddSeparator()
	menu.AddActionWithText(i18n.T("Quit")).OnTriggered(qt.QCoreApplication_Exit)
	a.tray = qt.NewQSystemTrayIcon4(icon, a.win.QObject)
	a.tray.SetContextMenu(menu)
	a.tray.OnActivated(func(r qt.QSystemTrayIcon__ActivationReason) {
		if r == qt.QSystemTrayIcon__Trigger {
			if a.win.IsVisible() {
				a.win.Hide()
			} else {
				a.showWindow()
			}
		}
	})
	a.tray.OnMessageClicked(a.showWindow)
	a.tray.Show()
}

func (a *app) showWindow() {
	a.win.ShowNormal()
	a.win.Raise()
	a.win.ActivateWindow()
}

func (a *app) status(msg string, ms int) { a.win.StatusBar().ShowMessage2(msg, ms) }

// ── Background work ──

// syncNow syncs all devices in the background (never twice at once). Game names are
// looked up afterwards without holding up the display.
func (a *app) syncNow() {
	if a.syncing {
		return
	}
	a.syncing = true
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), actionTime)
		a.h.SyncAll(ctx) // errors are shown per device in the view
		cancel()
		mainthread.Start(func() {
			a.syncing = false
			a.render()
			a.status(i18n.T("Synced at ")+time.Now().Format("15:04:05"), 0)
			if a.shot != "" { // for tests only: picture after the first load query
				a.pollLoads(func() {
					t := qt.NewQTimer2(a.win.QObject) // let the layout settle first
					t.SetSingleShot(true)
					t.OnTimeout(func() {
						a.win.Grab().Save(a.shot)
						qt.QCoreApplication_Exit()
					})
					t.Start(1000)
				})
			}
		})
		if a.h.LookupGameNames() {
			mainthread.Start(a.render)
		}
	}()
}

// pollLoads queries the load of the expanded devices – never twice at once, not while
// the window is hidden. done (may be nil) then runs on the main thread, even if there was
// nothing to query.
func (a *app) pollLoads(done func()) {
	var ids []string
	for id, open := range a.expanded {
		if open {
			ids = append(ids, id)
		}
	}
	if a.polling || !a.win.IsVisible() || len(ids) == 0 {
		if done != nil {
			done()
		}
		return
	}
	a.polling = true
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		var wg sync.WaitGroup
		for _, id := range ids {
			wg.Go(func() { a.h.PollLoad(ctx, id) })
		}
		wg.Wait()
		cancel()
		mainthread.Start(func() {
			a.polling = false
			a.render()
			if done != nil {
				done()
			}
		})
	}()
}

// do runs a parent action in the background (SSH takes a few seconds) and then shows the
// result or the error.
func (a *app) do(what string, fn func(ctx context.Context) error, onErr func(error)) {
	a.doHint(what, i18n.T("Saved rules reach unreachable devices at the next sync."), fn, onErr)
}

// doHint is like do, with its own hint below an error message ("" = none).
func (a *app) doHint(what, hint string, fn func(ctx context.Context) error, onErr func(error)) {
	a.status(what+" …", 0)
	qt.QGuiApplication_SetOverrideCursor(qt.NewQCursor2(qt.BusyCursor))
	a.running++
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), actionTime)
		err := fn(ctx)
		cancel()
		mainthread.Start(func() {
			a.running--
			qt.QGuiApplication_RestoreOverrideCursor()
			a.render()
			switch {
			case err == nil:
				a.status(what+i18n.T(" – done"), 5000)
			case onErr != nil:
				onErr(err)
			default:
				a.status(what+i18n.T(" – not everything worked"), 5000)
				msg := what + ":\n\n" + err.Error()
				if hint != "" {
					msg += "\n\n" + hint
				}
				qt.QMessageBox_Warning(a.win.QWidget, title, plain(msg))
			}
		})
	}()
}

// ── Display ──

func (a *app) render() {
	children := a.h.Children()
	if key := view.Layout(children); key != a.layout {
		// Rebuilding deletes the old buttons. While a dialog or drop-down list is open,
		// one of them may be "in use" (the dialog runs inside its click signal) – then
		// try again shortly; until then only the texts are refreshed.
		if qt.QApplication_ActiveModalWidget() != nil || qt.QApplication_ActivePopupWidget() != nil {
			a.retry.Start(300)
		} else {
			a.rebuild(children)
			a.layout = key
		}
	}
	for _, c := range children {
		a.update(a.cards[c.ID], c)
	}
	a.tray.SetToolTip(view.Tooltip(children))
	if n, ok := view.Merge(view.Notices(a.prev, children)); ok {
		a.tray.ShowMessage4(n.Title, n.Text, qt.QSystemTrayIcon__Warning)
	}
	a.prev = children
}

// child: last displayed state of a child (without reading the file again).
func (a *app) child(id string) (parent.ChildView, bool) {
	i := slices.IndexFunc(a.prev, func(c parent.ChildView) bool { return c.ID == id })
	if i < 0 {
		return parent.ChildView{}, false
	}
	return a.prev[i], true
}

func (a *app) rebuild(children []parent.ChildView) {
	content := qt.NewQWidget2()
	list := qt.NewQVBoxLayout(content)
	a.cards = map[string]*card{}
	if len(children) == 0 {
		hint := qt.NewQLabel3(i18n.T("<h3>Welcome to Hearthguard</h3>") +
			i18n.T("<p>1. Where are the PCs you want to manage? (You can add both.)</p>") +
			i18n.T("<p>2. Then <b>Set up PC</b> – installs Hearthguard on the managed PC over SSH.</p>") +
			i18n.T("<p>(<b>Add device</b> is only for PCs that are already set up.)</p>"))
		hint.SetWordWrap(true)
		list.AddWidget(hint.QWidget)
		choice := qt.NewQHBoxLayout2()
		choice.AddWidget(button("go-home", i18n.T("At home – screen time for children"), "", func() { a.addGroupDialog(false) }).QWidget)
		choice.AddWidget(button("applications-office", i18n.T("In the office – no time limits"), "", func() { a.addGroupDialog(true) }).QWidget)
		choice.AddStretch()
		list.AddLayout(choice.QLayout)
	}
	for _, c := range children {
		list.AddWidget(a.newCard(c).QWidget)
	}
	list.AddStretch()
	if old := a.scroll.TakeWidget(); old != nil {
		old.DeleteLater() // delete only once the current event handling has finished
	}
	a.scroll.SetWidget(content)
}

// button: button with icon (if the theme has it), text, tooltip and action.
func button(icon, text, tip string, fn func()) *qt.QPushButton {
	b := qt.NewQPushButton4(qt.QIcon_FromTheme(icon), text)
	if tip != "" {
		b.SetToolTip(tip)
	}
	b.OnClicked(fn)
	return b
}

// plainLabel: label that never interprets its text as HTML (names of games and devices
// come from outside).
func plainLabel() *qt.QLabel {
	l := qt.NewQLabel3("")
	l.SetTextFormat(qt.PlainText)
	l.SetWordWrap(true)
	return l
}

func (a *app) newCard(c parent.ChildView) *qt.QGroupBox {
	box := qt.NewQGroupBox3(c.Name)
	box.SetStyleSheet("QGroupBox { font-weight: bold; }")
	lay := qt.NewQVBoxLayout(box.QWidget)
	k := &card{devices: map[string]*deviceRow{}, headline: qt.NewQLabel3(""), detail: plainLabel(),
		games: plainLabel(), bar: qt.NewQProgressBar2()}
	a.cards[c.ID] = k
	id, name := c.ID, c.Name
	for _, w := range []*qt.QWidget{k.headline.QWidget, k.bar.QWidget, k.detail.QWidget, k.games.QWidget} {
		lay.AddWidget(w)
	}

	buttons := qt.NewQHBoxLayout2()
	times := []int{15, 30, 60, -15}
	office := c.Rules.Office
	if office { // no time rules
		times = nil
		k.bar.Hide()
		buttons.AddWidget(button("system-shutdown", i18n.T("Shut down all"), i18n.T("Shut down all PCs of this group in 5 minutes"), func() {
			if a.confirm(fmt.Sprintf(i18n.T("Shut down all PCs of \"%s\" in 5 minutes? The users are warned."), name)) {
				a.do(i18n.T("Shut down all"), func(ctx context.Context) error { return a.h.ShutdownGroup(ctx, id, 5) }, nil)
			}
		}).QWidget)
	}
	for _, m := range times {
		text, what := fmt.Sprintf(i18n.T("+%d min"), m), fmt.Sprintf(i18n.T("Give %d minutes"), m)
		if m < 0 {
			text, what = fmt.Sprintf(i18n.T("−%d min"), -m), fmt.Sprintf(i18n.T("Take away %d minutes"), -m)
		}
		buttons.AddWidget(button("", text, i18n.T("for today"), func() {
			a.do(what, func(ctx context.Context) error { return a.h.AddTime(ctx, id, m) }, nil)
		}).QWidget)
	}
	k.block = button("", "", "", func() { a.toggleBlock(id) })
	buttons.AddWidget(k.block.QWidget)
	if office {
		k.block.Hide()
	} else {
		buttons.AddWidget(button("configure", i18n.T("Rules …"), i18n.T("Daily limit and allowed hours"), func() { a.rulesDialog(id) }).QWidget)
	}
	k.remove = button("edit-delete", i18n.T("Remove"), i18n.T("Remove entry (remove all of its devices first)"), func() {
		if a.confirm(i18n.T("Remove \"") + name + i18n.T("\"?")) {
			a.do(i18n.T("Remove entry"), func(context.Context) error { return a.h.RemoveChild(id) }, nil)
		}
	})
	buttons.AddStretch()
	buttons.AddWidget(k.remove.QWidget)
	lay.AddLayout(buttons.QLayout)

	if len(c.Devices) == 0 {
		lay.AddWidget(qt.NewQLabel3(i18n.T("<i>No device yet – assign one with \"Add device\".</i>")).QWidget)
	}
	for _, d := range c.Devices {
		lay.AddWidget(a.newDeviceRow(k, d).QWidget)
	}
	return box
}

func (a *app) newDeviceRow(k *card, d parent.DeviceView) *qt.QFrame {
	frame := qt.NewQFrame2()
	frame.SetFrameShape(qt.QFrame__StyledPanel)
	lay := qt.NewQVBoxLayout(frame.QWidget)
	top := qt.NewQHBoxLayout2()
	r := &deviceRow{line: qt.NewQLabel3(""), warn: plainLabel(), info: plainLabel(), off: qt.NewQLabel3(""), combo: qt.NewQComboBox2()}
	k.devices[d.ID] = r
	id, name := d.ID, d.Name
	r.line.SetWordWrap(true)
	r.warn.SetStyleSheet("color: #c62828;")
	top.AddStretch()

	r.combo.AddItems([]string{i18n.T("now"), i18n.T("in 5 min"), i18n.T("in 15 min"), i18n.T("in 30 min"), i18n.T("in 60 min")})
	minutes := []int{0, 5, 15, 30, 60}
	r.offBtn = button("system-shutdown", i18n.T("Shut down"), "", func() {
		m := minutes[max(r.combo.CurrentIndex(), 0)]
		q := fmt.Sprintf(i18n.T("Shut down %s in %d minutes?"), name, m)
		if m == 0 {
			q = name + i18n.T(": shut down now? Unsaved game progress will be lost.")
		}
		if a.confirm(q) {
			a.do(i18n.T("Schedule shutdown"), func(ctx context.Context) error { return a.h.Shutdown(ctx, id, m) }, nil)
		}
	})
	r.restartBtn = button("system-reboot", i18n.T("Restart"), i18n.T("Restart, e.g. to finish an installed update"), func() {
		m := minutes[max(r.combo.CurrentIndex(), 0)]
		q := fmt.Sprintf(i18n.T("Restart %s in %d minutes?"), name, m)
		if m == 0 {
			q = name + i18n.T(": restart now? Unsaved game progress will be lost.")
		}
		if a.confirm(q) {
			a.do(i18n.T("Schedule restart"), func(ctx context.Context) error { return a.h.Restart(ctx, id, m) }, nil)
		}
	})
	r.cancelBtn = button("", i18n.T("Cancel"), "", func() {
		a.do(i18n.T("Cancel shutdown"), func(ctx context.Context) error { return a.h.CancelShutdown(ctx, id) }, nil)
	})
	rm := button("edit-delete", i18n.T("Remove"), i18n.T("Remove device (the managed PC is released)"),
		func() { a.removeDevice(id, name) })
	uninstall := button("edit-delete", i18n.T("Uninstall"), i18n.T("Remove Hearthguard from this PC completely"),
		func() { a.uninstallDevice(id, name) })
	console := button("utilities-terminal", i18n.T("Console"), i18n.T("Open a terminal with SSH to this PC's admin account ")+
		i18n.T("(e.g. to install something there)"), func() { a.openConsole(id, name) })
	r.info.SetStyleSheet("color: gray;")
	r.emergency = button("process-stop", "", i18n.T("Lift all restrictions on this PC until you switch it on again"), func() {
		on := !r.isOff
		q := fmt.Sprintf(i18n.T("EMERGENCY OFF for %s? All restrictions there are lifted until you switch it on again."), name)
		what := i18n.T("Emergency off")
		if !on {
			q, what = fmt.Sprintf(i18n.T("Switch the rules on %s on again?"), name), i18n.T("Switch on again")
		}
		if a.confirm(q) {
			a.doHint(what, "", func(ctx context.Context) error { return a.h.EmergencyOff(ctx, id, on) }, nil)
		}
	})
	for _, w := range []*qt.QWidget{r.emergency.QWidget, r.off.QWidget, r.combo.QWidget, r.offBtn.QWidget, r.restartBtn.QWidget, r.cancelBtn.QWidget, console.QWidget, rm.QWidget, uninstall.QWidget} {
		top.AddWidget(w)
	}
	lay.AddWidget(r.line.QWidget)
	lay.AddWidget(r.info.QWidget)
	lay.AddWidget(r.warn.QWidget)
	r.ask, r.askBox = qt.NewQLabel3(""), qt.NewQWidget2()
	r.ask.SetTextFormat(qt.PlainText)
	r.ask.SetStyleSheet("font-weight: bold;")
	askRow := qt.NewQHBoxLayout(r.askBox)
	askRow.SetContentsMargins(0, 0, 0, 0)
	answer := func(granted bool) func() {
		return func() {
			a.doHint(i18n.T("Answer"), "", func(ctx context.Context) error { return a.h.AnswerAsk(ctx, id, granted) }, nil)
		}
	}
	askRow.AddWidget(r.ask.QWidget)
	askRow.AddWidget(button("dialog-ok", i18n.T("Yes"), i18n.T("Give the time asked for, for today"), answer(true)).QWidget)
	askRow.AddWidget(button("dialog-cancel", i18n.T("No"), "", answer(false)).QWidget)
	askRow.AddStretch()
	r.askBox.Hide()
	lay.AddWidget(r.askBox)
	lay.AddLayout(top.QLayout)

	// expandable load panel
	r.loadBtn = qt.NewQPushButton3("")
	r.loadBtn.SetCheckable(true)
	if a.shot != "" {
		a.expanded[id] = true // the test picture shows the load
	}
	r.loadBtn.SetChecked(a.expanded[id])
	r.loadBtn.SetToolTip(i18n.T("Show CPU, graphics card, memory and storage of this PC"))
	r.loadPanel = qt.NewQWidget2()
	panel := qt.NewQVBoxLayout(r.loadPanel)
	panel.SetContentsMargins(0, 0, 0, 0)
	for range 5 { // CPU, graphics card, memory, video memory, storage
		lr := loadRow{box: qt.NewQWidget2(), label: qt.NewQLabel3(""), bar: qt.NewQProgressBar2()}
		row := qt.NewQHBoxLayout(lr.box)
		row.SetContentsMargins(0, 0, 0, 0)
		lr.label.SetFixedWidth(130)
		lr.bar.SetRange(0, 100)
		row.AddWidget(lr.label.QWidget)
		row.AddWidget(lr.bar.QWidget)
		panel.AddWidget(lr.box)
		r.loadRows = append(r.loadRows, lr)
	}
	show := func(on bool) {
		r.loadPanel.SetVisible(on)
		r.loadBtn.SetText(map[bool]string{true: i18n.T("Load ▾"), false: i18n.T("Load ▸")}[on])
	}
	show(a.expanded[id])
	r.loadBtn.OnToggled(func(on bool) {
		a.expanded[id] = on
		show(on)
		if on {
			a.pollLoads(nil)
		}
	})
	top.InsertWidget(0, r.loadBtn.QWidget) // on the left of the button row
	lay.AddWidget(r.loadPanel)
	return frame
}

func (a *app) update(k *card, c parent.ChildView) {
	if k == nil {
		return // a rebuild is still pending
	}
	s := view.Child(c)
	k.headline.SetText(fmt.Sprintf(`<span style="font-size:15pt; font-weight:bold; color:%s">%s</span>`,
		s.Kind.Color(), html.EscapeString(s.Headline)))
	k.detail.SetText(s.Detail)
	limit := max(s.LimitMin, 1)
	k.bar.SetRange(0, limit)
	k.bar.SetValue(min(s.UsedMin, limit))
	k.bar.SetFormat(fmt.Sprintf(i18n.T("%d of %d min"), s.UsedMin, s.LimitMin))
	k.games.SetText(s.Games)
	k.games.SetVisible(s.Games != "")
	if c.Blocked {
		k.block.SetText(i18n.T("Unlock again"))
		k.block.SetIcon(a.openIcon)
	} else {
		k.block.SetText(i18n.T("Lock now"))
		k.block.SetIcon(a.lockIcon)
	}
	k.remove.SetEnabled(len(c.Devices) == 0)
	for _, d := range c.Devices {
		r := k.devices[d.ID]
		if r == nil {
			continue
		}
		ds := view.Device(d, a.h.Loc)
		dot := "#9e9e9e"
		if ds.Online {
			dot = view.OK.Color()
		}
		r.line.SetText(fmt.Sprintf(`<span style="color:%s">●</span> <b>%s</b> <span style="color:gray">(%s)</span> – %s`,
			dot, html.EscapeString(d.Name), html.EscapeString(d.Host), html.EscapeString(ds.Line)))
		r.line.SetToolTip(plain(ds.Error)) // details on hover
		r.warn.SetText("⚠ " + ds.Warning)
		r.warn.SetVisible(ds.Warning != "")
		r.ask.SetText(ds.Ask)
		r.askBox.SetVisible(ds.Ask != "")
		r.info.SetText(ds.Info)
		r.info.SetVisible(ds.Info != "")
		r.isOff = d.Status != nil && d.Status.EmergencyOff
		r.emergency.SetText(map[bool]string{true: i18n.T("Switch on again"), false: i18n.T("Emergency off")}[r.isOff])
		planned := ds.Shutdown != ""
		r.off.SetText(ds.Shutdown)
		r.off.SetVisible(planned)
		r.cancelBtn.SetVisible(planned)
		r.combo.SetVisible(!planned)
		r.offBtn.SetVisible(!planned)
		r.restartBtn.SetVisible(!planned)
		var bars []view.LoadBar
		if d.Status != nil && d.Err == "" {
			bars = append(view.Loads(d.Status.Load), view.Storage(d.Status.Info)...)
		}
		if len(bars) == 0 {
			bars = []view.LoadBar{{Label: i18n.T("not available"), Text: i18n.T("PC not reachable or agent too old")}}
		}
		for i, lr := range r.loadRows {
			lr.box.SetVisible(i < len(bars))
			if i < len(bars) {
				lr.label.SetText(bars[i].Label)
				lr.bar.SetValue(bars[i].Percent)
				lr.bar.SetFormat(bars[i].Text)
			}
		}
	}
}

// ── Actions with confirmation ──

// plain: text that dialogs and hints never interpret as HTML (it contains device names
// and error messages from outside). Otherwise Qt guesses from the content; "<qt>" forces
// HTML rendering, everything else is escaped.
func plain(s string) string {
	if s == "" {
		return ""
	}
	return "<qt>" + strings.ReplaceAll(html.EscapeString(s), "\n", "<br>") + "</qt>"
}

// confirm asks a yes/no question.
func (a *app) confirm(question string) bool {
	return qt.QMessageBox_Question(a.win.QWidget, title, plain(question)) == qt.QMessageBox__Yes
}

func (a *app) toggleBlock(id string) {
	c, ok := a.child(id)
	switch {
	case !ok:
	case c.Blocked:
		a.do(i18n.T("Unlock"), func(ctx context.Context) error { return a.h.Unblock(ctx, id) }, nil)
	case a.confirm(c.Name + i18n.T(": lock for the rest of the day? The child is logged out immediately.")):
		a.do(i18n.T("Lock"), func(ctx context.Context) error { return a.h.Block(ctx, id) }, nil)
	}
}

// openConsole opens a terminal with SSH to the admin account of the managed PC. The admin
// account is asked for the first time and then remembered.
func (a *app) openConsole(id, name string) {
	argv, err := a.h.ConsoleCommand(id)
	if errors.Is(err, parent.ErrNoAdmin) {
		var ok bool
		admin := qt.QInputDialog_GetText4(a.win.QWidget, title, i18n.T("Admin account on ")+name+
			i18n.T(" (the same one as during setup):"), qt.QLineEdit__Normal, "", &ok)
		if !ok || strings.TrimSpace(admin) == "" {
			return
		}
		if err = a.h.SetAdmin(id, admin); err == nil {
			argv, err = a.h.ConsoleCommand(id)
		}
	}
	if err == nil {
		argv, err = parent.TerminalCommand(nil, argv)
	}
	if err == nil {
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // independent window
		if err = cmd.Start(); err == nil {
			go cmd.Wait()
			a.status(i18n.T("Console for ")+name+i18n.T(" opened – enter the password in the terminal"), 8000)
			return
		}
	}
	qt.QMessageBox_Warning(a.win.QWidget, title, plain(i18n.T("Open console: ")+err.Error()))
}

var uninstallNote = i18n.T("\n\nAll locks, the service and this app's access will be deleted there. ") +
	i18n.T("SSH stays on, and admin rights taken from the managed account are not given back. ") +
	i18n.T("A boot menu password set before version 0.6.0 stays as well.")

func (a *app) uninstallDevice(id, name string) {
	if a.confirm(i18n.T("Uninstall Hearthguard from ") + name + i18n.T("?") + uninstallNote) {
		a.doHint(i18n.T("Uninstall"), "", func(ctx context.Context) error { return a.h.UninstallDevice(ctx, id) }, nil)
	}
}

func (a *app) emergencyOffAll() {
	if a.confirm(i18n.T("EMERGENCY OFF for ALL PCs? All restrictions are lifted until you switch each PC on again.")) {
		a.doHint(i18n.T("Emergency off"), "", func(ctx context.Context) error { return a.h.EmergencyOffAll(ctx, true) }, nil)
	}
}

func (a *app) uninstallAll() {
	var names []string
	for _, c := range a.prev {
		for _, d := range c.Devices {
			names = append(names, d.Name+" ("+c.Name+")")
		}
	}
	if len(names) == 0 {
		qt.QMessageBox_Information(a.win.QWidget, title, i18n.T("No managed PC is registered."))
		return
	}
	if a.confirm(i18n.T("Uninstall Hearthguard from ALL managed PCs?\n\n") + strings.Join(names, "\n") + uninstallNote) {
		a.doHint(i18n.T("Uninstall all"), "", a.h.UninstallAll, nil)
	}
}

func (a *app) removeDevice(id, name string) {
	if !a.confirm(name + i18n.T(": remove this device? The managed PC is released (no more rules).")) {
		return
	}
	a.do(i18n.T("Remove device"), func(ctx context.Context) error { return a.h.RemoveDevice(ctx, id, false) }, func(err error) {
		if a.confirm(err.Error() + i18n.T("\n\nRemove it anyway? The managed PC then keeps enforcing the ") +
			i18n.T("last rules until Hearthguard is uninstalled there.")) {
			a.do(i18n.T("Remove device"), func(ctx context.Context) error { return a.h.RemoveDevice(ctx, id, true) }, nil)
		}
	})
}

// ── Dialogs ──

// dialog shows a window with the given buttons; fill adds the content. true = confirmed
// with OK.
func (a *app) dialog(caption string, buttons qt.QDialogButtonBox__StandardButton, fill func(dlg *qt.QDialog, lay *qt.QVBoxLayout)) bool {
	dlg := qt.NewQDialog(a.win.QWidget)
	dlg.SetWindowTitle(caption)
	lay := qt.NewQVBoxLayout(dlg.QWidget)
	fill(dlg, lay)
	bb := qt.NewQDialogButtonBox4(buttons)
	bb.OnAccepted(dlg.Accept)
	bb.OnRejected(dlg.Reject)
	lay.AddWidget(bb.QWidget)
	return dlg.Exec() == int(qt.QDialog__Accepted)
}

// form: dialog with input fields and OK/Cancel.
func (a *app) form(caption string, fill func(f *qt.QFormLayout)) bool {
	return a.dialog(caption, qt.QDialogButtonBox__Ok|qt.QDialogButtonBox__Cancel, func(_ *qt.QDialog, lay *qt.QVBoxLayout) {
		f := qt.NewQFormLayout2()
		fill(f)
		lay.AddLayout(f.QLayout)
	})
}

func minutesBox(val int) *qt.QSpinBox {
	sp := qt.NewQSpinBox2()
	sp.SetRange(0, 24*60)
	sp.SetSingleStep(15)
	sp.SetSuffix(i18n.T(" min"))
	sp.SetValue(val)
	return sp
}

// addGroupDialog asks: at home (a child with screen time) or in the office (no time rules)?
func (a *app) addGroupDialog(office bool) {
	name := qt.NewQLineEdit2()
	home, work := qt.NewQRadioButton3(i18n.T("At home – screen time for children")), qt.NewQRadioButton3(i18n.T("In the office – no time limits"))
	limit := minutesBox(90)
	note := qt.NewQLabel3(i18n.T("In the office no usage times are recorded. Locking down, shutting down, console and overview work as usual."))
	note.SetWordWrap(true)
	show := func(isOffice bool) {
		limit.SetEnabled(!isOffice)
		note.SetVisible(isOffice)
		name.SetPlaceholderText(map[bool]string{true: i18n.T("e.g. Accounting"), false: i18n.T("e.g. Mia")}[isOffice])
	}
	work.OnToggled(show)
	home.SetChecked(!office)
	work.SetChecked(office)
	show(office)
	if !a.form(i18n.T("Add child / office"), func(f *qt.QFormLayout) {
		f.AddRow3(i18n.T("Where?"), home.QWidget)
		f.AddRow3("", work.QWidget)
		f.AddRow3("Name:", name.QWidget)
		f.AddRow3(i18n.T("Screen time per day:"), limit.QWidget)
		f.AddRowWithWidget(note.QWidget)
	}) {
		return
	}
	n, m, isOffice := name.Text(), limit.Value(), work.IsChecked()
	a.do(i18n.T("Add child / office"), func(context.Context) error {
		if isOffice {
			_, err := a.h.AddOffice(n)
			return err
		}
		_, err := a.h.AddChild(n, m)
		return err
	}, nil)
}

func (a *app) rulesDialog(id string) {
	c, ok := a.child(id)
	if !ok {
		return
	}
	limit := minutesBox(c.Rules.LimitSeconds / 60)
	window := qt.NewQCheckBox3(i18n.T("Only within this time window"))
	window.SetChecked(c.Rules.From != "")
	timeEdit := func(hm string, defHour int) *qt.QTimeEdit {
		te := qt.NewQTimeEdit2()
		te.SetDisplayFormat("HH:mm")
		t := qt.NewQTime2(defHour, 0)
		if m, ok := protocol.ParseHM(hm); ok {
			t = qt.NewQTime2(m/60, m%60)
		}
		te.SetTime(*t)
		return te
	}
	from, until := timeEdit(c.Rules.From, 8), timeEdit(c.Rules.Until, 20)
	if !a.form(i18n.T("Rules for ")+c.Name, func(f *qt.QFormLayout) {
		f.AddRow3(i18n.T("Screen time per day:"), limit.QWidget)
		f.AddRowWithWidget(window.QWidget)
		f.AddRow3(i18n.T("Allowed from:"), from.QWidget)
		f.AddRow3(i18n.T("Allowed until:"), until.QWidget)
	}) {
		return
	}
	m, fromS, untilS := limit.Value(), "", ""
	if window.IsChecked() {
		fromS, untilS = from.Time().ToStringWithFormat("HH:mm"), until.Time().ToStringWithFormat("HH:mm")
	}
	a.do(i18n.T("Save rules"), func(ctx context.Context) error { return a.h.SetRules(ctx, id, m, fromS, untilS) }, nil)
}

func (a *app) addDeviceDialog() {
	children := a.prev
	if len(children) == 0 {
		qt.QMessageBox_Information(a.win.QWidget, title, i18n.T("Please add a child or an office first."))
		return
	}
	host := qt.NewQLineEdit2()
	host.SetPlaceholderText(i18n.T("Host name or IP, e.g. 192.168.1.50"))
	combo := qt.NewQComboBox2()
	for _, c := range children {
		combo.AddItem(c.Name)
	}
	if !a.form(i18n.T("Add device"), func(f *qt.QFormLayout) {
		hint := qt.NewQLabel3(i18n.T("The managed PC must already be set up (see \"Set up PC\")."))
		hint.SetWordWrap(true)
		f.AddRowWithWidget(hint.QWidget)
		f.AddRow3(i18n.T("Address:"), host.QWidget)
		f.AddRow3(i18n.T("Belongs to:"), combo.QWidget)
	}) {
		return
	}
	h, id := host.Text(), children[max(combo.CurrentIndex(), 0)].ID
	a.do(i18n.T("Add device"), func(ctx context.Context) error { return a.h.AddDevice(ctx, h, id) }, nil)
}

// installDialog sets up a managed PC over SSH (copy the agent, run "setup" with sudo) and
// then assigns it to the child.
func (a *app) installDialog() {
	children := a.prev
	if len(children) == 0 {
		qt.QMessageBox_Information(a.win.QWidget, title, i18n.T("Please add a child or an office first."))
		return
	}
	host, admin, pass, child := qt.NewQLineEdit2(), qt.NewQLineEdit2(), qt.NewQLineEdit2(), qt.NewQLineEdit2()
	host.SetPlaceholderText(i18n.T("Host name or IP, e.g. 192.168.1.50"))
	admin.SetText(os.Getenv("USER")) // exactly like this, upper/lower case matters
	admin.SetPlaceholderText(i18n.T("Your account on the managed PC (with sudo rights)"))
	pass.SetEchoMode(qt.QLineEdit__Password)
	pass.SetPlaceholderText(i18n.T("is not stored"))
	child.SetPlaceholderText(i18n.T("User name on that PC, e.g. mia"))
	combo := qt.NewQComboBox2()
	for _, c := range children {
		combo.AddItem(c.Name)
	}
	lock := qt.NewQCheckBox3(i18n.T("Block installing software and system settings (recommended)"))
	lock.SetChecked(true)
	lock.SetToolTip(i18n.T("Installing software, system services, clock, firewall and admin programs then need the password\nof an admin. Wi-Fi, shutting down, USB sticks and sound stay allowed.\nSelf-installed Flatpaks (possible without admin) are closed when they start."))
	rmAdmin := qt.NewQCheckBox3(i18n.T("Remove admin rights from the managed account"))
	rmAdmin.SetChecked(true)
	rmAdmin.SetToolTip(i18n.T("Admins are never locked, so rules only apply to accounts without admin rights.\nHappens only if there is another admin account on the managed PC (e.g. yours)."))
	grub1, grub2 := qt.NewQLineEdit2(), qt.NewQLineEdit2()
	for _, g := range []*qt.QLineEdit{grub1, grub2} {
		g.SetEchoMode(qt.QLineEdit__Password)
	}
	grub1.SetPlaceholderText(i18n.T("leave empty = do not change"))
	grub1.SetToolTip(i18n.T("Protects the boot menu: starting needs no password, but editing entries (and thereby\n") +
		i18n.T("bypassing Hearthguard) does. Keep it safe – it can only be reset at the managed PC."))
	grub2.SetPlaceholderText(i18n.T("Repeat the boot menu password"))
	manual := false
	if !a.form(i18n.T("Set up PC"), func(f *qt.QFormLayout) {
		hint := qt.NewQLabel3(i18n.T("Hearthguard is copied to the managed PC over SSH and set up there. ") +
			i18n.T("SSH must be enabled on the managed PC – run this once in a terminal there:<br>") +
			"<code>sudo systemctl enable --now sshd</code>")
		hint.SetWordWrap(true)
		f.AddRowWithWidget(hint.QWidget)
		f.AddRow3(i18n.T("Address:"), host.QWidget)
		f.AddRow3(i18n.T("Admin account:"), admin.QWidget)
		f.AddRow3(i18n.T("Password:"), pass.QWidget)
		f.AddRow3(i18n.T("Managed account:"), child.QWidget)
		f.AddRow3(i18n.T("Belongs to:"), combo.QWidget)
		f.AddRowWithWidget(lock.QWidget)
		f.AddRowWithWidget(rmAdmin.QWidget)
		f.AddRow3(i18n.T("Boot menu password:"), grub1.QWidget)
		f.AddRow3("", grub2.QWidget)
		f.AddRowWithWidget(button("", i18n.T("Set up without SSH (show command) …"), "", func() {
			manual = true
			qt.QApplication_ActiveModalWidget().Close()
		}).QWidget)
	}) {
		if manual {
			a.setupDialog()
		}
		return
	}
	if grub1.Text() != grub2.Text() {
		qt.QMessageBox_Warning(a.win.QWidget, title, i18n.T("The two boot menu passwords do not match."))
		return
	}
	askpass, _ := os.Executable()
	o := parent.InstallOptions{Host: host.Text(), Admin: admin.Text(), ChildUser: child.Text(),
		Password: pass.Text(), AskPass: askpass, Lockdown: lock.IsChecked(), RemoveAdmin: rmAdmin.IsChecked(),
		GrubPassword: grub1.Text()}
	id := children[max(combo.CurrentIndex(), 0)].ID
	a.doHint(i18n.T("Set up PC"), "", func(ctx context.Context) error {
		out, err := parent.Install(ctx, o)
		if err != nil {
			return err
		}
		// the service is just restarting – wait briefly if it does not answer yet
		for try := 0; ; try++ {
			err = a.h.AddDevice(ctx, o.Host, id)
			if errors.Is(err, parent.ErrPartlySynced) { // assigned; other devices catch up later
				out += "\n\n" + err.Error()
				err = nil
			}
			if err == nil || try == 4 || ctx.Err() != nil {
				break
			}
			time.Sleep(2 * time.Second)
		}
		if err != nil {
			return fmt.Errorf(i18n.T("set up, but assigning it failed (do it later with \"Add device\"): %w"), err)
		}
		a.h.SetAdminForHost(o.Host, o.Admin) // for the console
		mainthread.Start(func() {
			qt.QMessageBox_Information(a.win.QWidget, title, plain(i18n.T("PC set up and assigned.\n\n")+out))
		})
		return nil
	}, nil)
}

func (a *app) setupDialog() {
	key, err := parent.PublicKey()
	if err != nil {
		qt.QMessageBox_Information(a.win.QWidget, title, i18n.T("To connect to the managed PCs, this PC needs ")+
			i18n.T("an SSH key.\n\nCreate one in a terminal with:\n  ssh-keygen -t ed25519\n\n(Confirm the questions with Enter.) ")+
			i18n.T("Then open this dialog again."))
		return
	}
	cmd := i18n.T("sudo ./hearthguard-agent setup -lock -remove-admin -user ACCOUNT -key '") + key + "'"
	a.dialog(i18n.T("Set up PC"), qt.QDialogButtonBox__Close, func(dlg *qt.QDialog, lay *qt.QVBoxLayout) {
		dlg.Resize(640, 360)
		text := qt.NewQLabel3(i18n.T("<p><b>Once on every managed PC:</b></p><ol>") +
			i18n.T("<li>The person at the PC needs their own account <b>without</b> administrator rights.</li>") +
			i18n.T("<li>Copy the program <code>hearthguard-agent</code> to the managed PC (e.g. on a USB stick).</li>") +
			i18n.T("<li>Run this command in a terminal in that folder – replace <code>ACCOUNT</code> with the ") +
			i18n.T("user name of that account:</li></ol>"))
		text.SetWordWrap(true)
		lay.AddWidget(text.QWidget)
		box := qt.NewQPlainTextEdit3(cmd)
		box.SetReadOnly(true)
		lay.AddWidget(box.QWidget)
		after := qt.NewQLabel3(i18n.T("The command sets up the service and allows this PC to run <b>only</b> ") +
			i18n.T("Hearthguard commands over SSH – no login, no command line. Then use \"Add device\" here."))
		after.SetWordWrap(true)
		lay.AddWidget(after.QWidget)
		var copyBtn *qt.QPushButton
		copyBtn = button("edit-copy", i18n.T("Copy command"), "", func() {
			qt.QGuiApplication_Clipboard().SetText(cmd)
			copyBtn.SetText(i18n.T("Copied ✓"))
		})
		lay.AddWidget(copyBtn.QWidget)
	})
}
