# ANE Spotlight UI

A floating Liquid Glass launcher and multimodal search HUD for Hyprland / Omarchy on
the Apple M4 Max, built to replace the Omarchy `SUPER + SPACE` menu: apps, Omarchy
actions, files, a calculator / unit converter and web shortcuts in one box, plus an
inline **ANE Studio** for the Neural Engine services. It is a front end only: search,
status and actions all go to the `ane-spotlight` daemon over
`$XDG_RUNTIME_DIR/ane-spotlight.sock`.

| File | Purpose |
| --- | --- |
| `ane-spotlight-ui` | The app (Python 3, GTK4, libadwaita, GdkPixbuf, optional gtk4-layer-shell; no pip deps) |
| `ane-spotlight-toggle` | Instant show/hide for a key binding (a signal to the running instance, ~2 ms) |
| `style.css` | Default "frosted obsidian" Liquid Glass theme |
| `ane-spotlight.css.tpl` | Omarchy theme template (colours only) |
| `dev/mock-ane-daemon.py` | Fake daemon that speaks the real IPC contract, for UI work without the ANE |

Arch packages: `python python-gobject python-cairo gtk4 libadwaita` (`gtk4-layer-shell` only for `--layer-shell`)
(`glycin-gtk4` is used indirectly: GdkPixbuf loads images through glycin on Arch).

## Running

```sh
ane-spotlight-ui --daemon          # resident and hidden, started once per session
ane-spotlight-toggle               # SUPER+SPACE: show / hide (opens instantly)
ane-spotlight-toggle --studio      # show / hide straight into ANE Studio
ane-spotlight-ui --panel studio    # one-shot, opens in ANE Studio
ane-spotlight-ui --category images --query sunset
ane-spotlight-ui --category commands  # open on the Omarchy actions
ane-spotlight-ui --layer-shell     # old pinned overlay (not draggable)
ane-spotlight-ui --no-autohide     # floating: stay up when another window is focused
ane-spotlight-ui --quit
```

Without `--daemon` the HUD is a one-shot process: it starts showing and exits on Esc,
on launch, or on the next toggle. With `--daemon` the window is built once and kept
hidden, so a toggle only maps the surface (no Python or GTK start-up on the hot path).

### Omarchy: replace `SUPER + SPACE`

Install the two scripts on `PATH` (e.g. `/usr/local/bin/ane-spotlight-ui` and
`/usr/local/bin/ane-spotlight-toggle`, with `style.css` in
`/usr/local/share/ane-spotlight/`), then in the Lua Hyprland config:

```lua
-- ~/.config/hypr/autostart.lua
o.launch_on_start("ane-spotlight-ui --daemon")

-- ~/.config/hypr/windows.lua (or hyprland.lua): the draggable floating glass window.
-- rounding = 24 matches the glass corner radius in style.css, so the blur stops
-- exactly at the glass edge; the move puts the glass top at 16 % of the screen
-- (it grows downwards as results open). `center = true` works too, but then the
-- open results reach far down the screen.
o.window("^org\\.aurora\\.AneSpotlight$", {
  float = true,
  pin = true,
  border_size = 0,
  rounding = 24,
  move = { "(monitor_w*0.5-window_w*0.5)", "(monitor_h*0.16)" },
})

-- ~/.config/hypr/bindings.lua: take over SUPER + SPACE from the Omarchy menu.
-- The classic menu stays one search away ("Omarchy Classic Menu" in Actions)
-- and on SUPER + ALT + SPACE / SUPER + ESCAPE as before.
hl.unbind("SUPER + SPACE")
o.bind("SUPER + SPACE", "ANE Spotlight", "/usr/local/bin/ane-spotlight-toggle")
```

### Liquid Glass blur

The glass is tinted only ~62 % (70 % on light themes) so that the compositor's
backdrop blur does the frosting. Omarchy ships with blur off; turn on a strong,
vibrant blur in `~/.config/hypr/looknfeel.lua`:

```lua
hl.config({
  decoration = {
    blur = {
      enabled = true,
      size = 10,           -- Omarchy's Glassy toggle uses 4; 8-12 gives the macOS 26 frost
      passes = 3,
      new_optimizations = true,
      xray = false,        -- blur the real windows behind it, not only the wallpaper
      vibrancy = 0.35,
      vibrancy_darkness = 0.35,
      contrast = 1.0,
      brightness = 0.9,
      noise = 0.015,
      popups = true,
    },
  },
})
```

Blur strength is global in Hyprland (there is no per-window blur size); every
translucent window gets the same frost. If you want blur only behind Spotlight,
keep it enabled and give other windows `opacity = "1.0 1.0"` or `no_blur = true`
rules. With `--layer-shell` the HUD is a layer surface instead; blur it with
`hl.layer_rule({ match = { namespace = "^ane-spotlight$" }, blur = true, ignore_alpha = 0.3 })`.

Classic `hyprland.conf` equivalents: `exec-once = ane-spotlight-ui --daemon`,
`unbind = SUPER, SPACE`, `bind = SUPER, SPACE, exec, ane-spotlight-toggle`, and
`windowrule = float on, pin on, border_size 0, rounding 24, match:class ^org\.aurora\.AneSpotlight$`
in your Hyprland version's rule syntax.

## Architecture

- **One surface.** By default the HUD is an undecorated floating `xdg_toplevel`
  (`app_id` `org.aurora.AneSpotlight`) that is exactly the 780 px glass, so the
  compositor's blur, rounding and shadow line up with it. Results, Quick Look, Studio
  and toasts are all revealers and stacks inside that one window: **no GtkPopover,
  tooltips, context menus or other subsurfaces** (Hyprland 0.56.2 crashes when a
  subsurface client dies). GtkText's right-click menu and emoji chooser are blocked
  for the same reason. `--layer-shell` (or `ANE_SPOTLIGHT_LAYER_SHELL=1`) loads
  `libgtk4-layer-shell.so` before `Gtk` and makes it the old pinned `OVERLAY` layer
  surface instead (namespace `ane-spotlight`, anchored top, exclusive keyboard).
- **Drag it anywhere.** Grab the handle pill at the top of the glass, or any empty
  part of the search row, the landing strip, the category bar, the Studio header or
  a toast. A `Gtk.GestureDrag` waits for the pointer to pass the drag threshold and
  then calls `Gdk.Toplevel.begin_move`, so the compositor moves the surface itself
  (native refresh rate, no client round trips); `SUPER + drag` works too. Presses on
  the text field, buttons, switches and result rows keep their own meaning.
  Double-clicking the handle or `Ctrl+0` puts it back at the default spot (Hyprland
  `hl.dsp.window.move`, falling back to `moveactive` / `centerwindow`; ignored on
  other compositors and in layer-shell mode, where nothing can move).
- **Focus.** In floating mode the HUD hides itself when another window takes focus,
  except while the file dialog is open, during a move, while a file is dragged over
  the Studio dropzone, or in Studio (dropping an image means clicking a file manager
  first). `--no-autohide` turns that off. The toggle hides a focused HUD and brings a
  visible but unfocused one back to the front.
- **Size follows content.** The window's default height is 1 px, so the surface
  always takes the content's minimum height. A tick callback re-applies it while the
  revealers animate: 68 px pill plus the landing strip (~140 px), ~514 px split view,
  and back. The top edge stays put, so the glass grows downwards like Spotlight.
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
  `app.hide`, `app.studio` and `app.quit` are also exported on D-Bus. Signals use
  `GLibUnix.signal_add` and apps `GioUnix.DesktopAppInfo` where available (PyGObject
  3.52+), falling back to `GLib.unix_signal_add` / `Gio.DesktopAppInfo`.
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
A theme's `muted` colour is pulled 40 % toward its foreground so secondary text stays
legible on the translucent glass. `@ane_rim` (white by default) is the specular light
on the glass edge, pills and selection; redefine it in `theme.css` to tint it.

## Keyboard

| Key | Action |
| --- | --- |
| type | search (60 ms debounce); typing in Studio returns to search |
| `Up` / `Down`, `Ctrl+P` / `Ctrl+N`, `PgUp` / `PgDn` | move the selection |
| `Enter` | open / launch / run the selected result (first result if none); on a calculator result: copy it and stay open |
| `Ctrl+Enter` | reveal in the file manager (files only) |
| `Ctrl+C` | copy the selected path / URL / calculator result (normal copy when text is selected) |
| `Tab` / `Shift+Tab` | next / previous category (All, Apps, Actions, Images, Videos, Docs, Files) |
| `Alt+1` … `Alt+7` | jump to a category |
| `Ctrl+,` | toggle ANE Studio |
| `Ctrl+0` | move the window back to its default spot (Hyprland) |
| `Esc` | leave Studio → clear the query → leave browsing → close |

Double-click a result to open it. On the empty-query landing, the Quick Actions
(Themes, Wallpaper, Lock, Keybindings, Dictate, ANE Studio) run straight away, and the
category chips with their index counts open that category.

## Daemon contract

`{"op":"search","query":…,"category":"all|apps|commands|images|videos|docs|files","limit":24}`,
`{"op":"status"}` and
`{"op":"action","action":"toggle_voice_isolate|reindex|whisper_toggle|upscale|bg_blur|open|reveal|copy_text",…}`,
one JSON object per line each way.

Result fields the UI reads: `id`, `title`, `subtitle`, `path`, `category`, `mime`,
`score`, `match_reason`, `snippet`, `thumb`, `icon`, `exec`, `size_bytes`, `mtime`,
plus for the newer categories:

| Category | Shown as | Extra fields | Enter |
| --- | --- | --- | --- |
| `commands` | Actions tab; icon, breadcrumb (`subtitle`), key caps | `exec`, `shortcut` (or `hotkey` / `keys`, e.g. `"Super + Ctrl + T"`), `icon` | `action: open` |
| `calc` | Calculator hero card | `title` = formatted result, `expression` (else `subtitle`) = pretty input, `copy_text` = raw value | `action: copy_text` |
| `web` | URL card, "Open in Browser" | `url` (else a `path` / `exec` containing `://`) | `action: open` |

`open` / `reveal` send `id`, `path`, `exec`, `category` and, for web results, `url`, so
the daemon can update frecency. `copy_text` sends `text` (the result's `copy_text`, else
`snippet`, else `title`); if the daemon does not take it, the UI copies through the GDK
clipboard. `status.index` may include a `commands` count. Optional extras: `ane_ms`
(preferred) or `query_ms` on search replies for the badge, `ane_ms` / `elapsed_ms` on
action replies ("Done in X ms"), and `text` on a `whisper_toggle` reply (inserted into
the search field). When the daemon is down, plain arithmetic and URLs are still
answered locally, next to the local app search.

## Development

```sh
dev/mock-ane-daemon.py ~/Pictures ~/Documents &   # --warmup 5 to test the fallback
./ane-spotlight-ui --query ane
```

Checked headless under sway (wlroots, pixman) with the mock daemon and a
wlr-virtual-pointer client: the floating window renders at exactly 780 px; dragging
the handle and the empty strip background moves it, while pressing in the text field
or on a pill does not; double-clicking the handle without Hyprland is a no-op;
`ane-spotlight-toggle` shows, hides and opens Studio on a `--daemon` instance;
landing with Quick Actions and counts, calculator hero card with "Copy Result" and the
"Copied 8,760" toast, unit conversion, Actions tab with key caps, web result, image
Quick Look, Studio, Omarchy dark (with the rendered template) and light themes, and
`--layer-shell`; stderr empty (no GTK warnings, no PyGI deprecation warnings with
PyGObject 3.50).
