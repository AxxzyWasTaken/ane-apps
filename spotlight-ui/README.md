# ANE Spotlight UI

A floating, macOS 26 (Tahoe) style Liquid Glass launcher and multimodal search HUD for
Hyprland / Omarchy on the Apple M4 Max, built to replace the Omarchy `SUPER + SPACE`
menu: apps, Omarchy actions, files, a calculator / unit converter and web shortcuts in
one box, a grouped **Apps** grid, and an inline **ANE Studio** for the Neural Engine
services. It is a front end only: search, status and actions all go to the
`ane-spotlight` daemon over `$XDG_RUNTIME_DIR/ane-spotlight.sock`.

| File | Purpose |
| --- | --- |
| `ane-spotlight-ui` | The app (Python 3, GTK4, libadwaita, GdkPixbuf, optional gtk4-layer-shell; no pip deps) |
| `ane-spotlight-toggle` | Instant show/hide for a key binding (a signal to the running instance, ~2 ms) |
| `style.css` | Default Liquid Glass theme |
| `ane-spotlight.css.tpl` | Omarchy theme template (colours only) |
| `dev/mock-ane-daemon.py` | Fake daemon that speaks the real IPC contract, for UI work without the ANE |

Arch packages: `python python-gobject python-cairo gtk4 libadwaita` (`gtk4-layer-shell` only for `--layer-shell`)
(`glycin-gtk4` is used indirectly: GdkPixbuf loads images through glycin on Arch).

## The three states

One glass surface, always 580 px wide, that only ever grows downwards from the capsule:

1. **Idle capsule.** An empty query shows only a plump 580 x 64 px pill (`border-radius: 32px`,
   so the ends are exact semicircles): a drawn magnifier, a blank field, and two quiet
   round buttons at the right end, **Apps** (`Ctrl+1`) and **ANE Studio** (`Ctrl+,`).
   No strip, cards or footer.
2. **Results card.** Typing grows the same surface into a single-column card: an inset
   hairline, one line of small capsule filters (All, Apps, Actions, Images, Docs, Files,
   Videos) with a whisper-quiet `ANE · 3 ms` badge, then the results: 34 px icon, title
   over a muted subtitle, a quiet hint on the right (shortcut badge, date, "Open"), and a
   full-width frosted pill on the selected row. The card hugs its rows (up to ~412 px of
   list, then it scrolls). Calculator / converter answers are a compact hero row at the
   top (big answer, expression, `⏎ to copy`; Enter copies and a toast confirms).
   **Quick Look is on demand**: `→` (caret at the end), `Ctrl+Space` or the selected
   row's eye button slides a preview pane in beside the list; `←`, `Esc` or a new query
   folds it away. Selected images also get inline **2× ANE** / **Blur BG** pills.
3. **Apps grid.** `Ctrl+1`, the capsule's Apps button, or the Apps filter with an empty
   query: an "Apps" field over a 5-column grid (up to ~530 px of glass, then it scrolls)
   with **Suggestions** first (the daemon's frecency, else local launch history, else a
   browser / files / terminal / editor default set) and then sections grouped from the
   `.desktop` `Categories=` key: Internet & Chat, Productivity, Development, Games,
   Creativity & Media, Utilities, System, Other (empty ones are skipped). Each section
   shows one row with a quiet **Show All** (Suggestions: **Show More**) that slides the
   rest open (**Show Less** folds it). Typing filters the grid live; arrows move a
   frosted tile highlight, Enter launches, the list button (or Tab) shows the same apps
   as a results list, Esc clears the filter and then returns to the capsule.

**ANE Studio** (`Ctrl+,`, the capsule's gear, `--panel studio`) keeps Clipstral index
status and counts, voice isolation, dictation, the webcam denoiser and the quick image
tools (drop or choose an image, 2× upscale / background blur, before and after), restyled
as frosted cards on the same glass.

## Running

```sh
ane-spotlight-ui --daemon          # resident and hidden, started once per session
ane-spotlight-toggle               # SUPER+SPACE: show / hide (opens instantly)
ane-spotlight-toggle --studio      # show / hide straight into ANE Studio
ane-spotlight-ui --panel apps      # one-shot, opens on the Apps grid (--toggle --panel apps for a binding)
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
`--compact` is still accepted (the idle view is always the bare capsule now).

### Omarchy: replace `SUPER + SPACE`

Install the two scripts on `PATH` (e.g. `/usr/local/bin/ane-spotlight-ui` and
`/usr/local/bin/ane-spotlight-toggle`, with `style.css` in
`/usr/local/share/ane-spotlight/`), then in the Lua Hyprland config:

```lua
-- ~/.config/hypr/autostart.lua
o.launch_on_start("ane-spotlight-ui --daemon")

-- ~/.config/hypr/windows.lua (or looknfeel.lua): the draggable floating glass window.
-- rounding = 32 matches the glass corner radius in style.css: exact semicircle ends on
-- the 64 px capsule, and the same corners on the expanded card, so the blur stops
-- exactly at the glass edge. Omit a static `move = ...` rule so Spotlight can remember
-- where you dragged it across close/reopen (Ctrl+0 or double-clicking the empty
-- capsule resets it back to top-center).
o.window("^org\\.aurora\\.AneSpotlight$", {
  float = true,
  pin = true,
  border_size = 0,
  rounding = 32,
})

-- ~/.config/hypr/bindings.lua: take over SUPER + SPACE from the Omarchy menu.
-- The classic menu stays one search away ("Omarchy Classic Menu" in Actions)
-- and on SUPER + ALT + SPACE / SUPER + ESCAPE as before.
hl.unbind("SUPER + SPACE")
o.bind("SUPER + SPACE", "ANE Spotlight", "/usr/local/bin/ane-spotlight-toggle")
```

### Liquid Glass blur

The glass is tinted ~60 % (~70 % on light themes), with a top-left caustic, a crisp
specular top bevel, a faint bottom rim bounce and a clean inner edge, so the compositor's backdrop blur
does the frosting and its vibrancy carries the wallpaper's colour through, as in macOS
26. Omarchy ships with blur off; turn on a strong, vibrant blur in
`~/.config/hypr/looknfeel.lua`:

```lua
hl.config({
  decoration = {
    rounding_power = 2.0,  -- circular corners, like the CSS border-radius (4.0 would be a squircle)
    blur = {
      enabled = true,
      size = 24,
      passes = 6,          -- strong macOS 26 frost; text stays sharp, the glass is above it
      new_optimizations = true,
      xray = false,        -- blur the real windows behind it, not only the wallpaper
      vibrancy = 0.70,
      vibrancy_darkness = 0.25,
      contrast = 1.05,
      brightness = 0.95,
      noise = 0.012,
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
`unbind = SUPER, SPACE`, `bind = SUPER, SPACE, exec, ane-spotlight-toggle`,
`decoration { blur { size = 24; passes = 6; vibrancy = 0.70 } }`, and
`windowrule = float on, pin on, border_size 0, rounding 32, match:class ^org\.aurora\.AneSpotlight$`
in your Hyprland version's rule syntax.

## Architecture

- **One surface.** By default the HUD is an undecorated floating `xdg_toplevel`
  (`app_id` `org.aurora.AneSpotlight`) that is exactly the 580 px glass, so the
  compositor's blur, rounding and shadow line up with it. The width never changes between
  the capsule, the results, Apps and Studio, so the window only grows and shrinks
  downwards and the saved drag position stays exact. Results, Quick Look, the Apps grid,
  Studio and toasts are revealers and stacks inside that one window (a revealer opens the
  body from the capsule, a stack cross-fades between panels while a clip around it glides
  to the new height, so every panel is always laid out at its full size): **no
  GtkPopover, tooltips, context menus or other subsurfaces** (Hyprland 0.56.2 crashes when
  a subsurface client dies). GtkText's right-click menu and emoji chooser are blocked for
  the same reason. `--layer-shell` (or `ANE_SPOTLIGHT_LAYER_SHELL=1`) loads
  `libgtk4-layer-shell.so` before `Gtk` and makes it the old pinned `OVERLAY` layer
  surface instead (namespace `ane-spotlight`, anchored top, exclusive keyboard).
- **Drag it anywhere.** There is no visible grab handle: the whole capsule is one. Press
  and drag on its chrome (the magnifier, the padding) or on the **empty** search field,
  or on any empty part of the filter line, the results background, the Apps section
  headers, the Studio header or a toast. A `Gtk.GestureDrag` waits for the pointer to pass
  the drag threshold and then calls `Gdk.Toplevel.begin_move`, so the compositor moves
  the surface itself (native refresh rate, no client round trips); `SUPER + drag` works
  too. On the capsule the gestures run in the capture phase, so an empty field moves the
  window instead of GtkText taking the press; once there is text, a press-drag on it
  selects text as usual. Buttons, switches, rows and tiles keep their own meaning.
  Double-clicking the empty capsule or `Ctrl+0` clears the saved position and puts it back
  at the default spot (Hyprland `hl.dsp.window.move`, falling back to `movewindowpixel` /
  `centerwindow`; ignored on other compositors and in layer-shell mode).
- **Position memory.** On hide the floating position is read from `hyprctl clients -j`
  and kept in `$XDG_STATE_HOME/ane-spotlight/pos.json` (atomic write); on show it is
  restored (clamped to the monitor), else the glass is centred at 16 % of the monitor
  height. `HYPRLAND_INSTANCE_SIGNATURE` is found in `$XDG_RUNTIME_DIR/hypr` when the
  daemon was started without it.
- **Focus.** In floating mode the HUD hides itself when another window takes focus,
  except while the file dialog is open, during a move, while a file is dragged over
  the Studio dropzone, or in Studio (dropping an image means clicking a file manager
  first). `--no-autohide` turns that off. The toggle hides a focused HUD and brings a
  visible but unfocused one back to the front. Focus checks go through the window's focus
  widget (`get_focus().is_ancestor(entry)`), never `has_focus()` on the field, and
  re-focusing puts the caret at the end, so typed characters never replace each other.
- **Size follows content.** The window's default height is 1 px, so the surface always
  takes the content's minimum height; the results and Apps scrollers get their content
  height (capped) as `min-content-height`. A frame-clock tick re-applies both while the
  revealers animate and while the panel morph (200 ms, ease-out cubic) glides the card
  between panels: 64 px capsule, ~190-500 px results, ~530 px Apps, ~515 px Studio, and
  back. The tick only runs on a mapped window, only resets the default size when the
  surface is actually off, and is removed before every hide (`prepare_hide()`), so nothing
  resizes a surface that is unmapping. GTK stays free of `Trying to measure ...`
  warnings: no page is ever allocated below its minimum, and the Quick Look pages can
  never ask for more than the pane's width.
- **Never blocks the UI.** Every socket call runs on a worker thread
  (`AneClient`, one connection per newline-delimited JSON request) and returns
  through `GLib.idle_add`. Searches are debounced by 25 ms and tagged with a
  generation number so stale answers are dropped; Enter during the debounce fires the
  search at once and opens the top match when it lands. An answer identical to the one
  on screen keeps its rows untouched, and rows are reused by content while a query is
  refined. Thumbnails and previews are decoded and scaled off-thread by GdkPixbuf into
  `Gdk.MemoryTexture`s (LRU bounded at 48 MB). While the resident HUD is hidden it drops
  large previews, collects the last session's rows and returns freed heap to the kernel
  (`malloc_trim`).
- **Graceful daemon loss.** If the socket is missing, refusing, or the daemon replies
  `ok:false` (warming up), the HUD falls back to local `.desktop` app search plus the
  Omarchy quick actions under their canonical IDs (`cmd:appearance.theme`,
  `cmd:appearance.background`, `cmd:system.lock`, `cmd:learn.keybindings`), with a
  `LOCAL` badge and a yellow banner, and the status poll keeps retrying. Open and reveal
  go to the daemon (`op: action`) and fall back to local launching only when the daemon
  did not take the request, never after a timeout. Local launches run in their own
  transient scope (`systemd-run --user --scope --quiet --collect --slice=app.slice --`
  with `gio launch` / `gio open`, as the daemon does), so they never live in
  `ane-spotlight-ui.service`'s cgroup; without a user systemd they use Gio in-process
  (`DesktopAppInfo.launch`, `launch_default_for_uri`, `FileManager1.ShowItems`).
- **Apps index.** `Gio.AppInfo.get_all()` (re-read at most once a minute) feeds the
  grid and the offline search; `DesktopAppInfo` getters such as `get_categories()` go
  through a helper that works on every PyGObject (with `GioUnix` loaded, 3.50 only
  accepts the unbound `DesktopAppInfo.get_categories(info)` form). App launches from the
  grid or the results are also counted in `$XDG_STATE_HOME/ane-spotlight/apps.json` for
  Suggestions while the daemon is down.
- **Icons.** Flatpak export dirs are added to the icon search path, and when the
  configured GTK icon theme does not exist (e.g. `Yaru-grey`) the HUD switches to the
  first installed of Papirus-Dark, Papirus, Yaru-dark, Adwaita, Yaru, breeze. Every
  result, preview and grid icon is checked with `has_icon()` / `has_gicon()` first and
  falls back to a generic one, so no `image-missing` placeholder ever shows.
- **Single instance.** `Gtk.Application` (`org.aurora.AneSpotlight`) forwards a second
  invocation's command line over D-Bus. The pidfile
  `$XDG_RUNTIME_DIR/ane-spotlight-ui.pid` plus `SIGUSR1` (toggle) / `SIGUSR2`
  (studio) give the shell toggle its fast path; the actions `app.toggle`, `app.show`,
  `app.hide`, `app.apps`, `app.studio` and `app.quit` are also exported on D-Bus. Signals
  use `GLibUnix.signal_add` and apps `GioUnix.DesktopAppInfo` where available (PyGObject
  3.52+), falling back to `GLib.unix_signal_add` / `Gio.DesktopAppInfo`.
- **Image tools.** The Studio dropzone accepts `Gdk.FileList`, `Gio.File` or URI text.
  "Choose Image…" uses `Gtk.FileDialog` (portal); the HUD steps aside while the
  dialog is open, since an exclusive-keyboard overlay would sit on top of it.

## Theming

The stylesheet is assembled, in order, from:

1. `style.css` (next to the script, or `/usr/share/ane-spotlight/style.css`),
2. Omarchy `colors.toml` / `spotifast.json` in `~/.local/state/omarchy/current/theme/`
   (or the older `~/.config/omarchy/current/theme/`), mapped to the `@ane_*` colours,
   with light-mode adjustments when the theme says `mode = "light"` (a slightly denser
   ~46 % tint, a white text lift instead of the dark text shadow, grey selection pills),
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
on the glass edge, pills and selection, and `@ane_text_shadow` the soft lift under text;
redefine either in `theme.css` to tint them. The glass prefers SF Pro / Inter and falls
back to the system sans.

## Keyboard

| Key | Action |
| --- | --- |
| type | search (60 ms debounce); in Apps: filter the grid; typing in Studio returns to search |
| `Up` / `Down`, `Ctrl+P` / `Ctrl+N`, `PgUp` / `PgDn` | move the selection (Apps: by row) |
| `Left` / `Right` (Apps) | previous / next tile (with a filter typed: after entering the grid with `Down`) |
| `Enter` | open / launch / run the selected result (first one if none); calculator: copy and stay open; Apps: launch the tile (no match: search everything) |
| `Ctrl+Enter` | reveal in the file manager (files only) |
| `Right` (caret at the end), `Ctrl+Space` | Quick Look on the selected result |
| `Left` | close Quick Look |
| `Ctrl+C` | copy the selected path / URL / calculator result (normal copy when text is selected) |
| `Tab` / `Shift+Tab` | next / previous category; in Apps: the apps as a list |
| `Alt+1` … `Alt+7` | All, Apps (the grid when the query is empty), Actions, Images, Docs, Files, Videos |
| `Ctrl+1` | Apps grid on / off |
| `Ctrl+,` | ANE Studio on / off |
| `Ctrl+0` | move the window back to its default spot (Hyprland) |
| `Esc` | close Quick Look → leave Studio / clear the Apps filter → leave Apps → clear the query → leave browsing → close |

Double-click a result or click a tile to open it.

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
dev/mock-ane-daemon.py ~/Pictures ~/Documents &   # --warmup 5 to test the fallback,
./ane-spotlight-ui --query ane                     # --frecent firefox.desktop,code.desktop for Suggestions
```

Checked headless under sway 1.10 (wlroots headless backend, pixman) with the mock
daemon, Papirus icons, 45 fixture `.desktop` apps and pre-blurred wallpapers standing in
for Hyprland's blur, driven by `wtype` and a wlr-virtual-pointer client: idle capsule
(660 x 56) dark and light; typing "yapfast" char by char (all characters land, caret at
the end); results with dates and shortcut badges; inline 2× ANE / Blur BG pills; Quick
Look on `→` for docs and images; "theme" (Actions + files); "24 * 365" hero row, Enter,
"Copied 8,760" toast; Apps grid with daemon-frecency Suggestions and the 8 category
sections, keyboard tile navigation, a pointer click on Show All / Show Less, live filter;
Studio dark and light; a busy bright wallpaper with a missing GTK icon theme (falls back
to Papirus-Dark, no missing icons); daemon offline (LOCAL badge, banner, local quick
action and app Suggestions); dragging the empty capsule moves the window while a
press-drag on typed text does not; fast Enter launches the top match and the HUD exits.
`GTK_A11Y=none`: stderr empty in every run (no GTK, CSS or PyGObject warnings).
