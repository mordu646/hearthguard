// hearthguard: main program for the command line (the Qt app uses the same core). Talks
// to the managed PCs over SSH.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/Woitzi/hearthguard/internal/i18n"
	"github.com/Woitzi/hearthguard/internal/parent"
	"github.com/Woitzi/hearthguard/internal/view"
)

var usage = i18n.T(`Hearthguard – main program

  hearthguard status                      sync and show all devices
  hearthguard add-child NAME MINUTES      add a child with a daily limit
  hearthguard add-office NAME             add an office group (no time rules, no usage times)
  hearthguard rules CHILD MINUTES [FROM UNTIL]   limit and time window (HH:MM)
  hearthguard add-device ADDRESS CHILD    add a managed PC that is already set up
  hearthguard time CHILD +30|-15          give/take time for today
  hearthguard answer DEVICE yes|no        answer when the child asks for more time
  hearthguard lock CHILD                  lock for today (logs out immediately)
  hearthguard unlock CHILD
  hearthguard shutdown DEVICE [MINUTES]   shut down (now or in X min)
  hearthguard restart DEVICE [MINUTES]    restart (now or in X min), e.g. for an installed update
  hearthguard cancel-shutdown DEVICE      cancel a planned shutdown or restart
  hearthguard emergency-off DEVICE|all    lift all restrictions until further notice
  hearthguard emergency-on DEVICE|all     switch the rules on again
  hearthguard remove-device DEVICE [force]  release and remove a device
  hearthguard uninstall DEVICE            remove Hearthguard from the managed PC completely
  hearthguard uninstall-all yes           … from all managed PCs
  hearthguard remove-child CHILD
  hearthguard console DEVICE [ADMIN]      SSH console to the managed PC's admin account
                                          (give ADMIN once, it is remembered)
  hearthguard setup-command               show the command for a new managed PC
  hearthguard language auto|de|en         language of the app and the command line

CHILD/DEVICE: name, ID or (for devices) address.
`)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, i18n.T("Error:"), err)
		os.Exit(1)
	}
}

// German names of the commands (both work, whatever the language).
var german = map[string]string{
	"kind-neu": "add-child", "kind-weg": "remove-child", "regeln": "rules", "zeit": "time", "antwort": "answer",
	"geraet-neu": "add-device", "geraet-weg": "remove-device", "sperren": "lock", "freigeben": "unlock",
	"aus": "shutdown", "neustart": "restart", "aus-abbrechen": "cancel-shutdown", "konsole": "console", "einrichten": "setup-command",
	"deinstallieren": "uninstall", "alle-deinstallieren": "uninstall-all", "sprache": "language", "buero-neu": "add-office", "not-aus": "emergency-off", "not-aus-ende": "emergency-on",
}

// args reads the arguments of a command; missing ones are reported as an error.
type args []string

func (a args) at(i int) (string, error) {
	if i >= len(a) {
		return "", errors.New(i18n.T("too few arguments – run \"hearthguard\" without arguments for help"))
	}
	return a[i], nil
}

func (a args) minutes(i int) (int, error) {
	s, err := a.at(i)
	if err != nil {
		return 0, err
	}
	m, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf(i18n.T("%q: give the minutes as a number"), s)
	}
	return m, nil
}

func run(cmdline []string) error {
	if len(cmdline) == 0 || slices.Contains([]string{"help", "-h", "--help"}, cmdline[0]) {
		fmt.Print(usage)
		return nil
	}
	cmd, a := cmdline[0], args(cmdline)
	if en, ok := german[cmd]; ok {
		cmd = en
	}
	if cmd == "language" {
		l, err := a.at(1)
		if err != nil {
			fmt.Println(i18n.Setting())
			return nil
		}
		if !slices.Contains(i18n.Languages, l) {
			return errors.New(i18n.T("choose auto, de or en"))
		}
		return i18n.SaveSetting(l)
	}
	if cmd == "setup-command" { // does not need the household
		key, err := parent.PublicKey()
		if err != nil {
			return err
		}
		fmt.Printf(i18n.T("On the managed PC (copy the hearthguard-agent program there, then run):\n\n")+
			i18n.T("  sudo ./hearthguard-agent setup -lock -remove-admin -user ACCOUNT -key '%s'\n\n")+
			i18n.T("Then here: hearthguard add-device ADDRESS CHILD\n"), key)
		return nil
	}
	h, err := parent.OpenDefault(os.Getenv("HEARTHGUARD_TZ"), parent.SSH{})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	child := func(i int) (string, error) {
		s, err := a.at(i)
		if err != nil {
			return "", err
		}
		return h.FindChild(s)
	}
	device := func(i int) (string, error) {
		s, err := a.at(i)
		if err != nil {
			return "", err
		}
		return h.FindDevice(s)
	}
	// withChild/withDevice: command whose first argument is a child or a device.
	withChild := func(fn func(id string) error) error {
		id, err := child(1)
		if err != nil {
			return err
		}
		return fn(id)
	}
	withDevice := func(fn func(id string) error) error {
		id, err := device(1)
		if err != nil {
			return err
		}
		return fn(id)
	}

	switch cmd {
	case "status":
		syncErr := h.SyncAll(ctx)
		h.LookupGameNames()
		printStatus(h)
		if syncErr != nil {
			fmt.Println(i18n.T("\nNot reachable (the rules still apply there):\n "), strings.ReplaceAll(syncErr.Error(), "\n", "\n  "))
		}
		return nil
	case "add-child":
		name, err := a.at(1)
		if err != nil {
			return err
		}
		m, err := a.minutes(2)
		if err != nil {
			return err
		}
		_, err = h.AddChild(name, m)
		return err
	case "add-office":
		name, err := a.at(1)
		if err != nil {
			return err
		}
		_, err = h.AddOffice(name)
		return err
	case "emergency-off", "emergency-on":
		on := cmd == "emergency-off"
		if who, _ := a.at(1); who == "all" || who == "alle" {
			return h.EmergencyOffAll(ctx, on)
		}
		return withDevice(func(id string) error { return h.EmergencyOff(ctx, id, on) })
	case "rules":
		return withChild(func(id string) error {
			m, err := a.minutes(2)
			if err != nil {
				return err
			}
			from, _ := a.at(3)
			until, _ := a.at(4)
			return h.SetRules(ctx, id, m, from, until)
		})
	case "add-device":
		host, err := a.at(1)
		if err != nil {
			return err
		}
		id, err := child(2)
		if err != nil {
			return err
		}
		return h.AddDevice(ctx, host, id)
	case "time":
		return withChild(func(id string) error {
			m, err := a.minutes(2)
			if err != nil {
				return err
			}
			return h.AddTime(ctx, id, m)
		})
	case "answer":
		return withDevice(func(id string) error {
			ans, err := a.at(2)
			if err != nil {
				return err
			}
			switch ans {
			case "yes", "ja":
				return h.AnswerAsk(ctx, id, true)
			case "no", "nein":
				return h.AnswerAsk(ctx, id, false)
			}
			return errors.New(i18n.T("answer yes or no"))
		})
	case "lock":
		return withChild(func(id string) error { return h.Block(ctx, id) })
	case "unlock":
		return withChild(func(id string) error { return h.Unblock(ctx, id) })
	case "remove-child":
		return withChild(h.RemoveChild)
	case "shutdown", "restart":
		return withDevice(func(id string) error {
			m := 0
			if len(a) > 2 {
				var err error
				if m, err = a.minutes(2); err != nil || m < 0 {
					return cmpErr(err, i18n.T("minutes must be 0 or more"))
				}
			}
			if cmd == "restart" {
				return h.Restart(ctx, id, m)
			}
			return h.Shutdown(ctx, id, m)
		})
	case "cancel-shutdown":
		return withDevice(func(id string) error { return h.CancelShutdown(ctx, id) })
	case "console":
		return withDevice(func(id string) error {
			if admin, err := a.at(2); err == nil {
				if err := h.SetAdmin(id, admin); err != nil {
					return err
				}
			}
			argv, err := h.ConsoleCommand(id)
			if errors.Is(err, parent.ErrNoAdmin) {
				return errors.New(i18n.T("admin account unknown – give it once: hearthguard console DEVICE ADMINACCOUNT"))
			} else if err != nil {
				return err
			}
			cmd := exec.Command(argv[0], argv[1:]...)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
			return cmd.Run()
		})
	case "uninstall":
		return withDevice(func(id string) error { return h.UninstallDevice(ctx, id) })
	case "uninstall-all":
		if ok, _ := a.at(1); ok != "yes" && ok != "ja" {
			return errors.New(i18n.T("this removes Hearthguard from ALL managed PCs – confirm with: hearthguard uninstall-all yes"))
		}
		return h.UninstallAll(ctx)
	case "remove-device":
		return withDevice(func(id string) error {
			force, _ := a.at(2)
			return h.RemoveDevice(ctx, id, force == "force" || force == "erzwingen")
		})
	}
	return fmt.Errorf(i18n.T("unknown command %q – run \"hearthguard\" for a list"), cmd)
}

func cmpErr(err error, msg string) error {
	if err != nil {
		return err
	}
	return errors.New(msg)
}

func printStatus(h *parent.Household) {
	for _, c := range h.Children() {
		s := view.Child(c)
		fmt.Printf("%s: %s\n", c.Name, strings.Trim(s.Headline+" – "+s.Detail, " –"))
		if s.Games != "" {
			fmt.Println("  " + s.Games)
		}
		for _, d := range c.Devices {
			ds := view.Device(d, h.Loc)
			line := fmt.Sprintf("  %s (%s): %s", d.Name, d.Host, ds.Line)
			if ds.Error != "" {
				line += " – " + ds.Error
			}
			if ds.Shutdown != "" {
				line += " · " + ds.Shutdown
			}
			fmt.Println(line)
			if ds.Ask != "" {
				fmt.Println("    ❓ " + ds.Ask + " – hearthguard answer " + d.Host + " yes|no")
			}
			if ds.Info != "" {
				fmt.Println("    " + ds.Info)
			}
			if ds.Warning != "" {
				fmt.Println("    ⚠ " + ds.Warning)
			}
			if d.Status != nil && d.Err == "" {
				if l := view.LoadLine(d.Status.Load); l != "" {
					fmt.Println("    " + l)
				}
			}
		}
	}
}
