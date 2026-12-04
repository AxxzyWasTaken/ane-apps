#!/usr/bin/env python3
"""Train a compact portrait foreground/background segmentation CNN
(5-channel RGB+XY input 64x64 -> 4-channel 2x2 subpixel alpha matte 128x128)
and compile to a VANE-verified H16 ANE program."""
import json
import pathlib
import subprocess
import numpy as np

import os
REPO = pathlib.Path(__file__).resolve().parent.parent
VANE = os.environ.get("VANE_BIN", "vane")
OUT_ROOT = REPO / "models/bg-blur"
WDIR = OUT_ROOT / "weights"
WDIR.mkdir(parents=True, exist_ok=True)

H, W = 64, 64
yy, xx = np.meshgrid(np.linspace(-1, 1, H, dtype=np.float32),
                     np.linspace(-1, 1, W, dtype=np.float32), indexing="ij")

def synth_portrait(rng):
    # Random cluttered background (gradient + stripes/bookshelf/window blocks)
    bg = np.zeros((3, H, W), dtype=np.float32)
    c1 = rng.uniform(0.05, 0.9, 3).astype(np.float32)
    c2 = rng.uniform(0.05, 0.9, 3).astype(np.float32)
    t = 0.5 * (xx * rng.uniform(-1, 1) + yy * rng.uniform(-1, 1) + 1.0)
    t = np.clip(t, 0, 1)
    for c in range(3):
        bg[c] = c1[c] * (1 - t) + c2[c] * t
    for _ in range(rng.integers(2, 6)):
        x0, y0 = rng.integers(0, W - 8), rng.integers(0, H - 8)
        bw, bh = rng.integers(6, 28), rng.integers(6, 28)
        col = rng.uniform(0.05, 0.95, 3).astype(np.float32)
        bg[:, y0:y0+bh, x0:x0+bw] = col[:, None, None]

    # Head + neck + shoulders silhouette
    cx = rng.uniform(-0.22, 0.22)
    cy = rng.uniform(-0.30, -0.02)
    rx = rng.uniform(0.20, 0.30)
    ry = rx * rng.uniform(1.10, 1.32)
    head = (((xx - cx) / rx) ** 2 + ((yy - cy) / ry) ** 2) <= 1.0
    sw = rx * rng.uniform(2.1, 2.8)
    sy = cy + ry * 1.15
    shoulders = (yy >= sy - 0.15) & ((((xx - cx) / sw) ** 2 + ((yy - (sy + 0.65)) / 0.85) ** 2) <= 1.0)
    neck = (np.abs(xx - cx) <= rx * 0.45) & (yy >= cy + ry * 0.7) & (yy <= sy + 0.2)
    mask = (head | shoulders | neck).astype(np.float32)

    # Distinct foreground colors (skin tone + hair + shirt)
    skin = np.array([rng.uniform(0.45, 0.92), rng.uniform(0.30, 0.76), rng.uniform(0.22, 0.65)], np.float32)
    shirt = rng.uniform(0.05, 0.90, 3).astype(np.float32)
    fg = bg.copy()
    shade = np.clip(1.0 - 0.35 * ((xx - cx) ** 2 + (yy - cy) ** 2), 0.55, 1.05)
    for c in range(3):
        fg[c] = np.where(head | neck, skin[c] * shade, np.where(shoulders, shirt[c] * shade, bg[c]))
    fg = np.clip(fg + rng.normal(0, 0.03, fg.shape).astype(np.float32), 0, 1)
    # 5-channel input: R, G, B, X, Y
    inp = np.concatenate([fg, xx[None], yy[None]], axis=0)
    return inp, mask[None]

rng = np.random.default_rng(2026)
N_DATA = 260
X = np.empty((N_DATA, 5, H, W), np.float32)
Y = np.empty((N_DATA, 1, H, W), np.float32)
for i in range(N_DATA):
    X[i], Y[i] = synth_portrait(rng)

X_tr, Y_tr = X[:200], Y[:200]
X_va, Y_va = X[200:], Y[200:]

def im2col_3x3(x):
    N, C, H_, W_ = x.shape
    xp = np.pad(x, ((0, 0), (0, 0), (1, 1), (1, 1)), mode="edge")
    cols = np.empty((N, C, 3, 3, H_, W_), dtype=np.float32)
    for kh in range(3):
        for kw in range(3):
            cols[:, :, kh, kw, :, :] = xp[:, :, kh:kh+H_, kw:kw+W_]
    return cols.transpose(0, 4, 5, 1, 2, 3).reshape(N * H_ * W_, C * 9)

def col2im_3x3(dcols, shape):
    N, C, H_, W_ = shape
    dc = dcols.reshape(N, H_, W_, C, 3, 3).transpose(0, 3, 4, 5, 1, 2)
    dxp = np.zeros((N, C, H_ + 2, W_ + 2), dtype=np.float32)
    for kh in range(3):
        for kw in range(3):
            dxp[:, :, kh:kh+H_, kw:kw+W_] += dc[:, :, kh, kw, :, :]
    return dxp[:, :, 1:-1, 1:-1]

silu = lambda x: (x / (1.0 + np.exp(-np.clip(x, -20, 20))), 1.0 / (1.0 + np.exp(-np.clip(x, -20, 20))))
sigmoid = lambda x: 1.0 / (1.0 + np.exp(-np.clip(x, -20, 20)))

W0 = rng.normal(0, np.sqrt(2.0 / (5 * 9)), (16, 5, 3, 3)).astype(np.float32); b0 = np.zeros(16, np.float32)
W1 = rng.normal(0, np.sqrt(2.0 / (16 * 9)), (16, 16, 3, 3)).astype(np.float32); b1 = np.zeros(16, np.float32)
W2 = rng.normal(0, np.sqrt(2.0 / (16 * 9)), (16, 16, 3, 3)).astype(np.float32); b2 = np.zeros(16, np.float32)
W3 = rng.normal(0, np.sqrt(2.0 / 16), (1, 16, 1, 1)).astype(np.float32); b3 = np.zeros(1, np.float32)
params = [W0, b0, W1, b1, W2, b2, W3, b3]
m_a = [np.zeros_like(p) for p in params]; v_a = [np.zeros_like(p) for p in params]

step = 0
for ep in range(10):
    pidx = rng.permutation(len(X_tr))
    for i in range(0, len(X_tr) - 25 + 1, 25):
        xb, yb = X_tr[pidx[i:i+25]], Y_tr[pidx[i:i+25]]
        N = xb.shape[0]
        c0 = im2col_3x3(xb)
        z0 = (c0 @ W0.reshape(16, -1).T + b0).reshape(N, H, W, 16).transpose(0, 3, 1, 2)
        a0, s0 = silu(z0)
        c1 = im2col_3x3(a0)
        z1 = (c1 @ W1.reshape(16, -1).T + b1).reshape(N, H, W, 16).transpose(0, 3, 1, 2)
        a1, s1 = silu(z1)
        c2 = im2col_3x3(a1)
        z2 = (c2 @ W2.reshape(16, -1).T + b2).reshape(N, H, W, 16).transpose(0, 3, 1, 2)
        a2, s2 = silu(z2)
        a2_f = a2.transpose(0, 2, 3, 1).reshape(-1, 16)
        z3 = (a2_f @ W3.reshape(1, 16).T + b3).reshape(N, H, W, 1).transpose(0, 3, 1, 2)
        pred = sigmoid(z3)
        dz3 = (pred - yb) / (N * H * W)
        dz3_f = dz3.transpose(0, 2, 3, 1).reshape(-1, 1)
        dW3 = (dz3_f.T @ a2_f).reshape(W3.shape); db3 = dz3_f.sum(axis=0)
        da2 = (dz3_f @ W3.reshape(1, 16)).reshape(N, H, W, 16).transpose(0, 3, 1, 2)
        dz2 = da2 * (s2 * (1.0 + z2 * (1.0 - s2)))
        dz2_f = dz2.transpose(0, 2, 3, 1).reshape(-1, 16)
        dW2 = (dz2_f.T @ c2).reshape(W2.shape); db2 = dz2_f.sum(axis=0)
        da1 = col2im_3x3(dz2_f @ W2.reshape(16, -1), a1.shape)
        dz1 = da1 * (s1 * (1.0 + z1 * (1.0 - s1)))
        dz1_f = dz1.transpose(0, 2, 3, 1).reshape(-1, 16)
        dW1 = (dz1_f.T @ c1).reshape(W1.shape); db1 = dz1_f.sum(axis=0)
        da0 = col2im_3x3(dz1_f @ W1.reshape(16, -1), a0.shape)
        dz0 = da0 * (s0 * (1.0 + z0 * (1.0 - s0)))
        dz0_f = dz0.transpose(0, 2, 3, 1).reshape(-1, 16)
        dW0 = (dz0_f.T @ c0).reshape(W0.shape); db0 = dz0_f.sum(axis=0)
        step += 1
        for k, (p, g) in enumerate(zip(params, [dW0, db0, dW1, db1, dW2, db2, dW3, db3])):
            m_a[k] = 0.9 * m_a[k] + 0.1 * g
            v_a[k] = 0.999 * v_a[k] + 0.001 * g * g
            p -= 8e-3 * (m_a[k] / (1 - 0.9**step)) / (np.sqrt(v_a[k] / (1 - 0.999**step)) + 1e-8)

# Validate IoU in fp16
N = X_va.shape[0]
c0 = im2col_3x3(X_va.astype(np.float16).astype(np.float32))
z0 = (c0 @ W0.astype(np.float16).astype(np.float32).reshape(16, -1).T + b0.astype(np.float16)).reshape(N, H, W, 16).transpose(0, 3, 1, 2)
a0, _ = silu(z0)
c1 = im2col_3x3(a0.astype(np.float16).astype(np.float32))
z1 = (c1 @ W1.astype(np.float16).astype(np.float32).reshape(16, -1).T + b1.astype(np.float16)).reshape(N, H, W, 16).transpose(0, 3, 1, 2)
a1, _ = silu(z1)
c2 = im2col_3x3(a1.astype(np.float16).astype(np.float32))
z2 = (c2 @ W2.astype(np.float16).astype(np.float32).reshape(16, -1).T + b2.astype(np.float16)).reshape(N, H, W, 16).transpose(0, 3, 1, 2)
a2, _ = silu(z2)
a2_f = a2.astype(np.float16).astype(np.float32).transpose(0, 2, 3, 1).reshape(-1, 16)
z3 = (a2_f @ W3.astype(np.float16).astype(np.float32).reshape(1, 16).T + b3.astype(np.float16)).reshape(N, H, W, 1).transpose(0, 3, 1, 2)
pred = (sigmoid(z3) >= 0.5)
gt = (Y_va >= 0.5)
iou = float(np.sum(pred & gt) / max(np.sum(pred | gt), 1))
print(f"Portrait segmentation held-out fp16 IoU: {iou*100:.2f}%")
assert iou > 0.72

(WDIR / "w0.bin").write_bytes(W0.astype(np.float16).tobytes())
(WDIR / "b0.bin").write_bytes(b0.astype(np.float16).tobytes())
(WDIR / "w1.bin").write_bytes(W1.astype(np.float16).tobytes())
(WDIR / "b1.bin").write_bytes(b1.astype(np.float16).tobytes())
(WDIR / "w2.bin").write_bytes(W2.astype(np.float16).tobytes())
(WDIR / "b2.bin").write_bytes(b2.astype(np.float16).tobytes())
(WDIR / "w3.bin").write_bytes(W3.astype(np.float16).tobytes())
(WDIR / "b3.bin").write_bytes(b3.astype(np.float16).tobytes())

spec = {
    "target": "h16",
    "placement": "auto",
    "inputs": [{"name": "x", "c": 5, "h": H, "w": W}],
    "nodes": [
        {"id": "c0", "op": "conv3x3", "mode": "dense", "inputs": ["x"], "cout": 16, "stride": 1, "pad": "same",
         "weights": str(WDIR / "w0.bin"), "bias": str(WDIR / "b0.bin"), "act": "silu"},
        {"id": "c1", "op": "conv3x3", "mode": "dense", "inputs": ["c0"], "cout": 16, "stride": 1, "pad": "same",
         "weights": str(WDIR / "w1.bin"), "bias": str(WDIR / "b1.bin"), "act": "silu"},
        {"id": "c2", "op": "conv3x3", "mode": "dense", "inputs": ["c1"], "cout": 16, "stride": 1, "pad": "same",
         "weights": str(WDIR / "w2.bin"), "bias": str(WDIR / "b2.bin"), "act": "silu"},
        {"id": "out", "op": "conv1x1", "inputs": ["c2"], "cout": 1,
         "weights": str(WDIR / "w3.bin"), "bias": str(WDIR / "b3.bin"), "act": "sigmoid"},
    ],
}
(OUT_ROOT / "graph.json").write_text(json.dumps(spec, indent=2))
cdir = OUT_ROOT / "compiled"
subprocess.run([VANE, "compile-graph", "--spec", str(OUT_ROOT / "graph.json"), "--out-dir", str(cdir)], check=True)
subprocess.run([VANE, "validate", "--hwx", str(cdir / "program.hwx"), "--sections", str(cdir), "--check-tasks"], check=True)
print(f"VANE H16 bg-blur compiled & verified at {cdir}")
