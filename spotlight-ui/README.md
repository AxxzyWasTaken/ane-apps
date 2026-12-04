# ANE Spotlight UI

A floating glass launcher and multimodal search HUD for Hyprland / Omarchy on the
Apple M4 Max, plus an inline **ANE Studio** for the Neural Engine services. It is a
front end only: search, status and actions all go to the `ane-spotlight` daemon over
`$XDG_RUNTIME_DIR/ane-spotlight.sock`.

| File | Purpose |
| --- | --- |
| `ane-spotlight-ui` | The app (Python 3, GTK4, gtk4-layer-shell, libadwaita, GdkPixbuf; no pip deps) |
| `ane-spotlight-toggle` | Instant show/hide for a key binding (a signal to the running instance, ~2 ms) |
| `style.css` | Default "frosted obsidian" glass theme |
| `ane-spotlight.css.tpl` | Omarchy theme template (colours only) |
| `dev/mock-ane-daemon.py` | Fake daemon that speaks the real IPC contract, for UI work without the ANE |

Arch packages: `python python-gobject python-cairo gtk4 gtk4-layer-shell libadwaita`
(`glycin-gtk4` is used indirectly: GdkPixbuf loads images through glycin on Arch).

## Running

```sh
ane-spotlight-ui --daemon          # resident and hidden, started once per session
ane-spotlight-toggle               # SUPER+D: show / hide (opens instantly)
ane-spotlight-toggle --studio      # show / hide straight into ANE Studio
ane-spotlight-ui --panel studio    # one-shot, opens in ANE Studio
ane-spotlight-ui --category images --query sunset
ane-spotlight-ui --quit
```

Without `--daemon` the HUD is a one-shot process: it starts showing and exits on Esc,
on launch, or on the next toggle. With `--daemon` the window is built once and kept
hidden, so a toggle only maps the surface (no Python or GTK start-up on the hot path).

Omarchy (Lua Hyprland config):

```lua
-- ~/.config/hypr/autostart.lua
o.launch_on_start("ane-spotlight-ui --daemon")

-- ~/.config/hypr/bindings.lua (o.rebind if SUPER+D is already taken)
o.bind("SUPER + D", "ANE Spotlight", "ane-spotlight-toggle")

-- ~/.config/hypr/looknfeel.lua: frosted blur behind the glass
hl.layer_rule({ match = { namespace = "^ane-spotlight$" }, blur = true, ignore_alpha = 0.3 })
```

Classic `hyprland.conf` equivalents: `exec-once = ane-spotlight-ui --daemon`,
`bind = SUPER, D, exec, ane-spotlight-toggle`, and a blur layer rule for the
`ane-spotlight` namespace in your Hyprland version's rule syntax.

## Architecture

- **One surface.** `libgtk4-layer-shell.so` is loaded with `ctypes` before `Gtk` is
  imported (required for the Wayland interposer), then the window becomes an
  `OVERLAY` layer surface (namespace `ane-spotlight`, anchored top, 120 px margin,
  exclusive keyboard). Results, Quick Look, Studio and toasts are all revealers and
  stacks inside that one window: **no GtkPopover, tooltips, context menus or other
  subsurfaces** (Hyprland 0.56.2 crashes when a subsurface client dies). GtkText's
  right-click menu and emoji chooser are blocked for the same reason. When
  layer-shell is missing (X11, non-wlroots compositor, `--no-layer-shell`) it falls
  back to an undecorated floating window (`app_id` `org.aurora.AneSpotlight`).
- **Size follows content.** The window's default height is 1 px, so the surface
  always takes the content's minimum height. A tick callback re-applies it while the
  revealers animate: 68 px pill (plus the ANE quick strip), ~520 px split view, and back.
- **Never blocks the UI.** Every socket call runs on a worker thread
  (`AneClient`, one connection per newline-delimited JSON request) and returns
  through `GLib.idle_add`. Searches are debounced by 60 ms and tagged with a
  generation number so stale answers are dropped. Thumbnails and previews are
  decoded and scaled off-thread by GdkPixbuf into `Gdk.MemoryTexture`s (LRU cache).
- **Graceful daemon loss.** If the socket is missing, refusing, or the daemon replies
  `ok:false` (warming up), the HUD falls back to local `.desktop` app search
  (`LOCAL` badge and a yellow banner) and the status poll keeps retrying. Open and
  reveal go to the daemon (`op: action`) and fall back to Gio
  (`DesktopAppInfo.launch`, `launch_default_for_uri`, `FileManager1.ShowItems`) only
  when the daemon did not take the request, never after a timeout.
- **Single instance.** `Gtk.Application` (`org.aurora.AneSpotlight`) forwards a second
  invocation's command line over D-Bus. The pidfile
  `$XDG_RUNTIME_DIR/ane-spotlight-ui.pid` plus `SIGUSR1` (toggle) / `SIGUSR2`
  (studio) give the shell toggle its fast path; the actions `app.toggle`, `app.show`,
  `app.hide`, `app.studio` and `app.quit` are also exported on D-Bus.
- **Image tools.** The Studio dropzone accepts `Gdk.FileList`, `Gio.File` or URI text.
  "Choose Image…" uses `Gtk.FileDialog` (portal); the HUD steps aside while the
  dialog is open, since an exclusive-keyboard overlay would sit on top of it.

## Theming

The stylesheet is assembled, in order, from:

1. `style.css` (next to the script, or `/usr/share/ane-spotlight/style.css`),
2. Omarchy `colors.toml` / `spotifast.json` in `~/.local/state/omarchy/current/theme/`
   (or the older `~/.config/omarchy/current/theme/`), mapped to the `@ane_*` colours,
   with light-mode adjustments when the theme says `mode = "light"`,
3. the rendered template `ane-spotlight.css` from that same directory,
4. `~/.config/ane-spotlight/theme.css` (your own overrides).

To follow Omarchy theme switches, copy the template once:

```sh
cp ane-spotlight.css.tpl ~/.config/omarchy/themed/
```

The theme files are re-checked each time the HUD opens, so a theme switch shows up on
the next toggle without a restart. Only hex colours from theme files are accepted.

## Keyboard

| Key | Action |
| --- | --- |
| type | search (60 ms debounce); typing in Studio returns to search |
| `Up` / `Down`, `Ctrl+P` / `Ctrl+N`, `PgUp` / `PgDn` | move the selection |
| `Enter` | open / launch the selected result (first result if none) |
| `Ctrl+Enter` | reveal in the file manager |
| `Ctrl+C` | copy the selected result's path (normal copy when text is selected) |
| `Tab` / `Shift+Tab` | next / previous category (All, Apps, Images, Videos, Docs, Files) |
| `Alt+1` … `Alt+6` | jump to a category |
| `Ctrl+,` | toggle ANE Studio |
| `Esc` | leave Studio → clear the query → leave browsing → close |

Double-click a result to open it; the quick strip's chips and the Studio's count tiles
open that category.

## Daemon contract

`{"op":"search","query":…,"category":"all|apps|images|videos|docs|files","limit":24}`,
`{"op":"status"}` and
`{"op":"action","action":"toggle_voice_isolate|reindex|whisper_toggle|upscale|bg_blur|open|reveal","path":…,"exec":…}`,
one JSON object per line each way. Optional extras the UI understands: `ane_ms` /
`elapsed_ms` on action replies (shown as "Done in X ms"; otherwise the round trip is
shown) and `text` on a `whisper_toggle` reply (inserted into the search field).

## Development

```sh
dev/mock-ane-daemon.py ~/Pictures ~/Documents &   # --warmup 5 to test the fallback
./ane-spotlight-ui --query ane
```

Checked headless under sway (wlroots layer-shell) with the mock daemon: compact pill,
search split view, image / doc / app Quick Look, 2× upscale with toast, Studio with
the image tools, whisper state, re-index progress, offline fallback, Esc chain,
Omarchy dark and light themes, and the no-layer-shell fallback.
