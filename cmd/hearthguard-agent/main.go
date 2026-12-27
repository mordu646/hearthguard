// hearthguard-agent runs as a root service on the managed PC.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"os/user"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // household time zone even without system data

	"github.com/Woitzi/hearthguard/internal/agent"
	"github.com/Woitzi/hearthguard/internal/fsutil"
	"github.com/Woitzi/hearthguard/internal/i18n"
	"github.com/Woitzi/hearthguard/internal/protocol"
)

var usage = i18n.T(`Hearthguard agent `) + agent.Version + i18n.T(`

  sudo hearthguard-agent setup -user ACCOUNT -key "ssh-ed25519 AAAA…"
        set up a managed PC: service, SSH access for Hearthguard commands only
  sudo hearthguard-agent status        what applies on this PC right now
  sudo hearthguard-agent emergency-off lift all restrictions, even if the agent hangs
  sudo hearthguard-agent emergency-on  switch Hearthguard on again
  sudo hearthguard-agent uninstall     remove Hearthguard from this PC
  hearthguard-agent time               for the child: time left today
  hearthguard-agent ask [MINUTES]      for the child: ask for more time (15 minutes)
  hearthguard-agent run [-dry-run]     service (started by systemd)
  hearthguard-agent ssh                pass on a command from the main app
                                       (called over SSH, not by hand)
`)

func main() {
	log.SetFlags(log.LstdFlags)
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "setup":
		setup(os.Args[2:])
	case "uninstall", "entfernen": // old name: agents 0.6.0 still call it after an update of the file
		fs := flag.NewFlagSet("uninstall", flag.ExitOnError)
		fs.Usage = func() {
			fmt.Fprintln(os.Stderr, i18n.T("sudo hearthguard-agent uninstall – removes Hearthguard from this PC immediately (takes no arguments)"))
		}
		fs.Parse(os.Args[2:])
		if fs.NArg() > 0 {
			fs.Usage()
			os.Exit(2)
		}
		if os.Geteuid() != 0 {
			log.Fatal(i18n.T("Please run with sudo."))
		}
		if err := agent.Uninstall("", agent.RunCommand, os.Stdout); err != nil {
			log.Fatalf(i18n.T("Not everything was removed:\n%v"), err)
		}
		fmt.Println(i18n.T("Hearthguard has been removed."))
	case "emergency-off", "not-aus":
		emergency(true)
	case "emergency-on", "not-aus-ende":
		emergency(false)
	case "status":
		if os.Geteuid() != 0 {
			log.Fatal(i18n.T("Please run with sudo."))
		}
		var b bytes.Buffer
		var st protocol.Status
		err := agent.Forward(strings.NewReader(""), &b, agent.SocketPath())
		if err == nil {
			st, err = protocol.DecodeStatus(b.Bytes())
		}
		if err != nil {
			log.Fatal(err)
		}
		yes := map[bool]string{true: i18n.T("yes"), false: i18n.T("no")}
		fmt.Printf(i18n.T("Agent %s\nEmergency off: %s\nAccount locked: %s\nAccount is an admin (never locked): %s\n"),
			st.Version, yes[st.EmergencyOff], yes[st.Locked], yes[st.ChildIsAdmin])
	case "run":
		runAgent(os.Args[2:])
	case "time", "zeit":
		session(os.Args[2:], false)
	case "ask", "bitten":
		session(os.Args[2:], true)
	case "ssh":
		fs := flag.NewFlagSet("ssh", flag.ExitOnError)
		socket := fs.String("socket", agent.SocketPath(), i18n.T("control socket of the agent"))
		fs.Parse(os.Args[2:])
		if err := agent.Forward(os.Stdin, os.Stdout, *socket); err != nil {
			fmt.Fprintln(os.Stderr, "hearthguard:", err)
			os.Exit(1)
		}
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}

// emergency: emergency off/on at the PC itself. Started from the menu (pkexec) there is no
// terminal, so the result is also shown as a notification.
func emergency(on bool) {
	if os.Geteuid() != 0 {
		log.Fatal(i18n.T("Please run with sudo."))
	}
	var b bytes.Buffer
	err := agent.EmergencyOff("", on, agent.RunCommand, &b)
	text := strings.TrimSpace(b.String())
	if err != nil {
		text = i18n.T("Not everything worked:") + "\n" + err.Error()
	}
	if u, e := user.LookupId(os.Getenv("PKEXEC_UID")); e == nil {
		agent.LinuxSystem{}.Notify(u, "Hearthguard", text)
	}
	fmt.Println(text)
	if err != nil {
		os.Exit(1)
	}
}

// session: time left and asking for more, run by the child. Started from the menu
// (-notify) the answer appears as a notification.
func session(args []string, ask bool) {
	fs := flag.NewFlagSet("time/ask", flag.ExitOnError)
	notify := fs.Bool("notify", false, i18n.T("show the answer as a notification"))
	fs.Parse(args)
	var req agent.SessionRequest
	if ask {
		req.Ask = 15
		if fs.NArg() > 0 {
			m, err := strconv.Atoi(fs.Arg(0))
			if err != nil {
				log.Fatalf(i18n.T("%q: give the minutes as a number"), fs.Arg(0))
			}
			req.Ask = m
		}
	}
	st, err := agent.Session(req, agent.SessionSocket)
	text := st.Text()
	if err != nil {
		text = err.Error()
	}
	fmt.Println(text)
	if u, e := user.Current(); *notify && e == nil {
		agent.LinuxSystem{}.Notify(u, i18n.T("My screen time"), text)
	}
	if err != nil {
		os.Exit(1)
	}
}

func setup(args []string) {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	username := fs.String("user", "", i18n.T("Linux user name of the account to manage"))
	key := fs.String("key", "", i18n.T("public SSH key of the main PC (contents of ~/.ssh/id_ed25519.pub)"))
	lock := fs.Bool("lock", false, i18n.T("lock down: block installing software, system settings and admin programs"))
	unlock := fs.Bool("unlock", false, i18n.T("lift the lockdown (without either switch it stays as it is)"))
	rmAdmin := fs.Bool("remove-admin", false, i18n.T("remove admin rights from the managed account (only if there is another admin account)"))
	grub := fs.String("grub-password-file", "", i18n.T("set the GRUB password: file containing the hash (grub.pbkdf2.sha512…, e.g. from grub2-mkpasswd-pbkdf2)"))
	fs.Parse(args)
	if *username == "" || *key == "" {
		fs.Usage()
		os.Exit(2)
	}
	if os.Geteuid() != 0 {
		log.Fatal(i18n.T("Please run with sudo."))
	}
	o := agent.SetupOptions{User: *username, Key: *key, Run: agent.RunCommand, Out: os.Stdout, RemoveAdmin: *rmAdmin, SudoUser: os.Getenv("SUDO_USER")}
	if *lock || *unlock {
		on := *lock && !*unlock
		o.Lockdown = &on
	}
	if *grub != "" {
		f, err := os.Open(*grub)
		if err != nil {
			log.Fatal(err)
		}
		o.GrubHash, err = agent.ReadGrubHash(f)
		f.Close()
		if err != nil {
			log.Fatal(err)
		}
	}
	err := agent.Setup(o)
	if err != nil {
		log.Fatalf(i18n.T("Setup failed: %v"), err)
	}
}

func runAgent(args []string) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	cfgPath := fs.String("config", agent.ConfigPath, i18n.T("configuration file"))
	statePath := fs.String("state", "/var/lib/hearthguard/state.json", i18n.T("state file"))
	socket := fs.String("socket", agent.SocketPath(), i18n.T("control socket"))
	dryRun := fs.Bool("dry-run", false, i18n.T("dry run: only log, never log out, lock or shut down"))
	interval := fs.Duration("interval", 15*time.Second, i18n.T("check interval"))
	peerPort := fs.Int("peer-port", protocol.PeerPort, i18n.T("UDP port for syncing with the child's other PCs (0 = off)"))
	fs.Parse(args)

	var cfg agent.Config
	if err := fsutil.ReadJSON(*cfgPath, &cfg); err != nil {
		log.Fatalf(i18n.T("Configuration %s: %v (run \"hearthguard-agent setup\" first)"), *cfgPath, err)
	}
	if !*dryRun && os.Geteuid() != 0 {
		log.Fatal(i18n.T("The agent must run as root (or use -dry-run for testing)."))
	}
	a := &agent.Agent{Cfg: cfg, StatePath: *statePath, Sys: agent.LinuxSystem{DryRun: *dryRun}, Interval: *interval}
	if err := a.Init(); err != nil {
		log.Fatal(err)
	}
	ln, err := agent.Listen(*socket)
	if err != nil {
		log.Fatalf(i18n.T("Control socket %s: %v"), *socket, err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go a.Serve(ctx, ln)
	if os.Geteuid() == 0 {
		// only shows the time left and takes questions – protection works without it
		if ln, err := a.ListenSession(agent.SessionSocket); err != nil {
			log.Printf("Session socket: %v", err)
		} else {
			go a.ServeSession(ctx, ln)
		}
	}
	if *peerPort != 0 {
		// without syncing, protection keeps working (the main app distributes the
		// totals)
		go a.RunPeers(ctx, *peerPort, 2*a.Interval) // Interval is only valid after Init
	}
	log.Printf("Hearthguard agent %s running for %s, socket %s%s", agent.Version, cfg.User, *socket, map[bool]string{true: " – DRY RUN"}[*dryRun])
	a.Run(ctx)
}
