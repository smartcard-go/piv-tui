# piv-tui

Interactive [Bubble Tea](https://github.com/charmbracelet/bubbletea) dashboard for PIV smartcards (NIST SP 800-73-5).

- Watches PC/SC readers live via `pcsc.Watch`.
- Detects PIV cards, shows remaining PIN retries, and prompts for your PIN (press `Esc` to inspect public objects only).
- Renders a **physical PIV card mockup** with printed information (name, affiliation, serial, org, expiry, UUID) and the **facial portrait** (JPEG & JPEG 2000 via `smartcard-go/jpeg2000`).
- Automatically uses **Kitty graphics** (Kitty, Ghostty, WezTerm), **iTerm2** (OSC 1337), **Sixel** (foot, Konsole, mlterm), or **truecolor Unicode half-blocks** everywhere else (press `i` to cycle modes live).
- Displays `CHUID`, `CCC`, `KeyHistory`, `Discovery`, PIN/PUK status, biometric presence, and all populated certificate slots (`9A`–`9E`, retired `82`–`95`).
- Wipes sensitive data and resets to the waiting screen the instant the card is removed.

## Usage

```sh
piv-tui
piv-tui --image-mode kitty
piv-tui --demo   # preview with an in-memory card (PIN: 123456)
```

## License

MIT — see [LICENSE](LICENSE).
