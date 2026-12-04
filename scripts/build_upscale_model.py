#!/usr/bin/env python3
"""Parse bloc97/Anime4K (MIT) Upscale CNN x2 (S) GLSL weights, verify against
NumPy reference, and compile an H16 ANE program via VANE."""
import json
import pathlib
import re
import subprocess
import numpy as np

import os
REPO = pathlib.Path(__file__).resolve().parent.parent
VANE = os.environ.get("VANE_BIN", "vane")
GLSL = REPO / "models/upscale/Anime4K_Upscale_CNN_x2_S.glsl"
OUT_ROOT = REPO / "models/upscale/vane-h16-256"
WDIR = OUT_ROOT / "weights"
WDIR.mkdir(parents=True, exist_ok=True)

text = GLSL.read_text()
# Split into hook passes
passes = re.split(r"(?=//\!DESC )", text)
conv_passes = [p for p in passes if "Conv-" in p.splitlines()[0]]
assert len(conv_passes) == 4, f"Expected 4 conv passes, got {len(conv_passes)}"

mat_re = re.compile(
    r"mat4\(([^)]+)\)\s*\*\s*go_(\d+)\(\s*([-0-9.]+)\s*,\s*([-0-9.]+)\s*\)"
)
bias_re = re.compile(r"result\s*\+=\s*vec4\(([^)]+)\)\s*;")

layers = []
for idx, p in enumerate(conv_passes):
    is_first = (idx == 0)
    is_last = (idx == len(conv_passes) - 1)
    cin = 3 if is_first else 8
    cout_raw = 4
    W = np.zeros((cout_raw, cin, 3, 3), dtype=np.float32)
    matches = mat_re.findall(p)
    assert len(matches) == (9 if is_first else 18), f"layer {idx}: {len(matches)} mats"
    for vals_s, go_idx_s, dx_s, dy_s in matches:
        vals = [float(v.strip()) for v in vals_s.split(",")]
        assert len(vals) == 16
        # GLSL mat4 is column-major: vals[col*4 + row] multiplies in[col] into out[row]
        M = np.array(vals, dtype=np.float32).reshape(4, 4).T  # shape (row=out, col=in)
        go_idx = int(go_idx_s)
        kw = int(round(float(dx_s))) + 1  # -1,0,1 -> 0,1,2
        kh = int(round(float(dy_s))) + 1  # -1,0,1 -> 0,1,2
        if is_first:
            W[:, 0:3, kh, kw] = M[:, 0:3]
        else:
            W[:, go_idx * 4:(go_idx + 1) * 4, kh, kw] = M
    bm = bias_re.findall(p)
    assert len(bm) == 1
    b = np.array([float(v.strip()) for v in bm[0].split(",")], dtype=np.float32)
    assert b.shape == (4,)

    if not is_last:
        # CReLU equivalence: concat(ReLU(x), ReLU(-x)) == ReLU(conv([+W; -W], [+b; -b]))
        W_crelu = np.concatenate([W, -W], axis=0)  # (8, cin, 3, 3)
        b_crelu = np.concatenate([b, -b], axis=0)  # (8,)
        layers.append((f"conv{idx}", cin, 8, W_crelu, b_crelu, True))
    else:
        layers.append((f"conv{idx}", cin, 4, W, b, False))

# Verify CReLU algebra on a random tiny input
rng = np.random.default_rng(7)
x_test = rng.uniform(0, 1, size=(1, 3, 12, 12)).astype(np.float32)

def conv3x3_same(x, W, b):
    _, ci, H, Ww = x.shape
    co = W.shape[0]
    xp = np.pad(x, ((0, 0), (0, 0), (1, 1), (1, 1)), mode="constant")
    y = np.zeros((1, co, H, Ww), dtype=np.float32)
    for kh in range(3):
        for kw in range(3):
            y += np.einsum("oi,nihw->nohw", W[:, :, kh, kw], xp[:, :, kh:kh+H, kw:kw+Ww])
    return y + b.reshape(1, co, 1, 1)

# Reference via explicit CReLU vs fused 8-ch ReLU
cur_fused = x_test
for name, ci, co, W, b, relu in layers:
    cur_fused = conv3x3_same(cur_fused, W, b)
    if relu:
        cur_fused = np.maximum(cur_fused, 0.0)

# Explicit un-doubled check
cur_exp = x_test
for idx, (name, ci, co, W, b, relu) in enumerate(layers):
    if relu:
        raw = conv3x3_same(cur_exp, W[:4], b[:4])
        cur_exp = np.concatenate([np.maximum(raw, 0.0), np.maximum(-raw, 0.0)], axis=1)
    else:
        cur_exp = conv3x3_same(cur_exp, W, b)

err = float(np.max(np.abs(cur_fused - cur_exp)))
print(f"CReLU equivalence check max_abs_diff = {err:.2e}")
assert err < 1e-6

# Save fp16 weights & build VANE graph for 256x256 tile (3 RGB channels -> 4 subpixel residuals)
# Note: pad input channels 3->4 (zero-weight 4th channel) for clean 4-channel alignment if desired,
# or use 3 directly; let's check both — 3 is standard, let's pad input to 4 (channel 3 = 0) to match
# ANE's cleanest 4-channel planar layout and verify!
nodes = []
prev = "x"
for idx, (name, ci, co, W, b, relu) in enumerate(layers):
    if idx == 0:
        # Pad cin 3 -> 4 with zeros so host writes RGBA/4-plane naturally
        W4 = np.zeros((co, 4, 3, 3), dtype=np.float16)
        W4[:, :3, :, :] = W.astype(np.float16)
        W_fp16 = W4
    else:
        W_fp16 = W.astype(np.float16)
    b_fp16 = b.astype(np.float16)
    wf = WDIR / f"{name}_w.bin"
    bf = WDIR / f"{name}_b.bin"
    wf.write_bytes(W_fp16.tobytes())
    bf.write_bytes(b_fp16.tobytes())
    nodes.append({
        "id": name,
        "op": "conv3x3",
        "mode": "dense",
        "inputs": [prev],
        "cout": co,
        "stride": 1,
        "pad": "same",
        "weights": str(wf),
        "bias": str(bf),
        "relu": relu,
    })
    prev = name

spec = {
    "target": "h16",
    "placement": "auto",
    "inputs": [{"name": "x", "c": 4, "h": 256, "w": 256}],
    "nodes": nodes,
}
spec_path = OUT_ROOT / "graph.json"
spec_path.write_text(json.dumps(spec, indent=2))
compiled_dir = OUT_ROOT / "compiled"
subprocess.run(
    [VANE, "compile-graph", "--spec", str(spec_path), "--strip-height", "auto", "--out-dir", str(compiled_dir)],
    check=True,
)
subprocess.run(
    [VANE, "validate", "--hwx", str(compiled_dir / "program.hwx"), "--sections", str(compiled_dir), "--check-tasks"],
    check=True,
)
print(f"VANE H16 Anime4K x2 (256x256 tile) compiled & verified at {compiled_dir}")
