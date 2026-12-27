<p align="center"><img src="docs/wordmark.png" alt="Hearthguard" width="640"></p>

<h3 align="center">Manage Linux PCs from one place – at home and in the office</h3>

<p align="center"><b>English</b> · <a href="README.de.md">Deutsch</a></p>

<p align="center">
  <a href="LICENSE"><img src="docs/badge-license-en.svg" alt="GPL-3.0"></a>
  <img src="docs/badge-linux.svg" alt="Linux: Bazzite, Fedora">
  <a href="https://buymeacoffee.com/woitzi"><img src="docs/badge-coffee.svg" alt="Buy Me a Coffee"></a>
</p>

<p align="center"><a href="https://github.com/Woitzi/hearthguard/releases/latest/download/Hearthguard-x86_64.AppImage"><img src="docs/download-en.svg" alt="Download the AppImage"></a></p>

<p align="center">
  <a href="#quick-start">Quick start</a> ·
  <a href="CONCEPT.md">Concept and roadmap</a> ·
  <a href="https://github.com/Woitzi/hearthguard/releases">All versions</a>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/app-en-dark.png">
    <img src="docs/app-en-light.png" alt="Hearthguard main window: a child with screen time and an office PC (sample data)" width="820">
  </picture>
</p>

## What it does

| Feature | What you get |
|---|---|
| ⏱️ **Screen time** | Daily limit, allowed hours, "+30 min", "Lock now", play time per game; the child sees the time left and can ask for more |
| 🏢 **Office mode** | Groups of PCs without time limits; usage times are not recorded at all |
| 🖥️ **Overview** | Linux version, storage, uptime, restart needed, CPU, graphics card, memory |
| 🔒 **Lockdown** | Installing software and system settings only with an admin password |
| 🔌 **Remote control** | Shut down or restart now or by timer, open an SSH console |
| 🛑 **Emergency off** | Lifts all restrictions at once – in the app or at the PC itself |
| 🌍 **English and German** | App, command line and notices |

Everything runs over **SSH**, without a cloud, an account or a server. The rules keep working while the main PC is off.

> [!NOTE]
> Hearthguard is still young and has only been tried on Bazzite and Fedora. Use it at your own risk.

## Quick start

**1. On your main PC:** [download the AppImage](https://github.com/Woitzi/hearthguard/releases/latest/download/Hearthguard-x86_64.AppImage), make it executable and start it:

```sh
chmod +x Hearthguard-x86_64.AppImage
./Hearthguard-x86_64.AppImage
```

**2. On the PC you want to manage:** switch on SSH and note the address. The person using it needs their own
account **without** admin rights; your admin account stays as it is.

```sh
sudo systemctl enable --now sshd    # Debian/Ubuntu: ssh instead of sshd
hostname -I
```

**3. In the app:** "Add child / office", then "Set up PC" – enter the address, your admin account there and the
account to manage. Hearthguard installs everything else itself.

## Home or office

When you add an entry, Hearthguard asks where the PCs are:

| | At home | In the office |
|---|---|---|
| Entry | one child with one or more PCs | a group of PCs |
| Daily limit, allowed hours, "Lock now" | yes | no |
| Usage and play times | counted | **not recorded** (existing ones are deleted) |
| Lockdown, shutdown, console, load, overview | yes | yes |

The overview shows the Linux version, free disk space, uptime and whether an installed update needs a restart.

## Admin access and emergency off

- **An administrator is never locked** or logged out (member of the group `wheel`, `sudo` or `admin`), even if the
  managed account becomes one later. Other accounts than the managed one are never touched at all. That also
  means: no rules apply to an account with admin rights.
- **Setup refuses to run** if no other admin account could log in at that PC afterwards.
- **An admin can always work at the PC itself:** log in there, or enter the admin password in the managed
  account when something is locked down.
- **Emergency off** lifts all restrictions until you switch it on again; it survives restarts and syncs,
  and time used meanwhile does not count:
  - in the app: "Emergency off" per PC or "EMERGENCY OFF (all)"; `hearthguard emergency-off DEVICE|all`
  - at the PC: start menu → "Hearthguard Emergency Off" (admin password), or
    `sudo hearthguard-agent emergency-off` – works without a network and even if the agent hangs
  - back on: the same button, or `sudo hearthguard-agent emergency-on`
- `sudo hearthguard-agent status` shows what applies at the PC right now.

> [!WARNING]
> **Do not use agent versions 0.5.0 and 0.6.0:** their program-start lock could freeze the managed PC
> completely – no program would start any more, not even for the admin. It was removed in 0.7.0.
> Affected PCs: run the setup again (replaces the agent), or run `sudo systemctl disable --now hearthguard-agent` there.

## More details

<details>
<summary><b>The app in detail: AppImage, autostart, lockdown, console</b></summary>

**As an AppImage** (one file, nothing to install; 64-bit Intel/AMD, Debian 12, Ubuntu 23.04, Fedora 37 or newer,
`ssh` must be available; if Ubuntu/Debian reports `libOpenGL.so.0`: `sudo apt install libopengl0`).

**[⬇ Download the AppImage](https://github.com/Woitzi/hearthguard/releases/latest/download/Hearthguard-x86_64.AppImage)** ([all versions](https://github.com/Woitzi/hearthguard/releases)), then:

```sh
chmod +x Hearthguard-x86_64.AppImage             # make it executable (once)
./Hearthguard-x86_64.AppImage                    # start the app
./Hearthguard-x86_64.AppImage cli status         # command line
```

You only need it on the main PC; the app installs the agent on the other PCs itself ("Set up PC").

Build it yourself (only needs podman):

```sh
packaging/appimage.sh    # → dist/Hearthguard-x86_64.AppImage
```

Autostart: right-click the system tray icon → "Start at login". If you move the AppImage file
afterwards, switch the option off and on again once.

**Or install it:**

```sh
desktop/install.sh               # to ~/.local/bin, with a start menu entry
desktop/install.sh --autostart   # also start in the background at login
```

For each child the app shows time left, play time and devices, with buttons for +15/+30/+60 minutes,
"Lock now", rules (daily limit, time window) and timed shutdown. It syncs every 30 seconds, reports
"Time is up" and unreachable devices through the system tray and keeps running there after you close
the window. "Set up PC" copies the agent to a new managed PC over SSH, sets it up there with sudo
and assigns it to the child (it asks for the admin account and password of the managed PC and does not
store the password). SSH must be enabled on the managed PC (`sudo systemctl enable --now sshd`).
Without SSH, the same dialog shows the command to type in.

During setup you can also **lock down** the managed PC (installing software, system settings, clock,
firewall and admin programs only with an admin password; admin rights removed from the managed account) and set a
**boot menu password** (GRUB). When locked down, the child can only add a new Wi-Fi network for
itself – untick "available to all users" in the Wi-Fi dialog. For each managed PC, "Load" shows CPU,
graphics card, memory and storage (updated every 3 seconds while expanded).

**Console:** for each managed PC, "Console" opens a terminal with SSH to that PC's admin account (e.g. to
install something there); on the command line `hearthguard console DEVICE [ADMINACCOUNT]`.

</details>

<details>
<summary><b>Setting up by hand, what gets installed, removing</b></summary>

The child needs its **own account without administrator rights** (not in `wheel`/`sudo`), otherwise
no rules apply to it. On the main PC, `hearthguard setup-command` shows the matching
command including the key. Then copy `hearthguard-agent` to the managed PC and run:

```sh
sudo ./hearthguard-agent setup -user <account> -key 'ssh-ed25519 AAAA… parent@pc'
```

This sets up:

| What | Where |
|---|---|
| Program | `/usr/local/bin/hearthguard-agent` (writable on Bazzite/Atomic) |
| Service | `/etc/systemd/system/hearthguard-agent.service`, started |
| Account and device ID | `/etc/hearthguard/agent.json` |
| Main PC key, for Hearthguard commands **only** | `/root/.ssh/authorized_keys`: `command="/usr/local/bin/hearthguard-agent ssh",restrict …` |
| Start menu of the child: time left, ask for more | `/usr/local/share/applications/hearthguard-time.desktop`, `hearthguard-ask.desktop` |
| root only with a forced command | `/etc/ssh/sshd_config.d/00-hearthguard.conf` |
| SSH service on, firewall open | `systemctl enable --now sshd`, `firewall-cmd --add-service=ssh` |

Running it several times is harmless (the device ID stays the same). Add `-lock` for the lockdown,
`-unlock` to lift it again and `-remove-admin` to take admin rights away from the managed account.

**Removing it again:** "Uninstall" (one PC) or "Uninstall all" in the app, or `hearthguard uninstall DEVICE`
and `hearthguard uninstall-all yes` on the command line. The agent then deletes the locks, the service, its
settings, the boot menu password and the main app's SSH access; PCs that cannot be reached stay registered.
On the managed PC itself, use `sudo hearthguard-agent uninstall`. The SSH service stays on, and removed admin
rights stay removed (to give them back: `sudo usermod -aG wheel ACCOUNT`), as does a boot menu password set
before 0.6.0 (`sudo rm /boot/grub2/user.cfg`). Update agents older than 0.6.0 with "Set up PC" first.

</details>

<details>
<summary><b>Command line (main PC)</b></summary>

```sh
hearthguard add-child Mia 90             # child with 90 minutes a day
hearthguard rules Mia 90 08:00 20:00     # plus allowed time window
hearthguard add-office Accounting        # office group without time rules
hearthguard add-device child-pc Mia      # assign a PC that is set up (name or IP)
hearthguard status                       # sync and show everything
hearthguard time Mia +30 | lock Mia | unlock Mia
hearthguard answer child-pc yes|no       # when the child asks for more time
hearthguard shutdown child-pc 15 | restart child-pc 15 | cancel-shutdown child-pc
```

Data: `~/.config/hearthguard/household.json`. Day changes and bedtimes follow the time zone of the
main PC (to override: `HEARTHGUARD_TZ=Europe/Berlin`); the managed PCs adopt it.

</details>

<details>
<summary><b>What the agent does</b></summary>

| Event | Effect |
|---|---|
| 5 / 1 minute before the end | desktop notification |
| time used up, bedtime or "lock" | the account is locked (expiry date, also works against auto-login) and logged out – immediately with "lock" |
| "time +30" or "unlock" | the account is unlocked immediately |
| the child asks for more time (start menu, or `hearthguard-agent ask 15`) | the question appears in the app with Yes/No; "Yes" gives the time for today. One open question at a time, at most every 10 minutes |
| "shutdown", "restart" | notifications 5/1 minute before, then `systemctl poweroff` or `systemctl reboot` |
| main PC off | keeps working with the last rules (limit, bedtime, scheduled shutdown) |
| state file damaged | locks as a precaution until new rules arrive |

Games are recognized by Steam's launch process (`reaper SteamLaunch AppId=…`).
Testing without any effect: `hearthguard-agent run -dry-run -config … -state … -socket …` (also without root).

</details>

<details>
<summary><b>Languages</b></summary>

English and German. App, command line and the notices on the managed PC follow the system language.
To choose one yourself: tray icon → "Language / Sprache", or `hearthguard language de|en|auto`.
Every command also has a German name (`hearthguard sperren Mia`); both always work.

</details>

<details>
<summary><b>Building</b></summary>

```sh
desktop/build.sh          # app + command line + agent into dist/ (Qt part in a Distrobox, see the script)
go test ./...
```

</details>

## Contributing and security

Please report bugs and ideas as issues. Security problems (ways around the locks) should not be posted
publicly; please use GitHub's private reporting ("Report a vulnerability"). Known limits are listed openly
in [CONCEPT.md](CONCEPT.md) – Hearthguard protects against children, not against professionals with time
and physical access.

## Support

Do you like Hearthguard? I am happy about a coffee: ☕ https://buymeacoffee.com/woitzi

## Thanks

Thanks to [Kleeblatt](https://github.com/mordu646/kleeblatt) – a small server manager for Debian
over SSH – for the inspiration.

## License

GPL-3.0, see [LICENSE](LICENSE).
