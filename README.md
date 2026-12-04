# ane-apps

Real end-to-end applications running on Linux Apple Neural Engine (`/dev/accel/accel0`, ABI v3) compiled with [VANE](https://github.com/aurora-silicon/vane), plus a macOS-Spotlight-style multimodal desktop search launcher powered by [aurora-lily](https://github.com/aurora-silicon/aurora-lily) (`Mistral-Multimodal-Embed-1B` / Clipstral on H16 ANE + Vulkan).

All Go binaries use zero external dependencies and share [`pkg/aneh16`](pkg/aneh16/aneh16.go) for zero-copy `mmap` in-place H16/H17 HWX execution.

## Workloads & Measured Numbers (Apple M4 Max / T6041 / H16, Linux 7.3)

| App | Model / Architecture | VANE Ops Exercised | HWX Size / Tasks | Live H16 ANE Latency (`in_place=true`) | Quality / Notes |
|---|---|---|---|---|---|
| **`ane-upscale`** | MIT `bloc97/Anime4K` v3.2 2x CNN (S), exact CReLU doubling | 4-layer `conv3x3` + ReLU, 256×256 L2-resident tiles | 60 KB / 4 tasks, 0 B scratch | **`1.84 ms`** (540p→1080p) / **`6.83 ms`** (1080p→4K) | `0.00e+00` CReLU algebraic diff |
| **`ane-voice-isolate`** | 3-layer 2D spectral-masking CNN (64-band log-mel) | `conv3x3` SiLU + `conv1x1` Sigmoid | 62 KB / 3 tasks, 64 KiB L2 | **`2.87 ms`** per 5 s audio (**1,744× realtime**) | **`+11.25 dB`** live hardware SNR gain; PipeWire virtual mic (`ane-voice-isolate live`) |
| **`ane-vad`** | 4-layer speech activity detector | `conv3x3` + `reduce mean hw` (GlobalAveragePool) | 62 KB / 4 tasks (`pe_reduce=1`) | **`0.109 ms / chunk`** (~2,340× realtime) | 98.67% fp16 accuracy |
| **`ane-bg-blur`** | RGB+XY portrait segmentation CNN + separable bokeh | `conv3x3` + Sigmoid | 70 KB / 4 tasks | **`0.139 ms / frame`** (>7,000 FPS on ANE) | 76.42% fp16 IoU |
| **`ane-embed`** | Apache-2.0 `sentence-transformers/all-MiniLM-L6-v2` (all 6 layers, 384-dim, 12 heads) | Full ONNX Transformer (`Conv1x1`, `Reshape`, `Transpose`, `MatMul` SDPA, `Softmax`, `GELU`, fp16-safe LayerNorm) | 6 × 3.5 MB / 354 tasks | **`1.51 ms / sentence`** (~660/s) | **`0.999674`** cosine sim vs fp32 PyTorch |
| **`ane-whisper`** | MIT `openai/whisper-tiny.en` (4-layer 384-dim encoder on H16 ANE + KV-cached decoder) | 12 encoder graphs (`384→1152` QKV, `384→384` Out, fused `384→1536 GELU →384` FFN on `30×50` = 1500 pos) | 12 HWX / 60 tasks | **`4.30 ms`** total ANE encoder time | Word-for-word exact on `jfk.wav`; Wayland `wtype` dictation |
| **`ane-spotlightd` + `spotlight-ui`** | `Mistral-Multimodal-Embed-1B` (Clipstral via `aurora-lily` H16 ANE + Vulkan) + `inotify` daemon + GTK4 Layer-Shell HUD | 126 Clipstral H16 ANE `dma-buf+sync_fd` programs | — | **`6–15 ms`** multimodal query (841 items indexed in ~78 s) | Searches apps, images, videos, PDFs, notes & files |

## Building & Hill-Climbing with VANE

Every model build/training script accepts `VANE_BIN` (defaults to `vane` on `PATH`), making it straightforward to recompile and benchmark against new VANE versions:

```bash
export VANE_BIN=/path/to/vane

# 1. Build ARM64 zero-copy ANE binaries (pure Go stdlib, zero external deps)
for app in ane-upscale ane-voice-isolate ane-vad ane-bg-blur ane-embed ane-whisper ane-spotlightd; do
  CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -o "bin/$app" "./cmd/$app"
done

# 2. Compile models with VANE (writes under models/<app>/)
python3 scripts/train_voice_isolate.py
python3 scripts/train_vad.py
python3 scripts/train_bg_blur.py
python3 scripts/build_minilm_ane.py       # downloads Apache-2.0 all-MiniLM-L6-v2
python3 scripts/build_whisper_ane.py      # downloads MIT openai/whisper-tiny.en
# For ane-upscale, place MIT Anime4K_Upscale_CNN_x2_S.glsl under models/upscale/ then:
python3 scripts/build_upscale_model.py
```

## License

- Repository code: MIT (`LICENSE`)
- Pretrained weights downloaded by scripts retain their upstream licenses (`Anime4K` MIT, `all-MiniLM-L6-v2` Apache-2.0, `whisper-tiny.en` MIT, `Mistral-Multimodal-Embed-1B` Apache-2.0).
