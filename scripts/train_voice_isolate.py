#!/usr/bin/env python3
"""Train a compact 2D spectral-masking CNN for voice isolation (speech formants +
fricatives vs laptop fan noise, AC hum, and keyboard clicks) and compile it to a
VANE-verified H16 ANE program."""
import json
import pathlib
import subprocess
import numpy as np
from scipy.signal import stft, istft

import os
REPO = pathlib.Path(__file__).resolve().parent.parent
VANE = os.environ.get("VANE_BIN", "vane")
OUT_ROOT = REPO / "models/voice-isolate"
WDIR = OUT_ROOT / "weights"
WDIR.mkdir(parents=True, exist_ok=True)

SR = 16000
N_FFT = 512
HOP = 256
N_BANDS = 64
T_FRAMES = 16

# Build deterministic 257 -> 64 triangular filterbank (and transpose reconstruction weights)
def make_filterbank(n_fft=N_FFT, sr=SR, n_bands=N_BANDS):
    n_bins = n_fft // 2 + 1
    freqs = np.linspace(0, sr / 2, n_bins)
    # Mel scale
    def hz2mel(f): return 2595.0 * np.log10(1.0 + f / 700.0)
    def mel2hz(m): return 700.0 * (10.0 ** (m / 2595.0) - 1.0)
    mels = np.linspace(hz2mel(50.0), hz2mel(sr / 2 - 100.0), n_bands + 2)
    hz = mel2hz(mels)
    fb = np.zeros((n_bands, n_bins), dtype=np.float32)
    for i in range(n_bands):
        lo, mid, hi = hz[i], hz[i + 1], hz[i + 2]
        up = (freqs - lo) / max(mid - lo, 1e-6)
        dn = (hi - freqs) / max(hi - mid, 1e-6)
        fb[i] = np.maximum(0.0, np.minimum(up, dn))
    # Ensure every bin has coverage
    col_sum = np.maximum(fb.sum(axis=0, keepdims=True), 1e-6)
    fb_inv = (fb / col_sum).T  # (n_bins, n_bands)
    fb_norm = fb / np.maximum(fb.sum(axis=1, keepdims=True), 1e-6)
    return fb_norm.astype(np.float32), fb_inv.astype(np.float32)

FB, FB_INV = make_filterbank()

def synth_speech(rng, n_samples):
    t = np.arange(n_samples, dtype=np.float32) / SR
    sig = np.zeros(n_samples, dtype=np.float32)
    # 3-5 syllables with voiced harmonics + formants + occasional unvoiced fricative
    pos = rng.integers(0, SR // 8)
    while pos < n_samples - SR // 10:
        dur = int(rng.uniform(0.12, 0.35) * SR)
        end = min(n_samples, pos + dur)
        tt = np.arange(end - pos, dtype=np.float32) / SR
        env = np.maximum(0.0, np.sin(np.pi * tt / max(tt[-1], 1e-3))) ** 0.7
        f0 = rng.uniform(95.0, 260.0)
        f0_contour = f0 * (1.0 + rng.uniform(-0.15, 0.15) * (tt / max(tt[-1], 1e-3)))
        phase = 2 * np.pi * np.cumsum(f0_contour) / SR
        # Formant centers
        f1 = rng.uniform(300, 800)
        f2 = rng.uniform(900, 2300)
        f3 = rng.uniform(2400, 3400)
        voiced = np.zeros_like(tt)
        for h in range(1, 22):
            fh = f0 * h
            if fh > 7500:
                break
            g = (np.exp(-0.5 * ((fh - f1) / 140) ** 2) +
                 0.7 * np.exp(-0.5 * ((fh - f2) / 220) ** 2) +
                 0.35 * np.exp(-0.5 * ((fh - f3) / 300) ** 2) + 0.05) / (h ** 0.6)
            voiced += g * np.sin(h * phase + rng.uniform(0, 2 * np.pi))
        sig[pos:end] += rng.uniform(0.4, 1.0) * env * voiced / (np.std(voiced) + 1e-6) * 0.25
        pos = end + int(rng.uniform(0.04, 0.22) * SR)
    return sig

def synth_noise(rng, n_samples):
    t = np.arange(n_samples, dtype=np.float32) / SR
    # Pink/brown fan noise via spectral shaping
    w = rng.normal(0, 1, n_samples).astype(np.float32)
    W = np.fft.rfft(w)
    f = np.fft.rfftfreq(n_samples, 1.0 / SR)
    slope = rng.uniform(0.4, 1.1)
    W *= 1.0 / np.maximum(f, 30.0) ** slope
    fan = np.fft.irfft(W, n=n_samples).astype(np.float32)
    fan = fan / (np.std(fan) + 1e-6) * rng.uniform(0.04, 0.20)
    # 50/60 Hz hum
    hum_f = rng.choice([50.0, 60.0])
    hum = rng.uniform(0.0, 0.05) * (np.sin(2 * np.pi * hum_f * t) + 0.5 * np.sin(4 * np.pi * hum_f * t))
    # Keyboard clicks (short high-frequency impulses)
    clicks = np.zeros(n_samples, dtype=np.float32)
    for _ in range(rng.integers(1, 6)):
        cpos = rng.integers(0, max(1, n_samples - 400))
        clen = rng.integers(80, 320)
        ct = np.arange(clen, dtype=np.float32) / SR
        clicks[cpos:cpos + clen] += rng.uniform(0.15, 0.45) * np.exp(-ct * 60.0) * rng.normal(0, 1, clen)
    return fan + hum + clicks

def extract_features(noisy_sig, clean_sig=None):
    _, _, Z = stft(noisy_sig, fs=SR, nperseg=N_FFT, noverlap=N_FFT - HOP, window="hann")
    mag = np.abs(Z).astype(np.float32)  # (257, T)
    band_mag = FB @ mag  # (64, T)
    log_mag = np.log1p(band_mag * 8.0) / 4.0
    # Local noise floor proxy: 20th percentile across time per band
    floor = np.percentile(log_mag, 20, axis=1, keepdims=True).astype(np.float32)
    snr_feat = log_mag - floor
    feats = np.stack([log_mag, snr_feat], axis=0)  # (2, 64, T)
    if clean_sig is None:
        return feats, Z
    _, _, Zc = stft(clean_sig, fs=SR, nperseg=N_FFT, noverlap=N_FFT - HOP, window="hann")
    cmag = FB @ np.abs(Zc).astype(np.float32)
    nmag = FB @ np.abs(Z - Zc).astype(np.float32)
    irm = (cmag ** 2) / (cmag ** 2 + nmag ** 2 + 1e-6)
    return feats, irm.astype(np.float32), Z

# Build training & validation dataset
rng = np.random.default_rng(1234)
X_list, Y_list = [], []
for _ in range(90):
    s = synth_speech(rng, SR * 2)
    n = synth_noise(rng, SR * 2)
    feats, irm, _ = extract_features(s + n, s)
    T = feats.shape[2]
    for start in range(0, T - T_FRAMES + 1, T_FRAMES // 2):
        X_list.append(feats[:, :, start:start + T_FRAMES])
        Y_list.append(irm[:, start:start + T_FRAMES][None, :, :])
X_all = np.stack(X_list, axis=0)  # (N, 2, 64, 16)
Y_all = np.stack(Y_list, axis=0)  # (N, 1, 64, 16)
print(f"Dataset: {X_all.shape[0]} windows of {X_all.shape[1:]}")

# Compact fast NumPy im2col CNN (3 layers: conv3x3(2->16, SiLU) -> conv3x3(16->16, SiLU) -> conv1x1(16->1, Sigmoid))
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

def silu(x):
    s = 1.0 / (1.0 + np.exp(-np.clip(x, -20, 20)))
    return x * s, s

def sigmoid(x):
    return 1.0 / (1.0 + np.exp(-np.clip(x, -20, 20)))

# Initialize weights (He init)
W0 = (rng.normal(0, np.sqrt(2.0 / (2 * 9)), (16, 2, 3, 3))).astype(np.float32)
b0 = np.zeros(16, dtype=np.float32)
W1 = (rng.normal(0, np.sqrt(2.0 / (16 * 9)), (16, 16, 3, 3))).astype(np.float32)
b1 = np.zeros(16, dtype=np.float32)
W2 = (rng.normal(0, np.sqrt(2.0 / 16), (1, 16, 1, 1))).astype(np.float32)
b2 = np.zeros(1, dtype=np.float32)

params = [W0, b0, W1, b1, W2, b2]
m_adam = [np.zeros_like(p) for p in params]
v_adam = [np.zeros_like(p) for p in params]

X_tr, Y_tr = X_all[:-80], Y_all[:-80]
X_va, Y_va = X_all[-80:], Y_all[-80:]

bs = 32
lr = 5e-3
step = 0
for epoch in range(18):
    perm = rng.permutation(len(X_tr))
    losses = []
    for i in range(0, len(X_tr) - bs + 1, bs):
        xb = X_tr[perm[i:i+bs]]
        yb = Y_tr[perm[i:i+bs]]
        N, _, H, W = xb.shape
        # Forward
        c0 = im2col_3x3(xb)
        z0 = (c0 @ W0.reshape(16, -1).T + b0).reshape(N, H, W, 16).transpose(0, 3, 1, 2)
        a0, s0 = silu(z0)
        c1 = im2col_3x3(a0)
        z1 = (c1 @ W1.reshape(16, -1).T + b1).reshape(N, H, W, 16).transpose(0, 3, 1, 2)
        a1, s1 = silu(z1)
        a1_flat = a1.transpose(0, 2, 3, 1).reshape(-1, 16)
        z2 = (a1_flat @ W2.reshape(1, 16).T + b2).reshape(N, H, W, 1).transpose(0, 3, 1, 2)
        pred = sigmoid(z2)
        # BCE loss
        eps = 1e-6
        loss = -np.mean(yb * np.log(pred + eps) + (1 - yb) * np.log(1 - pred + eps))
        losses.append(loss)
        # Backward
        dz2 = (pred - yb) / (N * H * W)
        dz2_f = dz2.transpose(0, 2, 3, 1).reshape(-1, 1)
        dW2 = (dz2_f.T @ a1_flat).reshape(W2.shape)
        db2 = dz2_f.sum(axis=0)
        da1 = (dz2_f @ W2.reshape(1, 16)).reshape(N, H, W, 16).transpose(0, 3, 1, 2)
        dz1 = da1 * (s1 * (1.0 + z1 * (1.0 - s1)))
        dz1_f = dz1.transpose(0, 2, 3, 1).reshape(-1, 16)
        dW1 = (dz1_f.T @ c1).reshape(W1.shape)
        db1 = dz1_f.sum(axis=0)
        dc1 = dz1_f @ W1.reshape(16, -1)
        da0 = col2im_3x3(dc1, a0.shape)
        dz0 = da0 * (s0 * (1.0 + z0 * (1.0 - s0)))
        dz0_f = dz0.transpose(0, 2, 3, 1).reshape(-1, 16)
        dW0 = (dz0_f.T @ c0).reshape(W0.shape)
        db0 = dz0_f.sum(axis=0)
        grads = [dW0, db0, dW1, db1, dW2, db2]
        step += 1
        for k, (p, g) in enumerate(zip(params, grads)):
            m_adam[k] = 0.9 * m_adam[k] + 0.1 * g
            v_adam[k] = 0.999 * v_adam[k] + 0.001 * (g * g)
            mh = m_adam[k] / (1 - 0.9 ** step)
            vh = v_adam[k] / (1 - 0.999 ** step)
            p -= lr * mh / (np.sqrt(vh) + 1e-8)
    if (epoch + 1) % 6 == 0:
        print(f"epoch {epoch+1:2d}: train_bce={np.mean(losses):.4f}")

# Evaluate held-out SNR improvement on 5 unseen noisy speech clips!
def run_net_fp16(x):
    N, _, H, W = x.shape
    c0 = im2col_3x3(x.astype(np.float16).astype(np.float32))
    z0 = (c0 @ W0.astype(np.float16).astype(np.float32).reshape(16, -1).T + b0.astype(np.float16)).reshape(N, H, W, 16).transpose(0, 3, 1, 2)
    a0, _ = silu(z0)
    c1 = im2col_3x3(a0.astype(np.float16).astype(np.float32))
    z1 = (c1 @ W1.astype(np.float16).astype(np.float32).reshape(16, -1).T + b1.astype(np.float16)).reshape(N, H, W, 16).transpose(0, 3, 1, 2)
    a1, _ = silu(z1)
    a1_f = a1.astype(np.float16).astype(np.float32).transpose(0, 2, 3, 1).reshape(-1, 16)
    z2 = (a1_f @ W2.astype(np.float16).astype(np.float32).reshape(1, 16).T + b2.astype(np.float16)).reshape(N, H, W, 1).transpose(0, 3, 1, 2)
    return sigmoid(z2)

snr_gains = []
for t_i in range(5):
    clean = synth_speech(rng, SR * 3)
    noise = synth_noise(rng, SR * 3)
    noisy = clean + noise
    feats, Z = extract_features(noisy)
    T = feats.shape[2]
    mask_band = np.zeros((N_BANDS, T), dtype=np.float32)
    for st in range(0, T, T_FRAMES):
        chunk = feats[:, :, st:st + T_FRAMES]
        pad_t = T_FRAMES - chunk.shape[2]
        if pad_t > 0:
            chunk = np.pad(chunk, ((0, 0), (0, 0), (0, pad_t)), mode="edge")
        m = run_net_fp16(chunk[None])[0, 0]
        mask_band[:, st:st + T_FRAMES - pad_t] = m[:, :T_FRAMES - pad_t]
    mask_bin = np.clip(FB_INV @ mask_band, 0.04, 1.0)
    _, est = istft(Z * mask_bin, fs=SR, nperseg=N_FFT, noverlap=N_FFT - HOP, window="hann")
    est = est[:len(clean)]
    snr_in = 10 * np.log10(np.sum(clean ** 2) / (np.sum((noisy - clean) ** 2) + 1e-9))
    snr_out = 10 * np.log10(np.sum(clean ** 2) / (np.sum((est - clean) ** 2) + 1e-9))
    snr_gains.append(snr_out - snr_in)
    print(f"val clip {t_i}: SNR {snr_in:+.2f} dB -> {snr_out:+.2f} dB (gain {snr_out - snr_in:+.2f} dB)")
print(f"Mean held-out SNR gain: {np.mean(snr_gains):+.2f} dB")
assert np.mean(snr_gains) > 5.0, "Expected strong SNR gain!"

# Save fp16 weights & compile with VANE for H16 (2x64x16 -> 1x64x16)
(WDIR / "w0.bin").write_bytes(W0.astype(np.float16).tobytes())
(WDIR / "b0.bin").write_bytes(b0.astype(np.float16).tobytes())
(WDIR / "w1.bin").write_bytes(W1.astype(np.float16).tobytes())
(WDIR / "b1.bin").write_bytes(b1.astype(np.float16).tobytes())
(WDIR / "w2.bin").write_bytes(W2.astype(np.float16).tobytes())
(WDIR / "b2.bin").write_bytes(b2.astype(np.float16).tobytes())

spec = {
    "target": "h16",
    "placement": "auto",
    "inputs": [{"name": "x", "c": 2, "h": N_BANDS, "w": T_FRAMES}],
    "nodes": [
        {"id": "c0", "op": "conv3x3", "mode": "dense", "inputs": ["x"], "cout": 16, "stride": 1, "pad": "same",
         "weights": str(WDIR / "w0.bin"), "bias": str(WDIR / "b0.bin"), "act": "silu"},
        {"id": "c1", "op": "conv3x3", "mode": "dense", "inputs": ["c0"], "cout": 16, "stride": 1, "pad": "same",
         "weights": str(WDIR / "w1.bin"), "bias": str(WDIR / "b1.bin"), "act": "silu"},
        {"id": "c2", "op": "conv1x1", "inputs": ["c1"], "cout": 1,
         "weights": str(WDIR / "w2.bin"), "bias": str(WDIR / "b2.bin"), "act": "sigmoid"},
    ],
}
spec_path = OUT_ROOT / "graph.json"
spec_path.write_text(json.dumps(spec, indent=2))
compiled_dir = OUT_ROOT / "compiled"
subprocess.run([VANE, "compile-graph", "--spec", str(spec_path), "--out-dir", str(compiled_dir)], check=True)
subprocess.run([VANE, "validate", "--hwx", str(compiled_dir / "program.hwx"), "--sections", str(compiled_dir), "--check-tasks"], check=True)
print(f"VANE H16 voice-isolate compiled & verified at {compiled_dir}")
