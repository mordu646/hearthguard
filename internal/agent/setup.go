package agent

import (
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/Woitzi/hearthguard/internal/fsutil"
	"github.com/Woitzi/hearthguard/internal/i18n"
	"github.com/Woitzi/hearthguard/internal/protocol"
)

//go:embed hearthguard-agent.service
var unitFile []byte

//go:embed hearthguard-emergency-off.desktop
var offEntry []byte

//go:embed hearthguard-time.desktop
var timeEntry []byte

//go:embed hearthguard-ask.desktop
var askEntry []byte

const (
	BinPath    = "/usr/local/bin/hearthguard-agent"
	ConfigPath = "/etc/hearthguard/agent.json"
	unitPath   = "/etc/systemd/system/hearthguard-agent.service"
	// 00-: sshd uses the value read FIRST, and settings files are read sorted by name
	// (Fedora creates e.g. 01-permitrootlogin.conf).
	offEntryPath = "/usr/local/share/applications/hearthguard-emergency-off.desktop"
	// for the child: time left, ask for more
	timeEntryPath = "/usr/local/share/applications/hearthguard-time.desktop"
	askEntryPath  = "/usr/local/share/applications/hearthguard-ask.desktop"
	sshdDropIn    = "/etc/ssh/sshd_config.d/00-hearthguard.conf"
	// The parent's key may run ONLY this command – no shell, no forwarding, no terminal
	// (restrict).
	forcedPrefix = `command="` + BinPath + ` ssh",restrict `
)

// SetupOptions: what "hearthguard-agent setup" sets up.
type SetupOptions struct {
	User string // the child's Linux account
	Key  string // public SSH key of the main PC
	// Root: prefix for all paths (tests only); empty = real system.
	Root string
	// Run executes system commands; nil = not at all (tests).
	Run func(name string, args ...string) error
	Out io.Writer
	// Lockdown (stage 2): Lockdown = polkit rule + closing user Flatpaks (nil = as
	// before; running setup again never lifts it silently); RemoveAdmin = take the child
	// account out of the admin groups; GrubHash = set the GRUB password ("" = do not
	// change).
	Lockdown    *bool
	RemoveAdmin bool
	GrubHash    string
	SudoUser    string // who runs setup with sudo ("" = unknown)
}

// Setup sets up the managed PC (as root). Running it several times is harmless: the device
// ID and existing keys are kept.
func Setup(o SetupOptions) error {
	path := func(p string) string { return filepath.Join(o.Root, p) }
	run := func(name string, args ...string) error {
		if o.Run == nil {
			return nil
		}
		return o.Run(name, args...)
	}
	out := o.Out
	if out == nil {
		out = io.Discard
	}
	key, err := parseKey(o.Key)
	if err != nil {
		return err
	}
	if o.Root == "" {
		if _, err := exec.LookPath("sshd"); err != nil {
			return errors.New(i18n.T("SSH server missing – please install the package openssh-server first"))
		}
	}
	u, err := user.Lookup(o.User)
	if err != nil {
		return fmt.Errorf(i18n.T("managed account %q does not exist: %w"), o.User, err)
	}
	// An administrator must always be able to log in at the PC – otherwise change nothing.
	if !hasAdmin(o.Root, o.User, o.SudoUser) {
		return errors.New(i18n.T("no other admin account that can log in at this PC – create one first, otherwise nobody could manage it any more"))
	}
	stillAdmin := false
	if o.RemoveAdmin {
		removed, err := RemoveAdmin(o.Root, o.User, run)
		switch {
		case err != nil:
			fmt.Fprintf(out, i18n.T("WARNING: admin rights not removed: %v\n"), err)
		case len(removed) > 0:
			fmt.Fprintf(out, i18n.T("Admin rights removed from %s (groups: %s) – takes effect at the next login.\n"),
				o.User, strings.Join(removed, ", "))
		}
		if o.Root == "" && IsAdmin(u) { // reads the groups again
			// e.g. primary group wheel, or group only in /usr/lib/group
			stillAdmin = true
			fmt.Fprintf(out, i18n.T("WARNING: %s still has admin rights – please check by hand (Settings → Users).\n"), o.User)
		}
	} else if IsAdmin(u) {
		stillAdmin = true
		fmt.Fprintf(out, i18n.T("WARNING: %s is an administrator (wheel/sudo). Admins are never locked, so NO rules apply.\n")+
			i18n.T("Use an account without admin rights, or run setup with -remove-admin.\n"), o.User)
	}

	// 1. Program to /usr/local/bin (writable on Bazzite/Fedora Atomic)
	if err := installBinary(path(BinPath)); err != nil {
		return fmt.Errorf(i18n.T("copying the program: %w"), err)
	}
	// 2. Configuration (the device ID stays the same when setup is run again)
	var cfg Config
	if err := fsutil.ReadJSON(path(ConfigPath), &cfg); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if cfg.User != "" && cfg.User != o.User {
		// different managed account: unlock the old account and register as a new device
		// (new ID → the agent starts with an empty state)
		if err := unlockAccount(o.Root, cfg.User, run); err != nil {
			fmt.Fprintf(out, i18n.T("Note: unlocking old account %s: %v\n"), cfg.User, err)
		}
		fmt.Fprintf(out, i18n.T("Account changed (%s → %s): please add the device again in the main app.\n"), cfg.User, o.User)
		cfg.DeviceID = ""
	}
	if cfg.DeviceID == "" {
		cfg.DeviceID = protocol.NewID(9)
	}
	cfg.User = o.User
	if o.Lockdown != nil {
		cfg.Lockdown = *o.Lockdown
	}
	// The agent creates the polkit rule itself as soon as the main app has set up the
	// device (and removes it again when the device is removed).
	if cfg.Lockdown {
		if _, err := PolkitRules(o.User); err != nil {
			return err
		}
		fmt.Fprintf(out, i18n.T("Locked down for %s: installing, system services, clock, firewall, admin programs\n")+
			i18n.T("(takes effect once the device is registered in the main app).\n"), o.User)
	} else {
		fmt.Fprintln(out, i18n.T("Not locked down (enable with -lock)."))
	}
	if o.GrubHash != "" {
		if err := SetGrubPassword(o.Root, o.GrubHash); err != nil {
			fmt.Fprintf(out, i18n.T("WARNING: %v\n"), err)
		} else {
			cfg.GrubPassword = true
			fmt.Fprintln(out, i18n.T("Boot menu password (GRUB) set – starting still works without it, editing needs the password."))
		}
	}
	if err := fsutil.WriteJSON(path(ConfigPath), &cfg); err != nil {
		return err
	}
	// If an uninstall got stuck, the new setup wins: otherwise the service would continue
	// it at startup.
	var old State
	if fsutil.ReadJSON(path(stateDir+"/state.json"), &old) == nil && old.Removing {
		// otherwise the service, which is still running, would write the file again right
		// away
		if err := run("systemctl", "stop", "hearthguard-agent.service"); err != nil {
			fmt.Fprintf(out, i18n.T("Note: %v\n"), err)
		}
		if err := os.Remove(path(stateDir + "/state.json")); err != nil {
			return err
		}
	}
	// 3. Service
	if err := fsutil.WriteFile(path(unitPath), unitFile, 0o644); err != nil {
		return err
	}
	for p, entry := range map[string][]byte{offEntryPath: offEntry, timeEntryPath: timeEntry, askEntryPath: askEntry} {
		if err := fsutil.WriteFile(path(p), entry, 0o644); err != nil {
			fmt.Fprintf(out, i18n.T("Note: %v\n"), err) // only the menu entry is missing
		}
	}
	if _, err := os.Stat(path(OffPath)); err == nil {
		fmt.Fprintln(out, i18n.T("NOTE: the emergency off is active, no rules apply. Switch on again: sudo hearthguard-agent emergency-on"))
	}
	// 4. Register the parent's key with a forced command for root
	rootHome := "/root"
	if ru, err := user.Lookup("root"); err == nil {
		rootHome = ru.HomeDir
	}
	if err := addAuthorizedKey(path(filepath.Join(rootHome, ".ssh", "authorized_keys")), key); err != nil {
		return fmt.Errorf(i18n.T("registering the key: %w"), err)
	}
	// 5. sshd: root only with a forced command (otherwise not at all)
	if err := fsutil.WriteFile(path(sshdDropIn), []byte("# Hearthguard: root may only log in with a forced command\n"+
		"PermitRootLogin forced-commands-only\n"), 0o644); err != nil {
		return err
	}
	if b, err := os.ReadFile(path("/etc/ssh/sshd_config")); err == nil && !strings.Contains(string(b), "sshd_config.d") {
		fmt.Fprint(out, i18n.T("NOTE: /etc/ssh/sshd_config does not include sshd_config.d – please add\n")+
			i18n.T("\"PermitRootLogin forced-commands-only\" there yourself.\n"))
	}

	// 6. System services (errors with the firewall/SELinux are only notes)
	type step struct {
		must bool
		cmd  []string
	}
	sshd := sshdUnit()
	steps := []step{
		{false, []string{"restorecon", "-R", filepath.Join(rootHome, ".ssh"), BinPath}},
		{true, []string{"systemctl", "daemon-reload"}},
		{true, []string{"systemctl", "enable", "--now", sshd}},   // also creates /run/sshd
		{true, []string{"sshd", "-t"}},                           // check the new setting …
		{true, []string{"systemctl", "reload-or-restart", sshd}}, // … and apply it
		{true, []string{"systemctl", "enable", "hearthguard-agent.service"}},
		{true, []string{"systemctl", "restart", "hearthguard-agent.service"}},
	}
	if _, err := exec.LookPath("firewall-cmd"); err == nil {
		steps = append(steps, step{false, []string{"firewall-cmd", "--permanent", "--add-service=ssh"}},
			step{false, []string{"firewall-cmd", "--permanent", fmt.Sprintf("--add-port=%d/udp", protocol.PeerPort)}},
			step{false, []string{"firewall-cmd", "--reload"}})
	}
	for _, s := range steps {
		if err := run(s.cmd[0], s.cmd[1:]...); err != nil {
			if s.must {
				return err
			}
			fmt.Fprintf(out, i18n.T("Note: %v\n"), err)
		}
	}

	fmt.Fprintln(out, i18n.T("Emergency off at this PC: start menu → \"Hearthguard Emergency Off\", or sudo hearthguard-agent emergency-off"))
	host, _ := os.Hostname()
	if stillAdmin {
		fmt.Fprintf(out, i18n.T("\nSet up, BUT NO RULES APPLY: %s still has admin rights, and admins are never locked.\n"), o.User)
	} else {
		fmt.Fprintf(out, i18n.T("\nDone. Hearthguard now manages the account %s.\n"), o.User)
	}
	fmt.Fprintf(out, i18n.T("Add this device in the main app:\n  Address: %s%s\n  Device ID: %s\n"),
		host, ipList(), cfg.DeviceID)
	return nil
}

// parseKey checks a public SSH key ("type base64 [comment]") and returns "type base64"
// – the comment is dropped so that nothing foreign gets into the authorized_keys line.
func parseKey(k string) (string, error) {
	f := strings.Fields(k)
	if len(f) < 2 || strings.ContainsAny(k, "\n\r\"") {
		return "", errors.New(i18n.T("not a public SSH key (expected e.g. \"ssh-ed25519 AAAA…\")"))
	}
	switch f[0] {
	case "ssh-ed25519", "ecdsa-sha2-nistp256", "ecdsa-sha2-nistp384", "ecdsa-sha2-nistp521",
		"ssh-rsa", "sk-ssh-ed25519@openssh.com", "sk-ecdsa-sha2-nistp256@openssh.com":
	default:
		return "", fmt.Errorf(i18n.T("unknown key type %q"), f[0])
	}
	if _, err := base64.StdEncoding.DecodeString(f[1]); err != nil {
		return "", fmt.Errorf(i18n.T("key damaged: %w"), err)
	}
	return f[0] + " " + f[1], nil
}

// addAuthorizedKey registers the key with a forced command. If it is already there (even
// without restrictions), the line is replaced.
func addAuthorizedKey(file, key string) error {
	old, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var lines []string
	for line := range strings.Lines(string(old)) {
		line = strings.TrimRight(line, "\n")
		if line != "" && !strings.Contains(line, key) {
			lines = append(lines, line)
		}
	}
	lines = append(lines, forcedPrefix+key+" hearthguard-parent")
	return fsutil.WriteFile(file, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

func installBinary(dst string) error {
	src, err := os.Executable()
	if err != nil {
		return err
	}
	if same, _ := filepath.EvalSymlinks(src); same == dst {
		return nil
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return fsutil.WriteFile(dst, b, 0o755)
}

// sshdUnit: Fedora/Arch call the service sshd, Debian/Ubuntu ssh (there sshd is only an
// alias, which "systemctl enable" refuses).
func sshdUnit() string {
	for _, dir := range []string{"/usr/lib/systemd/system", "/lib/systemd/system"} {
		if _, err := os.Stat(dir + "/sshd.service"); err == nil {
			return "sshd.service"
		}
		if _, err := os.Stat(dir + "/ssh.service"); err == nil {
			return "ssh.service"
		}
	}
	return "sshd.service"
}

func ipList() string {
	addrs, _ := net.InterfaceAddrs()
	var ips []string
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() {
			ips = append(ips, n.IP.String())
		}
	}
	if len(ips) == 0 {
		return ""
	}
	return " (IP: " + strings.Join(ips, ", ") + ")"
}
