#!/usr/bin/env python3
"""Mock ane-spotlight daemon for UI development (no ANE, no models).

Speaks the real IPC contract on $XDG_RUNTIME_DIR/ane-spotlight.sock:
fuzzy-matches .desktop apps, Omarchy actions ("commands") and files under the
given directories, answers calculator / unit / base conversions ("calc") and
URLs or g/yt/gh/wiki web shortcuts ("web"), fakes index progress, and "runs"
upscale / bg_blur by copying the input file.

    dev/mock-ane-daemon.py [--socket PATH] [--warmup SECONDS] [--frecent ID,ID] [DIR ...]

Apps come from $XDG_DATA_HOME and $XDG_DATA_DIRS like the real daemon; launches
(action open) are counted as frecency, and an empty "apps" query returns the
frequent ones first (match_reason "Frequent"), which feeds the Apps grid's
Suggestions row. --frecent seeds that list.
"""

import argparse
import ast
import json
import operator
import re
import urllib.parse
import mimetypes
import os
import random
import shutil
import socket
import threading
import time
from pathlib import Path

CATS = {
    "images": {".png", ".jpg", ".jpeg", ".webp", ".gif", ".bmp", ".svg", ".avif", ".heic"},
    "videos": {".mp4", ".mkv", ".webm", ".mov", ".avi"},
    "docs": {".md", ".txt", ".pdf", ".rst", ".org", ".py", ".go", ".rs", ".c", ".h", ".json", ".toml", ".css"},
}


def category_for(path: Path) -> str:
    ext = path.suffix.lower()
    for cat, exts in CATS.items():
        if ext in exts:
            return cat
    return "files"


def app_dirs():
    home = os.environ.get("XDG_DATA_HOME") or os.path.expanduser("~/.local/share")
    dirs = os.environ.get("XDG_DATA_DIRS") or "/usr/local/share:/usr/share"
    return [os.path.join(d, "applications") for d in [home] + dirs.split(":") if d]


def load_apps():
    apps = []
    seen = set()
    for d in app_dirs():
        for f in sorted(Path(d).glob("*.desktop")) if os.path.isdir(d) else []:
            if f.name in seen:
                continue
            seen.add(f.name)
            name = icon = exe = comment = cats = ""
            nodisplay = False
            section = None
            try:
                for line in f.read_text(errors="replace").splitlines():
                    if line.startswith("["):
                        section = line.strip()
                        continue
                    if section != "[Desktop Entry]" or "=" not in line:
                        continue
                    k, v = line.split("=", 1)
                    if k == "Name" and not name:
                        name = v
                    elif k == "Icon":
                        icon = v
                    elif k == "Exec":
                        exe = v
                    elif k == "Comment" and not comment:
                        comment = v
                    elif k == "Categories":
                        cats = v
                    elif k in ("NoDisplay", "Hidden") and v.strip().lower() == "true":
                        nodisplay = True
            except OSError:
                continue
            if name and not nodisplay:
                apps.append({"id": f.name, "title": name, "subtitle": comment, "path": str(f),
                             "category": "apps", "icon": icon, "exec": exe, "snippet": comment,
                             "categories": cats})
    return apps


def scan(dirs, limit=4000):
    items = []
    for d in dirs:
        for root, subdirs, files in os.walk(d):
            subdirs[:] = [s for s in subdirs if not s.startswith(".")]
            for name in files:
                if name.startswith("."):
                    continue
                p = Path(root) / name
                try:
                    st = p.stat()
                except OSError:
                    continue
                cat = category_for(p)
                snippet = ""
                if cat == "docs" and p.suffix.lower() != ".pdf" and st.st_size < 200_000:
                    try:
                        snippet = p.read_text(errors="replace")[:600]
                    except OSError:
                        pass
                items.append({"id": str(p), "title": name, "subtitle": str(p.parent).replace(str(Path.home()), "~"),
                              "path": str(p), "category": cat, "mime": mimetypes.guess_type(name)[0] or "",
                              "snippet": snippet, "size_bytes": st.st_size, "mtime": int(st.st_mtime)})
                if len(items) >= limit:
                    return items
    return items


# Omarchy SUPER+SPACE menu actions (category "commands", shown as "Actions").
COMMANDS = [
    ("cmd:appearance.theme", "Theme", "Appearance · Theme", "preferences-desktop-theme-symbolic",
     "omarchy-shell shell summon omarchy.image-picker '{\"source\":\"themes\"}'", "Super + Ctrl + T"),
    ("cmd:appearance.background", "Wallpaper", "Appearance · Background", "preferences-desktop-wallpaper-symbolic",
     "omarchy-shell shell summon omarchy.image-picker '{\"source\":\"backgrounds\"}'", "Super + Ctrl + Space"),
    ("cmd:update.hardware.wifi", "Wi-Fi", "Update · Hardware", "network-wireless-symbolic", "omarchy-network-wifi", ""),
    ("cmd:update.hardware.bluetooth", "Bluetooth", "Update · Hardware", "bluetooth-symbolic", "omarchy-bluetooth", ""),
    ("cmd:update.hardware.audio", "Audio Output", "Update · Hardware", "audio-speakers-symbolic", "omarchy-audio-output-switch", ""),
    ("cmd:trigger.capture.screenshot", "Screenshot", "Trigger · Capture", "camera-photo-symbolic",
     "omarchy-capture-screenshot", "Print"),
    ("cmd:system.lock", "Lock Screen", "System · Lock", "system-lock-screen-symbolic",
     "omarchy-system-lock", "Super + Ctrl + L"),
    ("cmd:system.suspend", "Sleep", "System · Suspend", "weather-clear-night-symbolic", "systemctl suspend", ""),
    ("cmd:system.reboot", "Reboot", "System · Reboot", "system-reboot-symbolic", "systemctl reboot", ""),
    ("cmd:system.shutdown", "Shutdown", "System · Shutdown", "system-shutdown-symbolic", "systemctl poweroff", ""),
    ("cmd:learn.keybindings", "Keybindings", "Learn · Keybindings", "preferences-desktop-keyboard-shortcuts-symbolic",
     "omarchy-shell shell summon omarchy.menu '{\"mode\":\"keybindings\"}'", "Super + K"),
    ("cmd:omarchy.classic-menu", "Omarchy Classic Menu", "Open the original Omarchy root menu", "view-app-grid-symbolic",
     "omarchy-menu toggle root", ""),
]


def command_items():
    return [{"id": cid, "title": t, "subtitle": crumb, "category": "commands", "icon": icon, "exec": exe,
             "shortcut": keys, "snippet": f"Runs {exe}"} for cid, t, crumb, icon, exe, keys in COMMANDS]


_OPS = {ast.Add: operator.add, ast.Sub: operator.sub, ast.Mult: operator.mul, ast.Div: operator.truediv,
        ast.Mod: operator.mod, ast.Pow: operator.pow, ast.FloorDiv: operator.floordiv}
UNITS = {  # unit -> (dimension, factor to SI base)
    "mm": ("len", 0.001), "cm": ("len", 0.01), "m": ("len", 1.0), "km": ("len", 1000.0),
    "in": ("len", 0.0254), "ft": ("len", 0.3048), "yd": ("len", 0.9144), "mi": ("len", 1609.344),
    "g": ("mass", 0.001), "kg": ("mass", 1.0), "lb": ("mass", 0.45359237), "oz": ("mass", 0.028349523125),
    "ml": ("vol", 0.001), "l": ("vol", 1.0), "gal": ("vol", 3.785411784),
    "kb": ("data", 1e3), "mb": ("data", 1e6), "gb": ("data", 1e9), "tb": ("data", 1e12),
}


def _ev(n):
    if isinstance(n, ast.Expression):
        return _ev(n.body)
    if isinstance(n, ast.Constant) and isinstance(n.value, (int, float)):
        return n.value
    if isinstance(n, ast.BinOp) and type(n.op) in _OPS:
        return _OPS[type(n.op)](_ev(n.left), _ev(n.right))
    if isinstance(n, ast.UnaryOp) and isinstance(n.op, (ast.USub, ast.UAdd)):
        return -_ev(n.operand) if isinstance(n.op, ast.USub) else _ev(n.operand)
    raise ValueError("unsupported")


def _fmt(v):
    if isinstance(v, float) and v.is_integer() and abs(v) < 1e15:
        v = int(v)
    return (f"{v:,}" if isinstance(v, int) else f"{v:,.6g}"), str(v if isinstance(v, int) else round(v, 10))


def calc(q):
    """24 * 365 · 180 cm to ft · 0xff to dec · 100 f to c"""
    s = q.strip().lower()
    m = re.match(r"^(0x[0-9a-f]+|0b[01]+|0o[0-7]+|\d+)\s+(?:to|in)\s+(dec|hex|bin|oct)$", s)
    if m:
        v = int(m.group(1), 0)
        out = {"dec": str(v), "hex": hex(v), "bin": bin(v), "oct": oct(v)}[m.group(2)]
        return {"title": out if m.group(2) != "dec" else f"{v:,}", "copy_text": out,
                "subtitle": f"{m.group(1)} → {m.group(2)}", "match_reason": "Base converter"}
    m = re.match(r"^(-?[\d.]+)\s*(°?[cf])\s+(?:to|in)\s+(°?[cf])$", s)
    if m:
        v, a, b = float(m.group(1)), m.group(2)[-1], m.group(3)[-1]
        r = v * 9 / 5 + 32 if (a, b) == ("c", "f") else (v - 32) * 5 / 9 if (a, b) == ("f", "c") else v
        pretty, raw = _fmt(round(r, 2))
        return {"title": f"{pretty} °{b.upper()}", "copy_text": raw,
                "subtitle": f"{m.group(1)} °{a.upper()} → °{b.upper()}", "match_reason": "Unit converter"}
    m = re.match(r"^(-?[\d.]+)\s*([a-z]+)\s+(?:to|in)\s+([a-z]+)$", s)
    if m and m.group(2) in UNITS and m.group(3) in UNITS and UNITS[m.group(2)][0] == UNITS[m.group(3)][0]:
        v = float(m.group(1)) * UNITS[m.group(2)][1] / UNITS[m.group(3)][1]
        pretty, raw = _fmt(round(v, 4))
        return {"title": f"{pretty} {m.group(3)}", "copy_text": raw,
                "subtitle": f"{m.group(1)} {m.group(2)} → {m.group(3)}", "match_reason": "Unit converter"}
    if re.fullmatch(r"[\d\s.+\-*/%()^×÷,]+", s) and re.search(r"\d", s) and re.search(r"[+\-*/%^×÷]", s):
        try:
            v = _ev(ast.parse(s.replace("×", "*").replace("÷", "/").replace("^", "**").replace(",", ""),
                              mode="eval"))
        except (ValueError, SyntaxError, ZeroDivisionError, OverflowError):
            return None
        pretty, raw = _fmt(v)
        expr = re.sub(r"\s*([+\-*/×÷%^])\s*", r" \1 ", q.strip()).replace("*", "×").replace("/", "÷")
        return {"title": pretty, "copy_text": raw, "expression": re.sub(r"\s+", " ", expr),
                "subtitle": re.sub(r"\s+", " ", expr), "match_reason": "Calculator"}
    return None


WEB = {"g": ("Google", "https://www.google.com/search?q="), "yt": ("YouTube", "https://www.youtube.com/results?search_query="),
       "gh": ("GitHub", "https://github.com/search?q="), "wiki": ("Wikipedia", "https://en.wikipedia.org/w/index.php?search=")}


def web(q):
    s = q.strip()
    head, _, rest = s.partition(" ")
    if head.lower() in WEB and rest.strip():
        name, base = WEB[head.lower()]
        url = base + urllib.parse.quote_plus(rest.strip())
        return {"title": f"Search {name} for “{rest.strip()}”", "subtitle": url, "url": url,
                "match_reason": f"Web · {name}", "icon": "web-browser-symbolic"}
    if " " not in s and re.match(r"^(https?://\S+|(?:[\w-]+\.)+[a-z]{2,}(?:/\S*)?)$", s, re.I):
        url = s if "://" in s else "https://" + s
        return {"title": f"Open {s}", "subtitle": url, "url": url, "match_reason": "Web · URL",
                "snippet": "Opens in your default browser."}
    return None


def score(q, item):
    if not q:
        return 0.5 + random.random() * 0.1
    t = item["title"].lower()
    if t.startswith(q):
        return 0.93
    if q in t:
        return 0.84
    hay = (item.get("subtitle", "") + " " + item.get("snippet", "")).lower()
    if q in hay:
        return 0.71
    it = iter(t)
    return 0.52 if all(c in it for c in q) else 0.0


class Mock:
    def __init__(self, dirs, warmup, frecent=()):
        self.started = time.monotonic()
        self.warmup = warmup
        self.items = load_apps() + command_items() + scan(dirs)
        # id -> launch count; earlier --frecent ids count as used more often
        self.frecency = {fid: len(frecent) - i for i, fid in enumerate(frecent)}
        self.voice = True
        self.recording = False
        self.reindex_until = 0.0

    def counts(self):
        c = {k: 0 for k in ("apps", "commands", "images", "videos", "docs", "files")}
        for it in self.items:
            c[it["category"]] += 1
        return c

    def handle(self, req):
        op = req.get("op")
        if time.monotonic() - self.started < self.warmup:
            return {"ok": False, "message": "warming up"}
        if op == "search":
            t0 = time.perf_counter()
            raw = str(req.get("query", ""))
            q = raw.strip().lower()
            cat = req.get("category", "all")
            pool = [i for i in self.items if cat in ("all", i["category"])]
            instant = []
            if cat == "all" and q:
                c = calc(raw)
                if c:
                    instant.append(dict(c, id="calc:" + q, category="calc", score=1.0))
                w = web(raw)
                if w:
                    instant.append(dict(w, id="web:" + w["url"], category="web", score=0.99))
            if q:
                ranked = [(score(q, i), i) for i in pool]
                ranked = [(s, i) for s, i in ranked if s > 0]
                ranked.sort(key=lambda t: -t[0])
            elif cat == "commands":
                ranked = [(0.0, i) for i in pool]
            elif cat == "apps":
                # like ane-spotlightd: frecency apps first (score 2+, "Frequent"), then the rest
                ranked = sorted(((2.0 + 0.1 * self.frecency[i["id"]] if self.frecency.get(i["id"]) else 0.0, i)
                                 for i in pool), key=lambda t: -t[0])
            else:
                ranked = sorted(((0.0, i) for i in pool if i["category"] not in ("apps", "commands")),
                                key=lambda t: -t[1].get("mtime", 0)) or [(0.0, i) for i in pool]
            out = list(instant)
            for s, i in ranked[: int(req.get("limit", 24))]:
                r = dict(i, score=round(s, 2))
                r.pop("categories", None)
                if not q and s >= 2.0:
                    r["match_reason"] = "Frequent"
                else:
                    r["match_reason"] = f"Clipstral {round(s * 100)}%" if s else "Recent"
                out.append(r)
            time.sleep(0.004)
            ms = (time.perf_counter() - t0) * 1000 + 3.0
            return {"ok": True, "query_ms": ms, "ane_ms": round(ms * 0.4, 2),
                    "mode": "clipstral+fuzzy", "results": out}
        if op == "status":
            c = self.counts()
            indexing = time.monotonic() < self.reindex_until
            prog = 1.0 if not indexing else 1 - (self.reindex_until - time.monotonic()) / 8
            return {"ok": True,
                    "clipstral": {"ready": True, "backend": "H16 ANE + G17P Vulkan",
                                  "model": "Mistral-Multimodal-Embed-1B"},
                    "index": dict(c, total=sum(c.values()), indexing=indexing, progress=round(prog, 3),
                                  current_file=random.choice(self.items)["path"] if indexing else ""),
                    "services": {"voice_isolate": {"active": self.voice, "device": "ANE Voice Isolated Mic"},
                                 "camera_denoise": {"active": True, "models": "VGA/720p/1080p H16 ANE"},
                                 "whisper": {"ready": True, "recording": self.recording,
                                             "hotkey": "Super+H / Alt+Space"}}}
        if op == "action":
            act = req.get("action")
            if act == "toggle_voice_isolate":
                self.voice = not self.voice
                return {"ok": True, "message": "Voice isolation " + ("on" if self.voice else "off")}
            if act == "reindex":
                self.reindex_until = time.monotonic() + 8
                return {"ok": True, "message": "Re-indexing started"}
            if act == "whisper_toggle":
                self.recording = not self.recording
                return {"ok": True, "message": "Listening" if self.recording else "Stopped",
                        **({} if self.recording else {"text": " hello from whisper"})}
            if act in ("upscale", "bg_blur"):
                src = Path(str(req.get("path", "")))
                if not src.is_file():
                    return {"ok": False, "message": "no such file"}
                t0 = time.perf_counter()
                time.sleep(0.6)
                out = src.with_name(f"{src.stem}_{'2x' if act == 'upscale' else 'blur'}{src.suffix}")
                shutil.copyfile(src, out)
                return {"ok": True, "message": "saved", "out_path": str(out),
                        "ane_ms": round((time.perf_counter() - t0) * 1000 / 14, 1)}
            if act == "copy_text":
                text = str(req.get("text", ""))
                return {"ok": bool(text), "message": f"copied {len(text)} chars" if text else "nothing to copy"}
            if act in ("open", "reveal"):
                if act == "open" and req.get("id"):
                    self.frecency[str(req["id"])] = self.frecency.get(str(req["id"]), 0) + 1
                return {"ok": False, "message": "mock daemon does not launch; UI falls back locally"}
            return {"ok": False, "message": f"unknown action {act}"}
        return {"ok": False, "message": f"unknown op {op}"}


def serve(conn, mock):
    with conn:
        buf = b""
        while b"\n" not in buf:
            chunk = conn.recv(65536)
            if not chunk:
                return
            buf += chunk
        try:
            resp = mock.handle(json.loads(buf.split(b"\n", 1)[0]))
        except Exception as exc:  # noqa: BLE001
            resp = {"ok": False, "message": repr(exc)}
        conn.sendall((json.dumps(resp) + "\n").encode())


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--socket", default=os.path.join(os.environ.get("XDG_RUNTIME_DIR", "/tmp"), "ane-spotlight.sock"))
    ap.add_argument("--warmup", type=float, default=0.0)
    ap.add_argument("--frecent", default="", help="comma-separated app ids to seed as frequently used")
    ap.add_argument("dirs", nargs="*", default=[str(Path.home() / "Pictures"), str(Path.home() / "Documents")])
    a = ap.parse_args()
    mock = Mock([d for d in a.dirs if os.path.isdir(d)], a.warmup,
                [x.strip() for x in a.frecent.split(",") if x.strip()])
    try:
        os.unlink(a.socket)
    except FileNotFoundError:
        pass
    srv = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    srv.bind(a.socket)
    os.chmod(a.socket, 0o600)
    srv.listen(16)
    print(f"mock daemon: {len(mock.items)} items on {a.socket}", flush=True)
    while True:
        conn, _ = srv.accept()
        threading.Thread(target=serve, args=(conn, mock), daemon=True).start()


if __name__ == "__main__":
    main()
