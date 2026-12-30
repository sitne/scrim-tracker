# scrim-tracker

**English** | [日本語](README.ja.md)

> [!IMPORTANT]
> **Unofficial Tool Disclaimer**
> This project is not affiliated with, endorsed by, or approved by Riot Games. VALORANT and Riot Games are trademarks or registered trademarks of Riot Games, Inc.
>
> `scrim-tracker` performs **post-match, read-only data retrieval only**. It does not read or modify game memory, automate client actions (such as agent instalocking), display live in-game advantages/opponent sniping, or identify players hidden by the game. However, because it uses unofficial local/client APIs, **use it at your own risk**. If you compete in official or sanctioned tournaments, please follow tournament rules and exit the agent from the system tray on match days.

A lightweight, **zero-dependency Go single-binary** Windows tray agent that automatically captures VALORANT custom game (scrim) match details from the local client API, saves them locally, and uploads them (gzip-compressed) to your team analytics server.

Designed for players: no runtime installation, no console window — just double-click a single ~8 MB `scrim-tracker.exe`.

---

## Quick Start for Players (3 Steps)

### 1. Download & Run
Download **`scrim-tracker.exe`** from [Releases](https://github.com/sitne/scrim-tracker/releases), place it in any folder (e.g. `Documents\scrim-tracker`), and double-click it.

- No runtime installation or complex setup required.
- Runs quietly in the Windows system tray (no black console window).
- Safe to start before launching VALORANT — it waits automatically and reconnects if the Riot Client restarts.

### 2. Paste Your Setup Code (First Launch Only)
On first launch, a local dashboard (`127.0.0.1` loopback only) opens automatically in your browser.

1. Copy the one-line setup code (`vsa1_...`) issued by your team server's web dashboard.
2. Paste it into the setup box and click **Connect & Start** (*連携して開始*).

> Works in **local-only mode** even without connecting a server. When you add a setup code later, pending local custom matches can be uploaded automatically.

### 3. Play as Usual
- After a custom match (scrim) finishes, `scrim-tracker` automatically fetches the match detail JSON, writes an atomic local backup, and uploads it (gzip-compressed) to your team server.
- **Custom matches only by default** — private ranked/unrated/deathmatch games are not uploaded.
- If your team server is offline or restarting, matches remain safely in a persistent local queue and retry automatically with exponential backoff.
- Multiple teammates can run the agent at the same time; duplicate submissions are deduplicated on the server by `matchId`.

### Helpful Controls (Tray Icon & Local Dashboard)
- **Left-click / double-click the tray icon**: Open the local dashboard (double-clicking `scrim-tracker.exe` again also focuses/opens the dashboard without spawning a duplicate process).
- **Sync Recent Custom Matches**: Recover recent custom games from match history if you forgot to launch the agent beforehand.
- **Start with Windows**: Toggle autostart (`HKCU\...\Run`) in one click from the tray menu or dashboard.
- **Open Matches Folder**: Opens `%LOCALAPPDATA%\scrim-tracker\matches\`.

---

## Limitations & Notes

- **Coach / Observer Slots**: Due to Riot client API restrictions, match details return `403` when running from a coach/observer slot. Run the agent from a player slot.
- **"Hide Match History" Custom Setting**: If Riot does not retain match history for a hidden custom game, match details may keep returning `400` and fail after ~4 minutes of retries (recorded in the dashboard with the reason).

---

## For Developers

### Requirements
- Go 1.24+ (**zero third-party dependencies**, **no CGO required** — builds cleanly with the Go standard library alone).

### Test & Build

```powershell
# Vet and test all packages
go vet ./...
go test -count=1 ./...

# Build release binaries (Windows tray exe + console exe + zip + SHA256SUMS.txt)
.\scripts\build.ps1 -Version 0.1.0 -Zip
```

Artifacts in `dist/`:
- `scrim-tracker.exe` — Player distribution binary (`-H=windowsgui`, no console window, system tray)
- `scrim-tracker-console.exe` — Console/debug binary with stdout logging
- `scrim-tracker-v<version>-windows-amd64.zip` — Zipped distribution package (with `-Zip`)
- `SHA256SUMS.txt` — UTF-8 (no BOM) SHA-256 checksums

### CLI Flags

| Flag | Description |
|---|---|
| `--console` | Run in console mode without the system tray (logs to stdout and file) |
| `--open-ui` | Open the local web dashboard in the default browser on startup |
| `--autostart` | Indicates launch via Windows autostart (stays quiet in the tray without opening a browser) |
| `--port <int>` | Local dashboard port (default `0` = ephemeral port, bound strictly to `127.0.0.1`) |
| `--data-dir <path>` | Override config/data directory (default `%LOCALAPPDATA%\scrim-tracker`) |
| `--version` | Print version and exit |

### Server Integration API

See [docs/VM_API_SPEC.md](docs/VM_API_SPEC.md) for the HTTP endpoints (`GET /api/client-matches/ping`, `POST /api/client-matches`), Bearer authentication, and `vsa1_...` setup code specification.

### Project Structure

```text
cmd/scrim-tracker/      Entrypoint, App facade, and end-to-end integration tests
internal/config/        Config persistence and setup code (vsa1_...) codec
internal/riot/          lockfile, ShooterGame.log, Presence, PD/GLZ API client, match summary
internal/monitor/       Auto-wait/reconnect state machine, retry fetcher, and history sync
internal/store/         Atomic local JSON storage, match ledger, and persistent upload queue
internal/uploader/      gzip POST uploader, ping check, and exponential backoff worker
internal/webui/         127.0.0.1-only local server (Host/CSRF protection, token masking, embedded UI)
internal/platform/      Pure-Go Win32 tray, HKCU autostart, single-instance mutex, OS utilities
docs/VM_API_SPEC.md     Server integration API specification
scripts/build.ps1       Release build and checksum script
```

---

## License

[MIT License](LICENSE)
