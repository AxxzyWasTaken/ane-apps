#!/usr/bin/env python3
"""Compile openai/whisper-tiny.en encoder projections to VANE-verified H16 ANE .hwx
and pack compact fp16/f32 decoder & stem weights for /usr/local/bin/ane-whisper.

Architecture of openai/whisper-tiny.en:
  - Mel spectrogram: [80, 3000] (30 s @ 100 Hz, OpenAI Slaney mel filterbank)
  - Stem: conv1 (80->384 k=3 p=1 GELU), conv2 (384->384 k=3 s=2 p=1 GELU) + pos_emb [1500, 384]
  - 4 Encoder layers (d=384, heads=6, head_dim=64, ffn=1536, GELU, Pre-LN):
      For each layer l in 0..3, reshape [1500, 384] -> NCHW [1, 384, 30, 50]:
        1) qkv_l.hwx:  Conv1x1(384 -> 1152, bias=[q_b, 0, v_b])   [H16 ANE]
        2) out_l.hwx:  Conv1x1(384 -> 384, bias=out_b)           [H16 ANE]
        3) ffn_l.hwx:  Conv1x1(384 -> 1536) + GELU + Conv1x1(1536 -> 384) [H16 ANE]
  - 4 Decoder layers (d=384, heads=6, ffn=1536, GELU, Pre-LN, vocab=51864)
"""

import json
import os
import struct
import subprocess
import urllib.request
import numpy as np

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
VANE = os.environ.get("VANE_BIN", "vane")
CACHE_DIR = os.path.join(REPO, "models", "whisper-tiny-en", "src")
OUT_DIR = os.path.join(REPO, "models", "whisper-tiny-en", "ane-h16")
HF_BASE = "https://huggingface.co/openai/whisper-tiny.en/resolve/main"

os.makedirs(CACHE_DIR, exist_ok=True)
os.makedirs(OUT_DIR, exist_ok=True)


def download_files():
    for fname in ["model.safetensors", "vocab.json", "merges.txt", "added_tokens.json", "config.json"]:
        dst = os.path.join(CACHE_DIR, fname)
        if not os.path.exists(dst) or os.path.getsize(dst) == 0:
            print(f"Downloading {fname}...", flush=True)
            subprocess.run(["curl", "-fsSL", "--retry", "3", f"{HF_BASE}/{fname}", "-o", dst + ".tmp"], check=True)
            os.replace(dst + ".tmp", dst)


def load_safetensors(path):
    with open(path, "rb") as f:
        hdr_len = struct.unpack("<Q", f.read(8))[0]
        hdr = json.loads(f.read(hdr_len).decode("utf-8"))
        data_start = 8 + hdr_len
        tensors = {}
        for k, meta in hdr.items():
            if k == "__metadata__":
                continue
            dt = meta["dtype"]
            shape = meta["shape"]
            b0, b1 = meta["data_offsets"]
            f.seek(data_start + b0)
            raw = f.read(b1 - b0)
            np_dt = {"F32": np.float32, "F16": np.float16, "BF16": np.uint16}[dt]
            arr = np.frombuffer(raw, dtype=np_dt).reshape(shape)
            if dt == "BF16":
                u32 = arr.astype(np.uint32) << 16
                arr = u32.view(np.float32)
            else:
                arr = arr.astype(np.float32)
            tensors[k] = arr
    return tensors


def compile_conv1x1(name, w_oi, b_o, H=30, W=50):
    """Compile Conv1x1(Cin -> Cout, bias) on [1, Cin, H, W] via VANE."""
    out_d = os.path.join(OUT_DIR, name)
    os.makedirs(out_d, exist_ok=True)
    w_path = os.path.join(out_d, "_w.bin")
    b_path = os.path.join(out_d, "_b.bin")
    cout, cin = w_oi.shape
    w_oi.astype(np.float16).tofile(w_path)
    b_o.astype(np.float16).tofile(b_path)
    cmd = [
        VANE, "compile-conv1x1", "--target", "h16",
        "--h", str(H), "--w", str(W), "--cin", str(cin), "--cout", str(cout),
        "--weights", w_path, "--bias", b_path, "--out-dir", out_d,
    ]
    subprocess.run(cmd, check=True)
    subprocess.run([VANE, "validate", "--hwx", os.path.join(out_d, "program.hwx"), "--check-tasks"], check=True)
    os.remove(w_path)
    os.remove(b_path)


def compile_ffn_graph(name, w1_oi, b1_o, w2_oi, b2_o, H=30, W=50):
    """Compile fused 2-layer FFN graph: Conv1x1(384->1536)+GELU -> Conv1x1(1536->384) via VANE."""
    out_d = os.path.join(OUT_DIR, name)
    os.makedirs(out_d, exist_ok=True)
    w1_p = os.path.join(out_d, "_w1.bin")
    b1_p = os.path.join(out_d, "_b1.bin")
    w2_p = os.path.join(out_d, "_w2.bin")
    b2_p = os.path.join(out_d, "_b2.bin")
    w1_oi.astype(np.float16).tofile(w1_p)
    b1_o.astype(np.float16).tofile(b1_p)
    w2_oi.astype(np.float16).tofile(w2_p)
    b2_o.astype(np.float16).tofile(b2_p)

    spec = {
        "target": "h16",
        "placement": "auto",
        "inputs": [{"name": "x", "c": 384, "h": H, "w": W}],
        "nodes": [
            {
                "id": "fc1",
                "op": "conv1x1",
                "inputs": ["x"],
                "cout": 1536,
                "weights": w1_p,
                "bias": b1_p,
                "act": "gelu",
            },
            {
                "id": "fc2",
                "op": "conv1x1",
                "inputs": ["fc1"],
                "cout": 384,
                "weights": w2_p,
                "bias": b2_p,
            },
        ],
    }
    spec_p = os.path.join(out_d, "_spec.json")
    with open(spec_p, "w") as f:
        json.dump(spec, f)
    subprocess.run([VANE, "compile-graph", "--spec", spec_p, "--strip-height", "auto", "--out-dir", out_d], check=True)
    subprocess.run([VANE, "validate", "--hwx", os.path.join(out_d, "program.hwx"), "--check-tasks"], check=True)
    for p in (w1_p, b1_p, w2_p, b2_p, spec_p):
        os.remove(p)


def build_mel_filters(sr=16000, n_fft=400, n_mels=80):
    """Exact OpenAI Whisper Slaney-scale 80-bin mel filterbank (matches librosa.filters.mel)."""
    fmin, fmax = 0.0, sr / 2.0
    fftfreqs = np.linspace(0, sr / 2.0, n_fft // 2 + 1, dtype=np.float64)

    def hz_to_mel(f):
        f_sp = 200.0 / 3.0
        min_log_hz = 1000.0
        min_log_mel = min_log_hz / f_sp
        logstep = np.log(6.4) / 27.0
        f = np.asarray(f, dtype=np.float64)
        return np.where(f >= min_log_hz, min_log_mel + np.log(np.maximum(f, 1e-12) / min_log_hz) / logstep, f / f_sp)

    def mel_to_hz(m):
        f_sp = 200.0 / 3.0
        min_log_hz = 1000.0
        min_log_mel = min_log_hz / f_sp
        logstep = np.log(6.4) / 27.0
        m = np.asarray(m, dtype=np.float64)
        return np.where(m >= min_log_mel, min_log_hz * np.exp(logstep * (m - min_log_mel)), f_sp * m)

    mels = np.linspace(hz_to_mel(fmin), hz_to_mel(fmax), n_mels + 2)
    mel_f = mel_to_hz(mels)
    fdiff = np.diff(mel_f)
    ramps = mel_f[:, None] - fftfreqs[None, :]
    weights = np.zeros((n_mels, n_fft // 2 + 1), dtype=np.float64)
    for i in range(n_mels):
        lower = -ramps[i] / fdiff[i]
        upper = ramps[i + 2] / fdiff[i + 1]
        weights[i] = np.maximum(0.0, np.minimum(lower, upper))
    enorm = 2.0 / (mel_f[2:n_mels + 2] - mel_f[:n_mels])
    weights *= enorm[:, None]
    return weights.astype(np.float32)


def pack_weights_bin(tensors, path):
    """Write a simple tagged binary file of named tensors (f16 for matrices, f32 for norms/biases/mel)."""
    items = []

    def add(name, arr, as_f16=False):
        a = np.ascontiguousarray(arr, dtype=np.float16 if as_f16 else np.float32)
        items.append((name, 1 if as_f16 else 0, a.shape, a.tobytes()))

    add("mel_filters", build_mel_filters(), as_f16=False)

    # Encoder stem + norms + pos_emb
    add("enc.conv1.w", tensors["model.encoder.conv1.weight"], as_f16=False)
    add("enc.conv1.b", tensors["model.encoder.conv1.bias"], as_f16=False)
    add("enc.conv2.w", tensors["model.encoder.conv2.weight"], as_f16=False)
    add("enc.conv2.b", tensors["model.encoder.conv2.bias"], as_f16=False)
    add("enc.pos", tensors["model.encoder.embed_positions.weight"], as_f16=False)
    add("enc.ln.w", tensors["model.encoder.layer_norm.weight"], as_f16=False)
    add("enc.ln.b", tensors["model.encoder.layer_norm.bias"], as_f16=False)
    for l in range(4):
        p = f"model.encoder.layers.{l}"
        add(f"enc.{l}.ln1.w", tensors[f"{p}.self_attn_layer_norm.weight"])
        add(f"enc.{l}.ln1.b", tensors[f"{p}.self_attn_layer_norm.bias"])
        add(f"enc.{l}.ln2.w", tensors[f"{p}.final_layer_norm.weight"])
        add(f"enc.{l}.ln2.b", tensors[f"{p}.final_layer_norm.bias"])

    # Decoder embeddings + 4 layers + final LN
    add("dec.tok", tensors["model.decoder.embed_tokens.weight"], as_f16=True)
    add("dec.pos", tensors["model.decoder.embed_positions.weight"], as_f16=False)
    add("dec.ln.w", tensors["model.decoder.layer_norm.weight"], as_f16=False)
    add("dec.ln.b", tensors["model.decoder.layer_norm.bias"], as_f16=False)
    for l in range(4):
        p = f"model.decoder.layers.{l}"
        add(f"dec.{l}.ln1.w", tensors[f"{p}.self_attn_layer_norm.weight"])
        add(f"dec.{l}.ln1.b", tensors[f"{p}.self_attn_layer_norm.bias"])
        add(f"dec.{l}.sa.q.w", tensors[f"{p}.self_attn.q_proj.weight"], as_f16=True)
        add(f"dec.{l}.sa.q.b", tensors[f"{p}.self_attn.q_proj.bias"])
        add(f"dec.{l}.sa.k.w", tensors[f"{p}.self_attn.k_proj.weight"], as_f16=True)
        add(f"dec.{l}.sa.v.w", tensors[f"{p}.self_attn.v_proj.weight"], as_f16=True)
        add(f"dec.{l}.sa.v.b", tensors[f"{p}.self_attn.v_proj.bias"])
        add(f"dec.{l}.sa.o.w", tensors[f"{p}.self_attn.out_proj.weight"], as_f16=True)
        add(f"dec.{l}.sa.o.b", tensors[f"{p}.self_attn.out_proj.bias"])

        add(f"dec.{l}.ln2.w", tensors[f"{p}.encoder_attn_layer_norm.weight"])
        add(f"dec.{l}.ln2.b", tensors[f"{p}.encoder_attn_layer_norm.bias"])
        add(f"dec.{l}.ca.q.w", tensors[f"{p}.encoder_attn.q_proj.weight"], as_f16=True)
        add(f"dec.{l}.ca.q.b", tensors[f"{p}.encoder_attn.q_proj.bias"])
        add(f"dec.{l}.ca.k.w", tensors[f"{p}.encoder_attn.k_proj.weight"], as_f16=True)
        add(f"dec.{l}.ca.v.w", tensors[f"{p}.encoder_attn.v_proj.weight"], as_f16=True)
        add(f"dec.{l}.ca.v.b", tensors[f"{p}.encoder_attn.v_proj.bias"])
        add(f"dec.{l}.ca.o.w", tensors[f"{p}.encoder_attn.out_proj.weight"], as_f16=True)
        add(f"dec.{l}.ca.o.b", tensors[f"{p}.encoder_attn.out_proj.bias"])

        add(f"dec.{l}.ln3.w", tensors[f"{p}.final_layer_norm.weight"])
        add(f"dec.{l}.ln3.b", tensors[f"{p}.final_layer_norm.bias"])
        add(f"dec.{l}.fc1.w", tensors[f"{p}.fc1.weight"], as_f16=True)
        add(f"dec.{l}.fc1.b", tensors[f"{p}.fc1.bias"])
        add(f"dec.{l}.fc2.w", tensors[f"{p}.fc2.weight"], as_f16=True)
        add(f"dec.{l}.fc2.b", tensors[f"{p}.fc2.bias"])

    with open(path, "wb") as f:
        f.write(b"WHSP01\x00\x00")
        f.write(struct.pack("<I", len(items)))
        for name, dtype_code, shape, raw in items:
            nb = name.encode("utf-8")
            f.write(struct.pack("<HBB", len(nb), dtype_code, len(shape)))
            f.write(nb)
            for d in shape:
                f.write(struct.pack("<I", d))
            f.write(struct.pack("<Q", len(raw)))
            f.write(raw)
    print(f"Wrote {path} ({os.path.getsize(path) / 1e6:.2f} MB, {len(items)} tensors)")


def build_vocab_table(out_path):
    """Build compact token_id -> raw UTF-8 byte sequence JSON for GPT-2 byte-level BPE decoding."""
    vocab = json.load(open(os.path.join(CACHE_DIR, "vocab.json"), "r", encoding="utf-8"))
    added = json.load(open(os.path.join(CACHE_DIR, "added_tokens.json"), "r", encoding="utf-8"))

    # Exact GPT-2 bytes_to_unicode inverse map
    bs = list(range(ord("!"), ord("~") + 1)) + list(range(ord("¡"), ord("¬") + 1)) + list(range(ord("®"), ord("ÿ") + 1))
    cs = bs[:]
    n = 0
    for b in range(256):
        if b not in bs:
            bs.append(b)
            cs.append(256 + n)
            n += 1
    u2b = {chr(c): b for b, c in zip(bs, cs)}

    max_id = max(max(vocab.values()), max(added.values()))
    tokens = [""] * (max_id + 1)
    for tok_str, tid in vocab.items():
        raw = bytes(u2b[ch] for ch in tok_str)
        tokens[tid] = raw.hex()
    # Special tokens have empty decoded text (marked with prefix "!")
    for tok_str, tid in added.items():
        tokens[tid] = "!" + tok_str
    with open(out_path, "w", encoding="utf-8") as f:
        json.dump(tokens, f)
    print(f"Wrote {out_path} ({len(tokens)} tokens)")


def main():
    download_files()
    tensors = load_safetensors(os.path.join(CACHE_DIR, "model.safetensors"))
    print(f"Loaded {len(tensors)} Whisper-tiny.en tensors", flush=True)

    # Compile all 4 encoder layers' heavy projections to VANE-verified H16 ANE .hwx
    for l in range(4):
        p = f"model.encoder.layers.{l}"
        wq = tensors[f"{p}.self_attn.q_proj.weight"]
        bq = tensors[f"{p}.self_attn.q_proj.bias"]
        wk = tensors[f"{p}.self_attn.k_proj.weight"]
        bk = np.zeros(384, dtype=np.float32)
        wv = tensors[f"{p}.self_attn.v_proj.weight"]
        bv = tensors[f"{p}.self_attn.v_proj.bias"]
        wqkv = np.concatenate([wq, wk, wv], axis=0)  # [1152, 384]
        bqkv = np.concatenate([bq, bk, bv], axis=0)  # [1152]
        print(f"Compiling encoder layer {l} QKV (384->1152) on H16 ANE...", flush=True)
        compile_conv1x1(f"enc_l{l}_qkv", wqkv, bqkv)

        wo = tensors[f"{p}.self_attn.out_proj.weight"]
        bo = tensors[f"{p}.self_attn.out_proj.bias"]
        print(f"Compiling encoder layer {l} Out (384->384) on H16 ANE...", flush=True)
        compile_conv1x1(f"enc_l{l}_out", wo, bo)

        w1 = tensors[f"{p}.fc1.weight"]
        b1 = tensors[f"{p}.fc1.bias"]
        w2 = tensors[f"{p}.fc2.weight"]
        b2 = tensors[f"{p}.fc2.bias"]
        print(f"Compiling encoder layer {l} FFN (384->1536 GELU ->384) on H16 ANE...", flush=True)
        compile_ffn_graph(f"enc_l{l}_ffn", w1, b1, w2, b2)

    pack_weights_bin(tensors, os.path.join(OUT_DIR, "weights.bin"))
    build_vocab_table(os.path.join(OUT_DIR, "vocab_hex.json"))
    print("WHISPER_TINY_EN_ANE_BUILD_COMPLETE", flush=True)


if __name__ == "__main__":
    main()
