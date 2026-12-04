#!/usr/bin/env python3
"""Mock ane-spotlight daemon for UI development (no ANE, no models).

Speaks the real IPC contract on $XDG_RUNTIME_DIR/ane-spotlight.sock:
fuzzy-matches .desktop apps plus files under the given directories, fakes
index progress, and "runs" upscale / bg_blur by copying the input file.

    dev/mock-ane-daemon.py [--socket PATH] [--warmup SECONDS] [DIR ...]
"""

import argparse
import json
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


def load_apps():
    apps = []
    for d in ("/usr/share/applications", os.path.expanduser("~/.local/share/applications")):
        for f in sorted(Path(d).glob("*.desktop")) if os.path.isdir(d) else []:
            name = icon = exe = comment = ""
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
                    elif k in ("NoDisplay", "Hidden") and v.strip().lower() == "true":
                        nodisplay = True
            except OSError:
                continue
            if name and not nodisplay:
                apps.append({"id": f.name, "title": name, "subtitle": comment, "path": str(f),
                             "category": "apps", "icon": icon, "exec": exe, "snippet": comment})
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
    def __init__(self, dirs, warmup):
        self.started = time.monotonic()
        self.warmup = warmup
        self.items = load_apps() + scan(dirs)
        self.voice = True
        self.recording = False
        self.reindex_until = 0.0

    def counts(self):
        c = {k: 0 for k in ("apps", "images", "videos", "docs", "files")}
        for it in self.items:
            c[it["category"]] += 1
        return c

    def handle(self, req):
        op = req.get("op")
        if time.monotonic() - self.started < self.warmup:
            return {"ok": False, "message": "warming up"}
        if op == "search":
            t0 = time.perf_counter()
            q = str(req.get("query", "")).strip().lower()
            cat = req.get("category", "all")
            pool = [i for i in self.items if cat in ("all", i["category"])]
            if q:
                ranked = [(score(q, i), i) for i in pool]
                ranked = [(s, i) for s, i in ranked if s > 0]
                ranked.sort(key=lambda t: -t[0])
            else:
                ranked = sorted(((0.0, i) for i in pool if i["category"] != "apps"),
                                key=lambda t: -t[1].get("mtime", 0)) or [(0.0, i) for i in pool]
            out = []
            for s, i in ranked[: int(req.get("limit", 24))]:
                r = dict(i, score=round(s, 2))
                r["match_reason"] = f"Clipstral {round(s * 100)}%" if s else "Recent"
                out.append(r)
            time.sleep(0.004)
            return {"ok": True, "query_ms": (time.perf_counter() - t0) * 1000 + 3.0,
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
            if act in ("open", "reveal"):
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
    ap.add_argument("dirs", nargs="*", default=[str(Path.home() / "Pictures"), str(Path.home() / "Documents")])
    a = ap.parse_args()
    mock = Mock([d for d in a.dirs if os.path.isdir(d)], a.warmup)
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
