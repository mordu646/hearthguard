<p align="center"><img src="docs/wordmark.png" alt="Hearthguard" width="640"></p>

<h3 align="center">Linux-PCs zentral verwalten – zuhause und im Büro</h3>

<p align="center"><a href="README.md">English</a> · <b>Deutsch</b></p>

<p align="center">
  <a href="LICENSE"><img src="docs/badge-license-de.svg" alt="GPL-3.0"></a>
  <img src="docs/badge-linux.svg" alt="Linux: Bazzite, Fedora">
  <a href="https://buymeacoffee.com/woitzi"><img src="docs/badge-coffee.svg" alt="Buy Me a Coffee"></a>
</p>

<p align="center"><a href="https://github.com/Woitzi/hearthguard/releases/latest/download/Hearthguard-x86_64.AppImage"><img src="docs/download-de.svg" alt="AppImage herunterladen"></a></p>

<p align="center">
  <a href="#schnellstart">Schnellstart</a> ·
  <a href="KONZEPT.md">Konzept und Fahrplan</a> ·
  <a href="https://github.com/Woitzi/hearthguard/releases">Alle Versionen</a>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/app-de-dark.png">
    <img src="docs/app-de-light.png" alt="Hauptfenster von Hearthguard: ein Kind mit Bildschirmzeit und ein Büro-PC (Beispieldaten)" width="820">
  </picture>
</p>

## Was es kann

| Funktion | Was sie bringt |
|---|---|
| ⏱️ **Bildschirmzeit** | Tageslimit, erlaubte Uhrzeiten, „+30 Min“, „Jetzt sperren“, Spielzeit je Spiel; das Kind sieht seine Restzeit und kann um mehr bitten |
| 🏢 **Büro-Modus** | Gruppen von PCs ohne Zeitlimits; Nutzungszeiten werden gar nicht erfasst |
| 🖥️ **Übersicht** | Linux-Version, Speicherplatz, Laufzeit, Neustart nötig, Prozessor, Grafikkarte, Arbeitsspeicher |
| 🔒 **Abriegeln** | Installieren und Systemeinstellungen nur mit Admin-Passwort |
| 🔌 **Fernsteuerung** | Ausschalten oder neu starten, sofort oder per Timer, SSH-Konsole öffnen |
| 🛑 **Not-Aus** | Hebt alle Sperren sofort auf – in der App oder direkt am PC |
| 🌍 **Deutsch und Englisch** | App, Kommandozeile und Hinweise |

Alles läuft über **SSH**, ohne Cloud, Konto oder Server. Die Regeln gelten auch, wenn der Haupt-PC aus ist.

> [!NOTE]
> Hearthguard ist noch jung und nur auf Bazzite und Fedora erprobt. Nutzung auf eigene Verantwortung.

## Schnellstart

**1. Auf Ihrem Haupt-PC:** [AppImage herunterladen](https://github.com/Woitzi/hearthguard/releases/latest/download/Hearthguard-x86_64.AppImage), ausführbar machen und starten:

```sh
chmod +x Hearthguard-x86_64.AppImage
./Hearthguard-x86_64.AppImage
```

**2. Auf dem PC, den Sie verwalten möchten:** SSH einschalten und die Adresse notieren. Wer ihn benutzt, braucht ein
eigenes Konto **ohne** Admin-Rechte; Ihr Admin-Konto bleibt, wie es ist.

```sh
sudo systemctl enable --now sshd    # Debian/Ubuntu: ssh statt sshd
hostname -I
```

**3. In der App:** „Kind / Büro hinzufügen“, dann „PC einrichten“ – Adresse, Ihr Admin-Konto dort und das
Zielkonto eintragen. Den Rest installiert Hearthguard selbst.

## Zuhause oder Büro

Beim Anlegen fragt Hearthguard, wo die PCs stehen:

| | Zuhause | Im Büro |
|---|---|---|
| Eintrag | ein Kind mit einem oder mehreren PCs | eine Gruppe von PCs |
| Tageslimit, erlaubte Uhrzeiten, „Jetzt sperren“ | ja | nein |
| Nutzungs- und Spielzeiten | werden gezählt | **werden nicht erfasst** (vorhandene gelöscht) |
| Abriegeln, Ausschalten, Konsole, Auslastung, Übersicht | ja | ja |

Die Übersicht zeigt Linux-Version, freien Speicherplatz, Laufzeit und ob ein installiertes Update einen Neustart braucht.

## Admin-Zugang und Not-Aus

- **Ein Administrator wird nie gesperrt** oder abgemeldet (Mitglied der Gruppe `wheel`, `sudo` oder `admin`), auch
  wenn das Zielkonto es erst später wird. Andere Konten als das Zielkonto werden grundsätzlich nicht angefasst. Das
  heißt auch: Für ein Konto mit Admin-Rechten gelten keine Regeln.
- **Die Einrichtung verweigert sich**, wenn sich danach kein anderes Admin-Konto an diesem PC anmelden könnte.
- **Ein Admin kann immer direkt am PC arbeiten:** dort anmelden oder im Zielkonto das Admin-Passwort eingeben,
  wenn etwas abgeriegelt ist.
- **Not-Aus** hebt alle Sperren auf, bis Sie wieder einschalten; er übersteht Neustarts und Abgleiche,
  und die Zeit währenddessen zählt nicht:
  - in der App: „Not-Aus“ je PC oder „NOT-AUS (alle)“; `hearthguard not-aus GERÄT|alle`
  - am PC: Startmenü → „Hearthguard Not-Aus“ (Admin-Passwort) oder `sudo hearthguard-agent not-aus` –
    geht ohne Netzwerk und auch, wenn der Agent hängt
  - wieder ein: derselbe Knopf oder `sudo hearthguard-agent not-aus-ende`
- `sudo hearthguard-agent status` zeigt, was am PC gerade gilt.

> [!WARNING]
> **Agent-Versionen 0.5.0 und 0.6.0 nicht verwenden:** Ihre Programmstart-Sperre konnte den Ziel-PC
> komplett blockieren – kein Programm startete mehr, auch nicht für den Admin. Ab 0.7.0 ist sie entfernt.
> Betroffene PCs: neu einrichten (ersetzt den Agenten) oder dort `sudo systemctl disable --now hearthguard-agent`.

## Mehr Einzelheiten

<details>
<summary><b>Die App im Einzelnen: AppImage, Autostart, Abriegeln, Konsole</b></summary>

**Als AppImage** (eine Datei, nichts zu installieren; 64-Bit-Intel/AMD, Debian 12, Ubuntu 23.04, Fedora 37 oder neuer,
`ssh` muss vorhanden sein; meldet Ubuntu/Debian `libOpenGL.so.0`: `sudo apt install libopengl0`).

**[⬇ AppImage herunterladen](https://github.com/Woitzi/hearthguard/releases/latest/download/Hearthguard-x86_64.AppImage)** ([alle Versionen](https://github.com/Woitzi/hearthguard/releases)), dann:

```sh
chmod +x Hearthguard-x86_64.AppImage             # ausführbar machen (einmalig)
./Hearthguard-x86_64.AppImage                    # App starten
./Hearthguard-x86_64.AppImage cli status         # Kommandozeile
```

Nötig ist sie nur auf dem Haupt-PC; den Agenten installiert die App selbst auf den anderen PCs („PC einrichten“).

Selbst bauen (braucht nur podman):

```sh
packaging/appimage.sh    # → dist/Hearthguard-x86_64.AppImage
```

Autostart: Rechtsklick auf das Symbol in der Kontrollleiste → „Bei der Anmeldung starten“. Wird die
AppImage-Datei danach verschoben, den Haken einmal aus- und wieder einschalten.

**Oder fest installieren:**

```sh
desktop/install.sh               # nach ~/.local/bin, Eintrag im Startmenü
desktop/install.sh --autostart   # zusätzlich bei der Anmeldung im Hintergrund starten
```

Die App zeigt pro Kind Restzeit, Spielzeit und Geräte, mit Knöpfen für +15/+30/+60 Minuten,
„Jetzt sperren“, Regeln (Tageslimit, Zeitfenster) und Ausschalten per Timer. Sie gleicht alle
30 Sekunden ab, meldet „Zeit ist um“ und nicht erreichbare Geräte über die Kontrollleiste und
läuft nach dem Schließen des Fensters dort weiter. „PC einrichten“ überträgt den Agenten
per SSH auf einen neuen Ziel-PC, richtet ihn dort mit sudo ein und ordnet ihn dem Kind zu
(Admin-Konto und Passwort des Ziel-PCs werden abgefragt, nicht gespeichert). Voraussetzung:
SSH ist auf dem Ziel-PC an (`sudo systemctl enable --now sshd`). Ohne SSH zeigt derselbe
Dialog den Befehl zum Abtippen.

Beim Einrichten lässt sich der Ziel-PC zusätzlich **abriegeln** (Installieren, Systemeinstellungen,
Uhrzeit, Firewall und Admin-Programme nur mit Admin-Passwort; Admin-Rechte des Zielkontos entfernen) und ein
**Startmenü-Passwort** (GRUB) setzen. Abgeriegelt kann das Kind ein neues WLAN nur für sich selbst
anlegen – im WLAN-Dialog „für alle Benutzer verfügbar“ abwählen. Je Ziel-PC klappt „Auslastung“ Prozessor, Grafikkarte,
Arbeitsspeicher und Speicherplatz auf (alle 3 Sekunden aktualisiert, solange aufgeklappt).

**Konsole:** Je Ziel-PC öffnet „Konsole“ ein Terminal mit SSH zum Admin-Konto dieses PCs (z. B. um
dort etwas zu installieren); per Kommandozeile `hearthguard konsole GERÄT [ADMINKONTO]`.

</details>

<details>
<summary><b>Von Hand einrichten, was installiert wird, wieder entfernen</b></summary>

Das Kind braucht ein **eigenes Konto ohne Administrator-Rechte** (nicht in `wheel`/`sudo`),
sonst gelten dafür keine Regeln. Auf dem Haupt-PC zeigt `hearthguard einrichten` den
passenden Befehl samt Schlüssel. Dann `hearthguard-agent` auf den Ziel-PC kopieren und:

```sh
sudo ./hearthguard-agent setup -user <konto> -key 'ssh-ed25519 AAAA… eltern@pc'
```

Das richtet ein:

| Was | Wo |
|---|---|
| Programm | `/usr/local/bin/hearthguard-agent` (auf Bazzite/Atomic beschreibbar) |
| Dienst | `/etc/systemd/system/hearthguard-agent.service`, gestartet |
| Konto und Geräte-ID | `/etc/hearthguard/agent.json` |
| Haupt-Schlüssel, **nur** für Hearthguard-Befehle | `/root/.ssh/authorized_keys`: `command="/usr/local/bin/hearthguard-agent ssh",restrict …` |
| Startmenü des Kindes: Restzeit, um mehr bitten | `/usr/local/share/applications/hearthguard-time.desktop`, `hearthguard-ask.desktop` |
| root nur mit erzwungenem Befehl | `/etc/ssh/sshd_config.d/00-hearthguard.conf` |
| SSH-Dienst an, Firewall offen | `systemctl enable --now sshd`, `firewall-cmd --add-service=ssh` |

Mehrfach ausführen ist harmlos (Geräte-ID bleibt gleich). Mit `-lock` wird der PC abgeriegelt, `-unlock` hebt das
wieder auf, `-remove-admin` nimmt dem Zielkonto die Admin-Rechte.

**Wieder entfernen:** in der App „Deinstallieren“ (ein PC) oder „Alle deinstallieren“, auf der Kommandozeile
`hearthguard deinstallieren GERÄT` bzw. `hearthguard alle-deinstallieren ja`. Der Agent löscht dann Sperren, Dienst,
Einstellungen, Startmenü-Passwort und den SSH-Zugang der Haupt-App; nicht erreichbare PCs bleiben eingetragen.
Am Ziel-PC selbst geht es mit `sudo hearthguard-agent entfernen`. Der SSH-Dienst bleibt an, und entzogene
Admin-Rechte bleiben entzogen (zurückgeben: `sudo usermod -aG wheel KONTO`), ebenso ein vor 0.6.0
gesetztes Startmenü-Passwort (`sudo rm /boot/grub2/user.cfg`). Agenten vor 0.6.0 zuerst über
„PC einrichten“ aktualisieren.

</details>

<details>
<summary><b>Kommandozeile (Haupt-PC)</b></summary>

```sh
hearthguard kind-neu Mia 90              # Kind mit 90 Minuten am Tag
hearthguard regeln Mia 90 08:00 20:00    # plus erlaubtes Zeitfenster
hearthguard buero-neu Buchhaltung        # Büro-Gruppe ohne Zeitregeln
hearthguard geraet-neu kinder-pc Mia     # eingerichteten PC zuordnen (Name oder IP)
hearthguard status                       # alles abgleichen und anzeigen
hearthguard zeit Mia +30 | sperren Mia | freigeben Mia
hearthguard antwort kinder-pc ja|nein    # wenn das Kind um mehr Zeit bittet
hearthguard aus kinder-pc 15 | neustart kinder-pc 15 | aus-abbrechen kinder-pc
```

Daten: `~/.config/hearthguard/household.json`. Tageswechsel und Sperrzeiten richten sich nach
der Zeitzone des Haupt-PCs (anders: `HEARTHGUARD_TZ=Europe/Berlin`); die Ziel-PCs übernehmen sie.

</details>

<details>
<summary><b>Was der Agent tut</b></summary>

| Ereignis | Wirkung |
|---|---|
| 5 / 1 Minute vor Ende | Desktop-Hinweis |
| Zeit aufgebraucht, Sperrzeit oder „sperren“ | Konto wird gesperrt (Ablaufdatum, wirkt auch gegen Auto-Login) und abgemeldet – bei „sperren“ sofort |
| „zeit +30“ oder „freigeben“ | Konto wird sofort wieder entsperrt |
| das Kind bittet um mehr Zeit (Startmenü oder `hearthguard-agent bitten 15`) | die Frage erscheint in der App mit Ja/Nein; „Ja“ gibt die Zeit für heute. Nur eine offene Frage, höchstens alle 10 Minuten |
| „aus“, „neustart“ | Hinweise 5/1 Minute vorher, dann `systemctl poweroff` bzw. `systemctl reboot` |
| Haupt-PC aus | arbeitet mit den letzten Regeln weiter (Limit, Sperrzeit, Ausschalt-Termin) |
| Zustandsdatei kaputt | sperrt vorsichtshalber, bis neue Regeln kommen |

Spiele werden über Steams Startprozess (`reaper SteamLaunch AppId=…`) erkannt.
Testen ohne Eingriffe: `hearthguard-agent run -dry-run -config … -state … -socket …` (auch ohne root).

</details>

<details>
<summary><b>Sprachen</b></summary>

Deutsch und Englisch. App, Kommandozeile und die Hinweise auf dem Ziel-PC richten sich nach der
Systemsprache. Selbst wählen: Symbol in der Kontrollleiste → „Language / Sprache“ oder `hearthguard sprache de|en|auto`.
Jeder Befehl hat auch einen englischen Namen (`hearthguard lock Mia`); beide funktionieren immer.

</details>

<details>
<summary><b>Bauen</b></summary>

```sh
desktop/build.sh          # App + Kommandozeile + Agent nach dist/ (Qt-Teil in der Distrobox, siehe Skript)
go test ./...
```

</details>

## Mitmachen und Sicherheit

Fehler und Ideen gern als Issue. Sicherheitslücken (Wege, die Sperren zu umgehen) bitte nicht öffentlich,
sondern über die private Meldefunktion von GitHub („Report a vulnerability“). Bekannte Grenzen stehen
offen in [KONZEPT.md](KONZEPT.md) – Hearthguard schützt gegen Kinder, nicht gegen Profis mit Zeit und
physischem Zugriff.

## Unterstützen

Gefällt dir Hearthguard? Über einen Kaffee freue ich mich: ☕ https://buymeacoffee.com/woitzi

## Danke

Danke an [Kleeblatt](https://github.com/mordu646/kleeblatt) – ein kleiner Server-Manager für Debian
über SSH – für die Inspiration.

## Lizenz

GPL-3.0, siehe [LICENSE](LICENSE).
