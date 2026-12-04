#!/usr/bin/env python3
"""Export sentence-transformers/all-MiniLM-L6-v2 (Apache-2.0) Transformer layers
from model.safetensors into clean ONNX graphs and compile all 6 layers to
VANE-verified H16 ANE programs."""
import json
import pathlib
import struct
import subprocess
import numpy as np

import os
REPO = pathlib.Path(__file__).resolve().parent.parent
VANE = os.environ.get("VANE_BIN", "vane")
ROOT = REPO / "models/minilm"
SF_PATH = ROOT / "model.safetensors"
OUT_ROOT = ROOT / "ane-h16-s32"
OUT_ROOT.mkdir(parents=True, exist_ok=True)

SEQ = 32
DIM = 384
HEADS = 12
HDIM = DIM // HEADS  # 32
FFN = 1536

# --- Minimal SafeTensors reader (zero external deps) ---
def load_safetensors(path: pathlib.Path):
    raw = path.read_bytes()
    hdr_len = struct.unpack("<Q", raw[:8])[0]
    hdr = json.loads(raw[8:8 + hdr_len])
    base = 8 + hdr_len
    tensors = {}
    dt_map = {"F32": np.float32, "F16": np.float16, "I64": np.int64}
    for k, meta in hdr.items():
        if k == "__metadata__":
            continue
        s, e = meta["data_offsets"]
        arr = np.frombuffer(raw[base + s:base + e], dtype=dt_map[meta["dtype"]]).reshape(meta["shape"]).copy()
        tensors[k] = arr
    return tensors

# --- Minimal ONNX protobuf writer (opset 17) ---
def pb_varint(v: int) -> bytes:
    if v < 0:
        v &= (1 << 64) - 1
    out = bytearray()
    while True:
        b = v & 0x7f
        v >>= 7
        if v:
            out.append(b | 0x80)
        else:
            out.append(b)
            break
    return bytes(out)

def pb_tag(field: int, wt: int) -> bytes:
    return pb_varint((field << 3) | wt)

def pb_bytes(field: int, b: bytes) -> bytes:
    return pb_tag(field, 2) + pb_varint(len(b)) + b

def pb_str(field: int, s: str) -> bytes:
    return pb_bytes(field, s.encode("utf-8"))

def pb_int(field: int, v: int) -> bytes:
    return pb_tag(field, 0) + pb_varint(v)

def pb_float(field: int, v: float) -> bytes:
    return pb_tag(field, 5) + struct.pack("<f", v)

def pb_vi(name: str, dims, elem_type=1) -> bytes:
    # ValueInfoProto: name(1), type(2)->TypeProto.tensor_type(1)->elem_type(1), shape(2)->dim(1)->dim_value(1)
    sh = b"".join(pb_bytes(1, pb_int(1, d)) for d in dims)
    tt = pb_int(1, elem_type) + pb_bytes(2, sh)
    tp = pb_bytes(1, tt)
    return pb_str(1, name) + pb_bytes(2, tp)

def pb_tensor_f32(name: str, arr: np.ndarray) -> bytes:
    a = np.ascontiguousarray(arr, dtype=np.float32)
    out = b"".join(pb_int(1, d) for d in a.shape)
    out += pb_int(2, 1)  # FLOAT
    out += pb_str(8, name)
    out += pb_bytes(9, a.tobytes())
    return out

def pb_tensor_f16(name: str, arr: np.ndarray) -> bytes:
    a = np.ascontiguousarray(arr, dtype=np.float16)
    out = b"".join(pb_int(1, d) for d in a.shape)
    out += pb_int(2, 10)  # FLOAT16
    out += pb_str(8, name)
    out += pb_bytes(9, a.tobytes())
    return out

def pb_tensor_i64(name: str, vals) -> bytes:
    a = np.array(vals, dtype=np.int64)
    out = b"".join(pb_int(1, d) for d in a.shape)
    out += pb_int(2, 7)  # INT64
    out += pb_str(8, name)
    out += pb_bytes(9, a.tobytes())
    return out

def pb_attr_int(name: str, v: int) -> bytes:
    return pb_str(1, name) + pb_int(3, v) + pb_int(20, 2)

def pb_attr_float(name: str, v: float) -> bytes:
    return pb_str(1, name) + pb_float(2, v) + pb_int(20, 1)

def pb_attr_ints(name: str, vals) -> bytes:
    return pb_str(1, name) + b"".join(pb_int(8, v) for v in vals) + pb_int(20, 7)

def pb_node(op: str, name: str, ins, outs, attrs=()) -> bytes:
    b = b"".join(pb_str(1, x) for x in ins)
    b += b"".join(pb_str(2, x) for x in outs)
    b += pb_str(3, name)
    b += pb_str(4, op)
    b += b"".join(pb_bytes(5, a) for a in attrs)
    return b

def pb_model(name: str, inputs, outputs, inits, nodes, opset=17) -> bytes:
    g = b"".join(pb_bytes(1, n) for n in nodes)
    g += pb_str(2, name)
    g += b"".join(pb_bytes(5, t) for t in inits)
    g += b"".join(pb_bytes(11, x) for x in inputs)
    g += b"".join(pb_bytes(12, x) for x in outputs)
    opset_imp = pb_int(2, opset)
    return pb_int(1, 8) + pb_bytes(7, g) + pb_bytes(8, opset_imp)

print("Loading all-MiniLM-L6-v2 model.safetensors...")
T = load_safetensors(SF_PATH)

# 1. Export compact host embedding tables (fp16 word_embeddings + fp32 pos/type/LN)
emb_dir = OUT_ROOT / "embed"
emb_dir.mkdir(exist_ok=True)
word_emb = T["embeddings.word_embeddings.weight"].astype(np.float16)  # (30522, 384)
pos_emb = T["embeddings.position_embeddings.weight"][:SEQ].astype(np.float32)  # (64, 384)
tok_type0 = T["embeddings.token_type_embeddings.weight"][0].astype(np.float32)  # (384,)
pos_plus_type = (pos_emb + tok_type0[None, :]).astype(np.float32)
ln_w = T["embeddings.LayerNorm.weight"].astype(np.float32)
ln_b = T["embeddings.LayerNorm.bias"].astype(np.float32)
(emb_dir / "word_emb_f16.bin").write_bytes(word_emb.tobytes())
(emb_dir / "pos_type_f32.bin").write_bytes(pos_plus_type.tobytes())
(emb_dir / "ln_w_f32.bin").write_bytes(ln_w.tobytes())
(emb_dir / "ln_b_f32.bin").write_bytes(ln_b.tobytes())
print(f"Exported host embedding tables: word_emb={word_emb.shape} ({word_emb.nbytes/1e6:.1f} MB)")

# 2. Build & compile each of the 6 BERT/MiniLM Post-LN Transformer encoder layers
# Layout: x is [1, C=384, H=1, W=64] (channel-first, so 1x1 Conv does exact linear projection!)
# For Post-LN along hidden dim C=384: Transpose [0,2,3,1] -> [1, 1, 64, 384] -> LayerNorm(axis=-1) -> Transpose [0,3,1,2] -> [1, 384, 1, 64]
#Wait: check if VANE supports 4D Transpose [0,2,3,1] and [0,3,1,2]! Let's test Layer 0 right now!
def build_layer_onnx(layer_idx: int) -> bytes:
    p = f"encoder.layer.{layer_idx}"
    def w4(k): return T[k][:, :, None, None]  # (Cout, Cin, 1, 1)
    def dw_aff(g_arr):
        w = np.zeros((DIM, 1, 3, 3), dtype=np.float32)
        w[:, 0, 1, 1] = g_arr
        return w
    inits = [
        pb_tensor_f16("wq", w4(f"{p}.attention.self.query.weight")),
        pb_tensor_f16("bq", T[f"{p}.attention.self.query.bias"]),
        pb_tensor_f16("wk", w4(f"{p}.attention.self.key.weight")),
        pb_tensor_f16("bk", T[f"{p}.attention.self.key.bias"]),
        pb_tensor_f16("wv", w4(f"{p}.attention.self.value.weight")),
        pb_tensor_f16("bv", T[f"{p}.attention.self.value.bias"]),
        pb_tensor_f16("wo", w4(f"{p}.attention.output.dense.weight")),
        pb_tensor_f16("bo", T[f"{p}.attention.output.dense.bias"]),
        pb_tensor_f16("ln1_gw", dw_aff(T[f"{p}.attention.output.LayerNorm.weight"])),
        pb_tensor_f16("ln1_b", T[f"{p}.attention.output.LayerNorm.bias"]),
        pb_tensor_f16("w_up", w4(f"{p}.intermediate.dense.weight")),
        pb_tensor_f16("b_up", T[f"{p}.intermediate.dense.bias"]),
        pb_tensor_f16("w_dn", w4(f"{p}.output.dense.weight")),
        pb_tensor_f16("b_dn", T[f"{p}.output.dense.bias"]),
        pb_tensor_f16("ln2_gw", dw_aff(T[f"{p}.output.LayerNorm.weight"])),
        pb_tensor_f16("ln2_b", T[f"{p}.output.LayerNorm.bias"]),
        pb_tensor_i64("sh_heads", [1, HEADS, HDIM, SEQ]),
        pb_tensor_i64("sh_flat", [1, DIM, 1, SEQ]),
        pb_tensor_f32("sqrt_d", np.array(np.sqrt(float(HDIM)), dtype=np.float32)),
        pb_tensor_f32("ln_scale_in", np.array(0.0625, dtype=np.float32)),
        pb_tensor_f32("ln_eps", np.array(1e-5, dtype=np.float32)),
        pb_tensor_f32("neg_half", np.array(-0.5, dtype=np.float32)),
    ]
    def chan_ln(prefix, inp, gw_name, b_name, out):
        # Pre-scale diff by 1/16 before squaring so BERT outlier activations (|x| > 200)
        # never overflow fp16 (max 65504) during diff^2 or channel-sum variance!
        return [
            pb_node("ReduceMean", f"{prefix}_mean", [inp], [f"{prefix}_mu"],
                    [pb_attr_ints("axes", [1]), pb_attr_int("keepdims", 1)]),
            pb_node("Sub", f"{prefix}_sub", [inp, f"{prefix}_mu"], [f"{prefix}_diff0"]),
            pb_node("Mul", f"{prefix}_sc0", [f"{prefix}_diff0", "ln_scale_in"], [f"{prefix}_diff"]),
            pb_node("Mul", f"{prefix}_sq", [f"{prefix}_diff", f"{prefix}_diff"], [f"{prefix}_sqv"]),
            pb_node("ReduceMean", f"{prefix}_var", [f"{prefix}_sqv"], [f"{prefix}_v"],
                    [pb_attr_ints("axes", [1]), pb_attr_int("keepdims", 1)]),
            pb_node("Add", f"{prefix}_ve", [f"{prefix}_v", "ln_eps"], [f"{prefix}_veps"]),
            pb_node("Pow", f"{prefix}_is", [f"{prefix}_veps", "neg_half"], [f"{prefix}_invstd"]),
            pb_node("Mul", f"{prefix}_norm", [f"{prefix}_diff", f"{prefix}_invstd"], [f"{prefix}_n"]),
            pb_node("Conv", f"{prefix}_aff", [f"{prefix}_n", gw_name, b_name], [out],
                    [pb_attr_int("group", DIM), pb_attr_ints("pads", [1, 1, 1, 1])]),
        ]
    nodes = [
        # Q, K, V projections: [1, 384, 1, 32]
        pb_node("Conv", "q_proj", ["x", "wq", "bq"], ["q0"]),
        pb_node("Conv", "k_proj", ["x", "wk", "bk"], ["k0"]),
        pb_node("Conv", "v_proj", ["x", "wv", "bv"], ["v0"]),
        # Split heads: [1, 12, 32, 32]
        pb_node("Reshape", "q_rs", ["q0", "sh_heads"], ["q1"]),
        pb_node("Reshape", "k_rs", ["k0", "sh_heads"], ["k1"]),
        pb_node("Reshape", "v_rs", ["v0", "sh_heads"], ["v1"]),
        # Q, V -> [1, 12, 32, 32]; K stays [1, 12, 32, 32]
        pb_node("Transpose", "q_tr", ["q1"], ["q2"], [pb_attr_ints("perm", [0, 1, 3, 2])]),
        pb_node("Transpose", "v_tr", ["v1"], ["v2"], [pb_attr_ints("perm", [0, 1, 3, 2])]),
        # SDPA: Q[1,12,32,32] @ K[1,12,32,32] -> [1,12,32,32]
        pb_node("MatMul", "qk", ["q2", "k1"], ["sc0"]),
        pb_node("Div", "sc_div", ["sc0", "sqrt_d"], ["sc1"]),
        # Add additive attention mask [1, 1, 1, 32] (0 for real tokens, -1000 for pad tokens)
        pb_node("Add", "sc_mask", ["sc1", "attn_mask"], ["sc2"]),
        pb_node("Softmax", "sm", ["sc2"], ["probs"], [pb_attr_int("axis", -1)]),
        # probs[1,12,32,32] @ V[1,12,32,32] -> [1,12,32,32]
        pb_node("MatMul", "pv", ["probs", "v2"], ["ctx0"]),
        pb_node("Transpose", "ctx_tr", ["ctx0"], ["ctx1"], [pb_attr_ints("perm", [0, 1, 3, 2])]),
        pb_node("Reshape", "ctx_rs", ["ctx1", "sh_flat"], ["ctx2"]),
        # Output projection + residual
        pb_node("Conv", "o_proj", ["ctx2", "wo", "bo"], ["attn_out"]),
        pb_node("Add", "res1", ["x", "attn_out"], ["r1"]),
    ] + chan_ln("ln1", "r1", "ln1_gw", "ln1_b", "h1") + [
        # FFN: 384 -> 1536 (GELU) -> 384 + residual
        pb_node("Conv", "ffn_up", ["h1", "w_up", "b_up"], ["u0"]),
        pb_node("Gelu", "ffn_gelu", ["u0"], ["u1"]),
        pb_node("Conv", "ffn_dn", ["u1", "w_dn", "b_dn"], ["ffn_out"]),
        pb_node("Add", "res2", ["h1", "ffn_out"], ["r2"]),
    ] + chan_ln("ln2", "r2", "ln2_gw", "ln2_b", "y")
    return pb_model(
        f"minilm_layer_{layer_idx}",
        [pb_vi("x", [1, DIM, 1, SEQ]), pb_vi("attn_mask", [1, 1, 1, SEQ])],
        [pb_vi("y", [1, DIM, 1, SEQ])],
        inits,
        nodes,
    )

for layer_idx in range(6):
    onnx_path = OUT_ROOT / f"layer_{layer_idx}.onnx"
    onnx_path.write_bytes(build_layer_onnx(layer_idx))
    cdir = OUT_ROOT / f"layer_{layer_idx}"
    res = subprocess.run(
        [VANE, "compile-onnx", "--target", "h16", "--model", str(onnx_path), "--out-dir", str(cdir)],
        capture_output=True, text=True,
    )
    if res.returncode != 0:
        print(f"FAIL layer_{layer_idx}:\n{res.stderr}\n{res.stdout}")
        raise SystemExit(1)
    val = subprocess.run(
        [VANE, "validate", "--hwx", str(cdir / "program.hwx"), "--sections", str(cdir), "--check-tasks"],
        capture_output=True, text=True,
    )
    assert val.returncode == 0, f"validate failed on layer {layer_idx}: {val.stderr}"
    hwx_kb = (cdir / "program.hwx").stat().st_size / 1024
    print(f"OK   layer_{layer_idx}: hwx={hwx_kb:.1f} KiB | validate=OK | {res.stdout.strip().splitlines()[-1] if res.stdout.strip() else ''}")
