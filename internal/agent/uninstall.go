package agent

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Woitzi/hearthguard/internal/fsutil"
	"github.com/Woitzi/hearthguard/internal/i18n"
	"github.com/Woitzi/hearthguard/internal/protocol"
)

const stateDir = "/var/lib/hearthguard"

// Uninstall undoes what Setup created (as root). Errors while stopping the service or
// unlocking the account abort as long as everything is still in place for a second
// attempt; later ones do not hold up the rest. The SSH service stays on, removed admin
// rights stay removed. root/run as in SetupOptions (tests).
func Uninstall(root string, run func(string, ...string) error, out io.Writer) error {
	path := func(p string) string { return filepath.Join(root, p) }
	var errs []error
	try := func(err error) {
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	var cfg Config
	if err := fsutil.ReadJSON(path(ConfigPath), &cfg); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(out, i18n.T("Note: settings not readable: %v\n"), err) // damaged: remove anyway
	}

	// Stop the service first: otherwise it could lock the account again.
	if _, err := os.Stat(path(unitPath)); err == nil {
		try(run("systemctl", "stop", "hearthguard-agent.service"))
	}
	var unknown user.UnknownUserError
	if _, err := user.Lookup(cfg.User); errors.As(err, &unknown) && cfg.User != "" {
		fmt.Fprintf(out, i18n.T("Note: account %s no longer exists.\n"), cfg.User)
	} else if cfg.User != "" {
		try(unlockAccount(root, cfg.User, run))
	} else {
		fmt.Fprintln(out, i18n.T(`NOTE: managed account unknown – unlock it yourself if necessary: usermod --expiredate "" ACCOUNT`))
	}
	if len(errs) > 0 {
		return errors.Join(append(errs, errors.New(i18n.T("aborted – please try again")))...)
	}
	try(os.Remove(path(polkitRule)))
	for _, p := range []string{offEntryPath, timeEntryPath, askEntryPath} {
		try(os.Remove(path(p)))
	}
	if cfg.GrubPassword {
		try(removeGrubPassword(root))
	} else if b, _ := os.ReadFile(path(grubUserCfg)); strings.Contains(string(b), "GRUB2_PASSWORD=") {
		fmt.Fprintf(out, i18n.T("NOTE: the boot menu password stays set. To remove it: sudo rm %s\n"), grubUserCfg)
	}
	if _, err := os.Stat(path(unitPath)); err == nil {
		try(run("systemctl", "disable", "hearthguard-agent.service"))
	}
	try(os.Remove(path(unitPath)))
	try(run("systemctl", "daemon-reload"))
	if _, err := exec.LookPath("firewall-cmd"); err == nil {
		// only a note: the firewall may be off
		if err := errors.Join(run("firewall-cmd", "--permanent", fmt.Sprintf("--remove-port=%d/udp", protocol.PeerPort)),
			run("firewall-cmd", "--reload")); err != nil {
			fmt.Fprintf(out, i18n.T("Note: %v\n"), err)
		}
	}
	rootHome := "/root"
	if ru, err := user.Lookup("root"); err == nil {
		rootHome = ru.HomeDir
	}
	keys := filepath.Join(rootHome, ".ssh", "authorized_keys")
	try(removeAuthorizedKeys(path(keys)))
	if _, err := exec.LookPath("restorecon"); err == nil {
		run("restorecon", path(keys)) // newly written file: SELinux label
	}
	if err := os.Remove(path(sshdDropIn)); err == nil {
		try(run("systemctl", "try-reload-or-restart", sshdUnit()))
	} else {
		try(err)
	}
	try(removeSession(path))
	try(os.RemoveAll(path(stateDir)))
	try(os.Remove(path(ConfigPath)))
	os.Remove(path(filepath.Dir(ConfigPath))) // only if empty
	try(os.Remove(path(BinPath)))
	return errors.Join(errs...)
}

// removeAuthorizedKeys removes only the lines that Setup created.
func removeAuthorizedKeys(file string) error {
	old, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var keep strings.Builder
	for line := range strings.Lines(string(old)) {
		if !strings.HasPrefix(line, forcedPrefix) {
			keep.WriteString(line)
		}
	}
	if keep.Len() == len(old) {
		return nil
	}
	return fsutil.WriteFile(file, []byte(keep.String()), 0o600)
}

var grubCfgLine = regexp.MustCompile(`^GRUB2_PASSWORD=\S+\s*$`)

// removeGrubPassword deletes user.cfg – only if it contains nothing else.
func removeGrubPassword(root string) error {
	file := filepath.Join(root, grubUserCfg)
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	if !grubCfgLine.Match(b) {
		return fmt.Errorf(i18n.T("%s contains entries of your own – please remove the boot menu password by hand"), grubUserCfg)
	}
	return os.Remove(file)
}
