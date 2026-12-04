#!/usr/bin/env python3
"""Train a lightweight convolutional Voice Activity Detector (VAD) using VANE
Milestone 5 ops (conv3x3 + conv3x3 + reduce mean hw + conv1x1 sigmoid) and
compile to a VANE-verified H16 ANE program."""
import json
import pathlib
import subprocess
import numpy as np
from scipy.signal import stft

import os
REPO = pathlib.Path(__file__).resolve().parent.parent
VANE = os.environ.get("VANE_BIN", "vane")
OUT_ROOT = REPO / "models/vad"
WDIR = OUT_ROOT / "weights"
WDIR.mkdir(parents=True, exist_ok=True)

SR = 16000
N_FFT = 512
HOP = 256
N_BANDS = 32
T_FRAMES = 16

def make_fb():
    n_bins = N_FFT // 2 + 1
    freqs = np.linspace(0, SR / 2, n_bins)
    hz2mel = lambda f: 2595.0 * np.log10(1.0 + f / 700.0)
    mel2hz = lambda m: 700.0 * (10.0 ** (m / 2595.0) - 1.0)
    hz = mel2hz(np.linspace(hz2mel(80.0), hz2mel(7500.0), N_BANDS + 2))
    fb = np.zeros((N_BANDS, n_bins), dtype=np.float32)
    for i in range(N_BANDS):
        up = (freqs - hz[i]) / max(hz[i + 1] - hz[i], 1e-6)
        dn = (hz[i + 2] - freqs) / max(hz[i + 2] - hz[i + 1], 1e-6)
        fb[i] = np.maximum(0.0, np.minimum(up, dn))
    return (fb / np.maximum(fb.sum(axis=1, keepdims=True), 1e-6)).astype(np.float32)

FB = make_fb()

def make_chunk(rng, is_speech):
    n = HOP * (T_FRAMES + 1)
    t = np.arange(n, dtype=np.float32) / SR
    # Background: silence, fan noise, hum, or keyboard click
    kind = rng.integers(0, 4)
    sig = np.zeros(n, dtype=np.float32)
    if kind >= 1:
        w = rng.normal(0, 1, n).astype(np.float32)
        W = np.fft.rfft(w); f = np.fft.rfftfreq(n, 1.0 / SR)
        fan = np.fft.irfft(W / np.maximum(f, 30.0) ** rng.uniform(0.4, 1.2), n=n).astype(np.float32)
        sig += fan / (np.std(fan) + 1e-6) * rng.uniform(0.005, 0.10)
    if kind == 2:
        sig += rng.uniform(0.01, 0.06) * np.sin(2 * np.pi * rng.choice([50.0, 60.0]) * t)
    if kind == 3:
        cpos = rng.integers(0, n - 300)
        ct = np.arange(250, dtype=np.float32) / SR
        sig[cpos:cpos + 250] += rng.uniform(0.15, 0.45) * np.exp(-ct * 65.0) * rng.normal(0, 1, 250)
    if is_speech:
        f0 = rng.uniform(95.0, 270.0)
        f1, f2, f3 = rng.uniform(320, 820), rng.uniform(950, 2300), rng.uniform(2400, 3300)
        ph = 2 * np.pi * np.cumsum(f0 * (1.0 + rng.uniform(-0.12, 0.12) * t / max(t[-1], 1e-3))) / SR
        v = np.zeros(n, dtype=np.float32)
        for h in range(1, 20):
            fh = f0 * h
            if fh > 7400: break
            g = (np.exp(-0.5*((fh-f1)/140)**2) + 0.7*np.exp(-0.5*((fh-f2)/220)**2) + 0.3*np.exp(-0.5*((fh-f3)/300)**2)) / (h**0.6)
            v += g * np.sin(h * ph + rng.uniform(0, 2*np.pi))
        env = np.maximum(0.0, np.sin(np.pi * t / max(t[-1], 1e-3))) ** 0.5
        sig += env * v / (np.std(v) + 1e-6) * rng.uniform(0.08, 0.35)
    _, _, Z = stft(sig, fs=SR, nperseg=N_FFT, noverlap=N_FFT - HOP, window="hann")
    mag = FB @ np.abs(Z).astype(np.float32)
    lm = np.log1p(mag[:, :T_FRAMES] * 10.0) / 4.0
    if lm.shape[1] < T_FRAMES:
        lm = np.pad(lm, ((0, 0), (0, T_FRAMES - lm.shape[1])), mode="edge")
    return lm[None, :, :].astype(np.float32)

rng = np.random.default_rng(77)
N_DATA = 1600
X = np.stack([make_chunk(rng, i % 2 == 1) for i in range(N_DATA)], axis=0)
Y = np.array([float(i % 2 == 1) for i in range(N_DATA)], dtype=np.float32).reshape(-1, 1)
perm = rng.permutation(N_DATA)
X, Y = X[perm], Y[perm]
X_tr, Y_tr = X[:1300], Y[:1300]
X_va, Y_va = X[1300:], Y[1300:]

def im2col_3x3(x):
    N, C, H, W = x.shape
    xp = np.pad(x, ((0, 0), (0, 0), (1, 1), (1, 1)), mode="constant")
    cols = np.empty((N, C, 3, 3, H, W), dtype=np.float32)
    for kh in range(3):
        for kw in range(3):
            cols[:, :, kh, kw, :, :] = xp[:, :, kh:kh+H, kw:kw+W]
    return cols.transpose(0, 4, 5, 1, 2, 3).reshape(N * H * W, C * 9)

def col2im_3x3(dcols, shape):
    N, C, H, W = shape
    dc = dcols.reshape(N, H, W, C, 3, 3).transpose(0, 3, 4, 5, 1, 2)
    dxp = np.zeros((N, C, H + 2, W + 2), dtype=np.float32)
    for kh in range(3):
        for kw in range(3):
            dxp[:, :, kh:kh+H, kw:kw+W] += dc[:, :, kh, kw, :, :]
    return dxp[:, :, 1:-1, 1:-1]

silu = lambda x: (x / (1.0 + np.exp(-np.clip(x, -20, 20))), 1.0 / (1.0 + np.exp(-np.clip(x, -20, 20))))
sigmoid = lambda x: 1.0 / (1.0 + np.exp(-np.clip(x, -20, 20)))

W0 = rng.normal(0, np.sqrt(2.0 / 9), (16, 1, 3, 3)).astype(np.float32); b0 = np.zeros(16, np.float32)
W1 = rng.normal(0, np.sqrt(2.0 / (16 * 9)), (16, 16, 3, 3)).astype(np.float32); b1 = np.zeros(16, np.float32)
W2 = rng.normal(0, np.sqrt(2.0 / 16), (1, 16, 1, 1)).astype(np.float32); b2 = np.zeros(1, np.float32)
params = [W0, b0, W1, b1, W2, b2]
m_a = [np.zeros_like(p) for p in params]; v_a = [np.zeros_like(p) for p in params]

step = 0
for ep in range(16):
    pidx = rng.permutation(len(X_tr))
    for i in range(0, len(X_tr) - 32 + 1, 32):
        xb, yb = X_tr[pidx[i:i+32]], Y_tr[pidx[i:i+32]]
        N, _, H, W = xb.shape
        c0 = im2col_3x3(xb)
        z0 = (c0 @ W0.reshape(16, -1).T + b0).reshape(N, H, W, 16).transpose(0, 3, 1, 2)
        a0, s0 = silu(z0)
        c1 = im2col_3x3(a0)
        z1 = (c1 @ W1.reshape(16, -1).T + b1).reshape(N, H, W, 16).transpose(0, 3, 1, 2)
        a1, s1 = silu(z1)
        gap = a1.mean(axis=(2, 3))  # (N, 16)
        z2 = gap @ W2.reshape(1, 16).T + b2  # (N, 1)
        pred = sigmoid(z2)
        dz2 = (pred - yb) / N
        dW2 = (dz2.T @ gap).reshape(W2.shape)
        db2 = dz2.sum(axis=0)
        dgap = dz2 @ W2.reshape(1, 16)  # (N, 16)
        da1 = np.broadcast_to(dgap[:, :, None, None], a1.shape) / (H * W)
        dz1 = da1 * (s1 * (1.0 + z1 * (1.0 - s1)))
        dz1_f = dz1.transpose(0, 2, 3, 1).reshape(-1, 16)
        dW1 = (dz1_f.T @ c1).reshape(W1.shape); db1 = dz1_f.sum(axis=0)
        da0 = col2im_3x3(dz1_f @ W1.reshape(16, -1), a0.shape)
        dz0 = da0 * (s0 * (1.0 + z0 * (1.0 - s0)))
        dz0_f = dz0.transpose(0, 2, 3, 1).reshape(-1, 16)
        dW0 = (dz0_f.T @ c0).reshape(W0.shape); db0 = dz0_f.sum(axis=0)
        step += 1
        for k, (p, g) in enumerate(zip(params, [dW0, db0, dW1, db1, dW2, db2])):
            m_a[k] = 0.9 * m_a[k] + 0.1 * g
            v_a[k] = 0.999 * v_a[k] + 0.001 * g * g
            p -= 4e-3 * (m_a[k] / (1 - 0.9**step)) / (np.sqrt(v_a[k] / (1 - 0.999**step)) + 1e-8)

# Validate in fp16
N, _, H, W = X_va.shape
c0 = im2col_3x3(X_va.astype(np.float16).astype(np.float32))
z0 = (c0 @ W0.astype(np.float16).astype(np.float32).reshape(16, -1).T + b0.astype(np.float16)).reshape(N, H, W, 16).transpose(0, 3, 1, 2)
a0, _ = silu(z0)
c1 = im2col_3x3(a0.astype(np.float16).astype(np.float32))
z1 = (c1 @ W1.astype(np.float16).astype(np.float32).reshape(16, -1).T + b1.astype(np.float16)).reshape(N, H, W, 16).transpose(0, 3, 1, 2)
a1, _ = silu(z1)
gap = a1.astype(np.float16).astype(np.float32).mean(axis=(2, 3))
pred = sigmoid(gap @ W2.astype(np.float16).astype(np.float32).reshape(1, 16).T + b2.astype(np.float16))
acc = float(np.mean((pred >= 0.5) == (Y_va >= 0.5)))
print(f"VAD held-out fp16 accuracy: {acc*100:.2f}% ({int(acc*len(Y_va))}/{len(Y_va)})")
assert acc > 0.95

(WDIR / "w0.bin").write_bytes(W0.astype(np.float16).tobytes())
(WDIR / "b0.bin").write_bytes(b0.astype(np.float16).tobytes())
(WDIR / "w1.bin").write_bytes(W1.astype(np.float16).tobytes())
(WDIR / "b1.bin").write_bytes(b1.astype(np.float16).tobytes())
(WDIR / "w2.bin").write_bytes(W2.astype(np.float16).tobytes())
(WDIR / "b2.bin").write_bytes(b2.astype(np.float16).tobytes())

spec = {
    "target": "h16",
    "placement": "auto",
    "inputs": [{"name": "x", "c": 1, "h": N_BANDS, "w": T_FRAMES}],
    "nodes": [
        {"id": "c0", "op": "conv3x3", "mode": "dense", "inputs": ["x"], "cout": 16, "stride": 1, "pad": "same",
         "weights": str(WDIR / "w0.bin"), "bias": str(WDIR / "b0.bin"), "act": "silu"},
        {"id": "c1", "op": "conv3x3", "mode": "dense", "inputs": ["c0"], "cout": 16, "stride": 1, "pad": "same",
         "weights": str(WDIR / "w1.bin"), "bias": str(WDIR / "b1.bin"), "act": "silu"},
        {"id": "gap", "op": "reduce", "reduce_op": "mean", "axes": "hw", "inputs": ["c1"]},
        {"id": "out", "op": "conv1x1", "inputs": ["gap"], "cout": 1,
         "weights": str(WDIR / "w2.bin"), "bias": str(WDIR / "b2.bin"), "act": "sigmoid"},
    ],
}
(OUT_ROOT / "graph.json").write_text(json.dumps(spec, indent=2))
cdir = OUT_ROOT / "compiled"
subprocess.run([VANE, "compile-graph", "--spec", str(OUT_ROOT / "graph.json"), "--out-dir", str(cdir)], check=True)
subprocess.run([VANE, "validate", "--hwx", str(cdir / "program.hwx"), "--sections", str(cdir), "--check-tasks"], check=True)
print(f"VANE H16 VAD compiled & verified at {cdir}")
