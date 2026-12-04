package main

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"ane-apps/pkg/aneh16"
)

const (
	dModel     = 384
	nHeads     = 6
	headDim    = 64
	ffnDim     = 1536
	nLayers    = 4
	nMelBins   = 80
	nMelFrames = 3000
	nEncPos    = 1500
	encH       = 30
	encW       = 50
	nFFT       = 400
	hopLen     = 160
	sampleRate = 16000
	nSamples30 = 480000

	// whisper-tiny.en exact token IDs (verified from added_tokens.json)
	tokEOT          = 50256
	tokSOT          = 50257
	tokNoTimestamps = 50362
)

type Tensor struct {
	Shape []int
	IsF16 bool
	F32   []float32
	F16   []uint16
}

type WhisperModel struct {
	weights  map[string]*Tensor
	vocabHex []string
	encQKV   [nLayers]*aneh16.Program
	encOut   [nLayers]*aneh16.Program
	encFFN   [nLayers]*aneh16.Program
	inPlace  bool
}

var f16LUT [65536]float32

func init() {
	for i := 0; i < 65536; i++ {
		f16LUT[i] = aneh16.HalfToFloat32(uint16(i))
	}
}

func loadWeights(path string) (map[string]*Tensor, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(b) < 12 || string(b[:8]) != "WHSP01\x00\x00" {
		return nil, fmt.Errorf("bad weights magic")
	}
	count := int(binary.LittleEndian.Uint32(b[8:12]))
	off := 12
	out := make(map[string]*Tensor, count)
	for i := 0; i < count; i++ {
		nlen := int(binary.LittleEndian.Uint16(b[off : off+2]))
		dtype := b[off+2]
		ndim := int(b[off+3])
		off += 4
		name := string(b[off : off+nlen])
		off += nlen
		shape := make([]int, ndim)
		elems := 1
		for d := 0; d < ndim; d++ {
			shape[d] = int(binary.LittleEndian.Uint32(b[off : off+4]))
			off += 4
			elems *= shape[d]
		}
		rawLen := int(binary.LittleEndian.Uint64(b[off : off+8]))
		off += 8
		raw := b[off : off+rawLen]
		off += rawLen

		t := &Tensor{Shape: shape, IsF16: dtype == 1}
		if dtype == 1 {
			t.F16 = make([]uint16, elems)
			for j := 0; j < elems; j++ {
				t.F16[j] = binary.LittleEndian.Uint16(raw[j*2 : j*2+2])
			}
		} else {
			t.F32 = make([]float32, elems)
			for j := 0; j < elems; j++ {
				t.F32[j] = math.Float32frombits(binary.LittleEndian.Uint32(raw[j*4 : j*4+4]))
			}
		}
		out[name] = t
	}
	return out, nil
}

func openWhisper(modelDir string) (*WhisperModel, error) {
	w, err := loadWeights(filepath.Join(modelDir, "weights.bin"))
	if err != nil {
		return nil, err
	}
	vb, err := os.ReadFile(filepath.Join(modelDir, "vocab_hex.json"))
	if err != nil {
		return nil, err
	}
	var vocab []string
	if err := json.Unmarshal(vb, &vocab); err != nil {
		return nil, err
	}
	wm := &WhisperModel{weights: w, vocabHex: vocab, inPlace: true}
	for l := 0; l < nLayers; l++ {
		var err error
		if wm.encQKV[l], err = aneh16.LoadDir(filepath.Join(modelDir, fmt.Sprintf("enc_l%d_qkv", l))); err != nil {
			wm.Close()
			return nil, err
		}
		if wm.encOut[l], err = aneh16.LoadDir(filepath.Join(modelDir, fmt.Sprintf("enc_l%d_out", l))); err != nil {
			wm.Close()
			return nil, err
		}
		if wm.encFFN[l], err = aneh16.LoadDir(filepath.Join(modelDir, fmt.Sprintf("enc_l%d_ffn", l))); err != nil {
			wm.Close()
			return nil, err
		}
		if !wm.encQKV[l].InPlace || !wm.encOut[l].InPlace || !wm.encFFN[l].InPlace {
			wm.inPlace = false
		}
	}
	return wm, nil
}

func (wm *WhisperModel) Close() {
	for l := 0; l < nLayers; l++ {
		if wm.encQKV[l] != nil {
			wm.encQKV[l].Close()
		}
		if wm.encOut[l] != nil {
			wm.encOut[l].Close()
		}
		if wm.encFFN[l] != nil {
			wm.encFFN[l].Close()
		}
	}
}

// --- Audio loading & exact OpenAI Whisper 80-bin Log-Mel Spectrogram ---
func loadAudio16k(path string) ([]float32, error) {
	// Fast path: 16kHz mono PCM16 WAV directly without spawning ffmpeg
	if b, err := os.ReadFile(path); err == nil && len(b) >= 44 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WAVE" {
		audioFmt := binary.LittleEndian.Uint16(b[20:22])
		ch := binary.LittleEndian.Uint16(b[22:24])
		sr := binary.LittleEndian.Uint32(b[24:28])
		bps := binary.LittleEndian.Uint16(b[34:36])
		if audioFmt == 1 && ch == 1 && sr == sampleRate && bps == 16 {
			// Find "data" chunk
			off := 12
			for off+8 <= len(b) {
				id := string(b[off : off+4])
				sz := int(binary.LittleEndian.Uint32(b[off+4 : off+8]))
				off += 8
				if id == "data" {
					if off+sz > len(b) {
						sz = len(b) - off
					}
					n := sz / 2
					pcm := make([]float32, n)
					for i := 0; i < n; i++ {
						s := int16(binary.LittleEndian.Uint16(b[off+i*2 : off+i*2+2]))
						pcm[i] = float32(s) / 32768.0
					}
					return pcm, nil
				}
				off += sz
			}
		}
	}
	// Fallback: ffmpeg decode any audio format to 16kHz mono f32le
	out, err := exec.Command("ffmpeg", "-v", "error", "-i", path, "-ar", "16000", "-ac", "1", "-f", "f32le", "-").Output()
	if err != nil {
		return nil, fmt.Errorf("ffmpeg decode %s: %w", path, err)
	}
	n := len(out) / 4
	pcm := make([]float32, n)
	for i := 0; i < n; i++ {
		pcm[i] = math.Float32frombits(binary.LittleEndian.Uint32(out[i*4 : i*4+4]))
	}
	return pcm, nil
}

func computeLogMel(pcm []float32, melFilters []float32) []float32 {
	// Pad/trim to exact 30 s (480,000 samples)
	audio := make([]float32, nSamples30)
	copy(audio, pcm)

	// Center reflect pad by nFFT/2 = 200 on both sides
	pad := nFFT / 2
	padded := make([]float32, nSamples30+2*pad)
	copy(padded[pad:], audio)
	for i := 0; i < pad; i++ {
		padded[pad-1-i] = audio[i+1]
		padded[pad+nSamples30+i] = audio[nSamples30-2-i]
	}

	// Periodic Hann window & DFT trig tables (201 bins x 400 samples — tiny and exact!)
	win := make([]float32, nFFT)
	for n := 0; n < nFFT; n++ {
		win[n] = float32(0.5 * (1.0 - math.Cos(2.0*math.Pi*float64(n)/float64(nFFT))))
	}
	nFreqs := nFFT/2 + 1 // 201
	cosTab := make([]float32, nFreqs*nFFT)
	sinTab := make([]float32, nFreqs*nFFT)
	for k := 0; k < nFreqs; k++ {
		w := 2.0 * math.Pi * float64(k) / float64(nFFT)
		row := k * nFFT
		for n := 0; n < nFFT; n++ {
			cosTab[row+n] = float32(math.Cos(w * float64(n)))
			sinTab[row+n] = float32(-math.Sin(w * float64(n)))
		}
	}

	// Compute mel power [80, 3000] in parallel across CPU cores
	mel := make([]float32, nMelBins*nMelFrames)
	workers := runtime.NumCPU()
	if workers > 8 {
		workers = 8
	}
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			frame := make([]float32, nFFT)
			mag2 := make([]float32, nFreqs)
			for t := wid; t < nMelFrames; t += workers {
				base := t * hopLen
				var energy float32
				for n := 0; n < nFFT; n++ {
					v := padded[base+n] * win[n]
					frame[n] = v
					energy += v * v
				}
				if energy == 0 {
					for m := 0; m < nMelBins; m++ {
						mel[m*nMelFrames+t] = -10.0
					}
					continue
				}
				for k := 0; k < nFreqs; k++ {
					var re, im float32
					row := k * nFFT
					for n := 0; n < nFFT; n++ {
						v := frame[n]
						re += v * cosTab[row+n]
						im += v * sinTab[row+n]
					}
					mag2[k] = re*re + im*im
				}
				for m := 0; m < nMelBins; m++ {
					var s float32
					frow := m * nFreqs
					for k := 0; k < nFreqs; k++ {
						s += melFilters[frow+k] * mag2[k]
					}
					if s < 1e-10 {
						s = 1e-10
					}
					mel[m*nMelFrames+t] = float32(math.Log10(float64(s)))
				}
			}
		}(w)
	}
	wg.Wait()

	maxVal := float32(-1e30)
	for _, v := range mel {
		if v > maxVal {
			maxVal = v
		}
	}
	floorVal := maxVal - 8.0
	for i, v := range mel {
		if v < floorVal {
			v = floorVal
		}
		mel[i] = (v + 4.0) * 0.25
	}
	return mel
}

func gelu(x float32) float32 {
	return float32(0.5 * float64(x) * (1.0 + math.Erf(float64(x)/math.Sqrt2)))
}

func layerNormSeq(x []float32, w, b []float32, seq, dim int) []float32 {
	out := make([]float32, seq*dim)
	for t := 0; t < seq; t++ {
		off := t * dim
		var mean float64
		for i := 0; i < dim; i++ {
			mean += float64(x[off+i])
		}
		mean /= float64(dim)
		var v float64
		for i := 0; i < dim; i++ {
			d := float64(x[off+i]) - mean
			v += d * d
		}
		inv := float32(1.0 / math.Sqrt(v/float64(dim)+1e-5))
		mf := float32(mean)
		for i := 0; i < dim; i++ {
			out[off+i] = (x[off+i]-mf)*inv*w[i] + b[i]
		}
	}
	return out
}

func layerNorm1(x, w, b []float32) []float32 {
	return layerNormSeq(x, w, b, 1, len(x))
}

// Conv1d [Cin, Tin] -> [Cout, Tout] with k=3, pad=1, stride=s + GELU
func conv1dK3Gelu(in []float32, cin, tin int, w, b []float32, cout, stride int) []float32 {
	tout := (tin + stride - 1) / stride
	out := make([]float32, cout*tout)
	workers := runtime.NumCPU()
	if workers > 8 {
		workers = 8
	}
	var wg sync.WaitGroup
	for wk := 0; wk < workers; wk++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			for oc := wid; oc < cout; oc += workers {
				bias := b[oc]
				wBase := oc * cin * 3
				oBase := oc * tout
				for t := 0; t < tout; t++ {
					center := t * stride
					sum := bias
					for ic := 0; ic < cin; ic++ {
						iBase := ic * tin
						kw := wBase + ic*3
						if center > 0 {
							sum += in[iBase+center-1] * w[kw]
						}
						sum += in[iBase+center] * w[kw+1]
						if center+1 < tin {
							sum += in[iBase+center+1] * w[kw+2]
						}
					}
					out[oBase+t] = gelu(sum)
				}
			}
		}(wk)
	}
	wg.Wait()
	return out
}

// Pack [1500, C] (seq-major) -> ANE H16 NCHW [1, C, 30, 50] fp16 surface with 64-byte row stride
func packSeqToANE(src []float32, dst []byte, C int) {
	const rowBytes = 128 // alignUp(50*2, 64) = 128
	for c := 0; c < C; c++ {
		for h := 0; h < encH; h++ {
			outOff := (c*encH + h) * rowBytes
			tBase := h * encW
			for w := 0; w < encW; w++ {
				h16 := aneh16.Float32ToHalf(src[(tBase+w)*C+c])
				binary.LittleEndian.PutUint16(dst[outOff+w*2:], h16)
			}
		}
	}
}

// Unpack ANE H16 NCHW [1, C, 30, 50] fp16 surface -> [1500, C] (seq-major)
func unpackANEToSeq(src []byte, dst []float32, C int) {
	const rowBytes = 128
	for c := 0; c < C; c++ {
		for h := 0; h < encH; h++ {
			inOff := (c*encH + h) * rowBytes
			tBase := h * encW
			for w := 0; w < encW; w++ {
				h16 := binary.LittleEndian.Uint16(src[inOff+w*2:])
				dst[(tBase+w)*C+c] = f16LUT[h16]
			}
		}
	}
}

func runANEProj(prog *aneh16.Program, x []float32, cin, cout int) ([]float32, time.Duration, error) {
	inBuf := prog.Surfaces[0]
	packSeqToANE(x, inBuf, cin)
	t0 := time.Now()
	if err := prog.Exec(); err != nil {
		return nil, 0, err
	}
	dt := time.Since(t0)
	out := make([]float32, nEncPos*cout)
	unpackANEToSeq(prog.Surfaces[1], out, cout)
	return out, dt, nil
}

// Encode audio [80, 3000] -> [1500, 384] using H16 ANE for all 12 encoder projections
func (wm *WhisperModel) encode(mel []float32) ([]float32, time.Duration, error) {
	h1 := conv1dK3Gelu(mel, nMelBins, nMelFrames, wm.weights["enc.conv1.w"].F32, wm.weights["enc.conv1.b"].F32, dModel, 1)
	h2 := conv1dK3Gelu(h1, dModel, nMelFrames, wm.weights["enc.conv2.w"].F32, wm.weights["enc.conv2.b"].F32, dModel, 2)

	// Transpose [384, 1500] -> [1500, 384] + embed_positions
	pos := wm.weights["enc.pos"].F32
	x := make([]float32, nEncPos*dModel)
	for t := 0; t < nEncPos; t++ {
		row := t * dModel
		for c := 0; c < dModel; c++ {
			x[row+c] = h2[c*nEncPos+t] + pos[row+c]
		}
	}

	var totalANE time.Duration
	scale := float32(1.0 / math.Sqrt(float64(headDim)))

	for l := 0; l < nLayers; l++ {
		ln1 := layerNormSeq(x, wm.weights[fmt.Sprintf("enc.%d.ln1.w", l)].F32, wm.weights[fmt.Sprintf("enc.%d.ln1.b", l)].F32, nEncPos, dModel)

		// 1. QKV on H16 ANE (384 -> 1152)
		qkv, dt, err := runANEProj(wm.encQKV[l], ln1, dModel, 3*dModel)
		if err != nil {
			return nil, totalANE, err
		}
		totalANE += dt

		// 2. 6-head parallel SDPA across [1500, 1500]
		attnOut := make([]float32, nEncPos*dModel)
		var wg sync.WaitGroup
		for hd := 0; hd < nHeads; hd++ {
			wg.Add(1)
			go func(h int) {
				defer wg.Done()
				hOff := h * headDim
				// Extract contiguous head Q, K, V [1500, 64] for cache-friendly inner loop
				qh := make([]float32, nEncPos*headDim)
				kh := make([]float32, nEncPos*headDim)
				vh := make([]float32, nEncPos*headDim)
				for t := 0; t < nEncPos; t++ {
					src := t * (3 * dModel)
					dst := t * headDim
					copy(qh[dst:dst+headDim], qkv[src+hOff:src+hOff+headDim])
					copy(kh[dst:dst+headDim], qkv[src+dModel+hOff:src+dModel+hOff+headDim])
					copy(vh[dst:dst+headDim], qkv[src+2*dModel+hOff:src+2*dModel+hOff+headDim])
				}
				scores := make([]float32, nEncPos)
				acc := make([]float32, headDim)
				for i := 0; i < nEncPos; i++ {
					qi := qh[i*headDim : (i+1)*headDim]
					maxS := float32(-1e30)
					for j := 0; j < nEncPos; j++ {
						kj := kh[j*headDim : (j+1)*headDim]
						var dot float32
						for k := 0; k < headDim; k++ {
							dot += qi[k] * kj[k]
						}
						dot *= scale
						scores[j] = dot
						if dot > maxS {
							maxS = dot
						}
					}
					var sumE float32
					for j := 0; j < nEncPos; j++ {
						e := float32(math.Exp(float64(scores[j] - maxS)))
						scores[j] = e
						sumE += e
					}
					invE := 1.0 / sumE
					for k := 0; k < headDim; k++ {
						acc[k] = 0
					}
					for j := 0; j < nEncPos; j++ {
						p := scores[j] * invE
						vj := vh[j*headDim : (j+1)*headDim]
						for k := 0; k < headDim; k++ {
							acc[k] += p * vj[k]
						}
					}
					copy(attnOut[i*dModel+hOff:i*dModel+hOff+headDim], acc)
				}
			}(hd)
		}
		wg.Wait()

		// 3. Out proj on H16 ANE (384 -> 384)
		projOut, dt, err := runANEProj(wm.encOut[l], attnOut, dModel, dModel)
		if err != nil {
			return nil, totalANE, err
		}
		totalANE += dt
		for i := range x {
			x[i] += projOut[i]
		}

		// 4. Fused FFN (384 -> 1536 GELU -> 384) on H16 ANE
		ln2 := layerNormSeq(x, wm.weights[fmt.Sprintf("enc.%d.ln2.w", l)].F32, wm.weights[fmt.Sprintf("enc.%d.ln2.b", l)].F32, nEncPos, dModel)
		ffnOut, dt, err := runANEProj(wm.encFFN[l], ln2, dModel, dModel)
		if err != nil {
			return nil, totalANE, err
		}
		totalANE += dt
		for i := range x {
			x[i] += ffnOut[i]
		}
	}

	encOut := layerNormSeq(x, wm.weights["enc.ln.w"].F32, wm.weights["enc.ln.b"].F32, nEncPos, dModel)
	return encOut, totalANE, nil
}

// --- 4-Layer KV-Cached Whisper Decoder ---
func linearF16(x []float32, w *Tensor, bias []float32) []float32 {
	outDim := w.Shape[0]
	inDim := w.Shape[1]
	out := make([]float32, outDim)
	wf := w.F16
	for o := 0; o < outDim; o++ {
		var s float32
		if bias != nil {
			s = bias[o]
		}
		row := o * inDim
		for i := 0; i < inDim; i++ {
			s += x[i] * f16LUT[wf[row+i]]
		}
		out[o] = s
	}
	return out
}

func linearF16Seq(x []float32, seq int, w *Tensor, bias []float32) []float32 {
	outDim := w.Shape[0]
	inDim := w.Shape[1]
	out := make([]float32, seq*outDim)
	wf := w.F16
	workers := runtime.NumCPU()
	if workers > 8 {
		workers = 8
	}
	var wg sync.WaitGroup
	for wk := 0; wk < workers; wk++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			for t := wid; t < seq; t += workers {
				xt := x[t*inDim : (t+1)*inDim]
				ot := out[t*outDim : (t+1)*outDim]
				for o := 0; o < outDim; o++ {
					var s float32
					if bias != nil {
						s = bias[o]
					}
					row := o * inDim
					for i := 0; i < inDim; i++ {
						s += xt[i] * f16LUT[wf[row+i]]
					}
					ot[o] = s
				}
			}
		}(wk)
	}
	wg.Wait()
	return out
}

func (wm *WhisperModel) decode(encOut []float32) (string, int) {
	// Precompute cross-attention K and V for all 4 decoder layers
	var crossK [nLayers][]float32
	var crossV [nLayers][]float32
	for l := 0; l < nLayers; l++ {
		crossK[l] = linearF16Seq(encOut, nEncPos, wm.weights[fmt.Sprintf("dec.%d.ca.k.w", l)], nil)
		crossV[l] = linearF16Seq(encOut, nEncPos, wm.weights[fmt.Sprintf("dec.%d.ca.v.w", l)], wm.weights[fmt.Sprintf("dec.%d.ca.v.b", l)].F32)
	}

	const maxSteps = 224
	var selfK [nLayers][]float32
	var selfV [nLayers][]float32
	for l := 0; l < nLayers; l++ {
		selfK[l] = make([]float32, 0, maxSteps*dModel)
		selfV[l] = make([]float32, 0, maxSteps*dModel)
	}

	tokEmb := wm.weights["dec.tok"]
	vocabSize := tokEmb.Shape[0]
	decPos := wm.weights["dec.pos"].F32
	scale := float32(1.0 / math.Sqrt(float64(headDim)))

	stepForward := func(tokID, pos int) []float32 {
		h := make([]float32, dModel)
		tRow := tokID * dModel
		pRow := pos * dModel
		for i := 0; i < dModel; i++ {
			h[i] = f16LUT[tokEmb.F16[tRow+i]] + decPos[pRow+i]
		}
		curLen := pos + 1

		for l := 0; l < nLayers; l++ {
			// Self-attention
			ln1 := layerNorm1(h, wm.weights[fmt.Sprintf("dec.%d.ln1.w", l)].F32, wm.weights[fmt.Sprintf("dec.%d.ln1.b", l)].F32)
			q := linearF16(ln1, wm.weights[fmt.Sprintf("dec.%d.sa.q.w", l)], wm.weights[fmt.Sprintf("dec.%d.sa.q.b", l)].F32)
			k := linearF16(ln1, wm.weights[fmt.Sprintf("dec.%d.sa.k.w", l)], nil)
			v := linearF16(ln1, wm.weights[fmt.Sprintf("dec.%d.sa.v.w", l)], wm.weights[fmt.Sprintf("dec.%d.sa.v.b", l)].F32)
			selfK[l] = append(selfK[l], k...)
			selfV[l] = append(selfV[l], v...)

			saOut := make([]float32, dModel)
			for hd := 0; hd < nHeads; hd++ {
				hOff := hd * headDim
				scores := make([]float32, curLen)
				maxS := float32(-1e30)
				for j := 0; j < curLen; j++ {
					var dot float32
					kj := selfK[l][j*dModel+hOff : j*dModel+hOff+headDim]
					for d := 0; d < headDim; d++ {
						dot += q[hOff+d] * kj[d]
					}
					dot *= scale
					scores[j] = dot
					if dot > maxS {
						maxS = dot
					}
				}
				var sumE float32
				for j := 0; j < curLen; j++ {
					e := float32(math.Exp(float64(scores[j] - maxS)))
					scores[j] = e
					sumE += e
				}
				invE := 1.0 / sumE
				for j := 0; j < curLen; j++ {
					p := scores[j] * invE
					vj := selfV[l][j*dModel+hOff : j*dModel+hOff+headDim]
					for d := 0; d < headDim; d++ {
						saOut[hOff+d] += p * vj[d]
					}
				}
			}
			saProj := linearF16(saOut, wm.weights[fmt.Sprintf("dec.%d.sa.o.w", l)], wm.weights[fmt.Sprintf("dec.%d.sa.o.b", l)].F32)
			for i := 0; i < dModel; i++ {
				h[i] += saProj[i]
			}

			// Cross-attention over 1500 encoder positions
			ln2 := layerNorm1(h, wm.weights[fmt.Sprintf("dec.%d.ln2.w", l)].F32, wm.weights[fmt.Sprintf("dec.%d.ln2.b", l)].F32)
			cq := linearF16(ln2, wm.weights[fmt.Sprintf("dec.%d.ca.q.w", l)], wm.weights[fmt.Sprintf("dec.%d.ca.q.b", l)].F32)
			caOut := make([]float32, dModel)
			ck := crossK[l]
			cv := crossV[l]
			for hd := 0; hd < nHeads; hd++ {
				hOff := hd * headDim
				scores := make([]float32, nEncPos)
				maxS := float32(-1e30)
				for j := 0; j < nEncPos; j++ {
					var dot float32
					kj := ck[j*dModel+hOff : j*dModel+hOff+headDim]
					for d := 0; d < headDim; d++ {
						dot += cq[hOff+d] * kj[d]
					}
					dot *= scale
					scores[j] = dot
					if dot > maxS {
						maxS = dot
					}
				}
				var sumE float32
				for j := 0; j < nEncPos; j++ {
					e := float32(math.Exp(float64(scores[j] - maxS)))
					scores[j] = e
					sumE += e
				}
				invE := 1.0 / sumE
				for j := 0; j < nEncPos; j++ {
					p := scores[j] * invE
					vj := cv[j*dModel+hOff : j*dModel+hOff+headDim]
					for d := 0; d < headDim; d++ {
						caOut[hOff+d] += p * vj[d]
					}
				}
			}
			caProj := linearF16(caOut, wm.weights[fmt.Sprintf("dec.%d.ca.o.w", l)], wm.weights[fmt.Sprintf("dec.%d.ca.o.b", l)].F32)
			for i := 0; i < dModel; i++ {
				h[i] += caProj[i]
			}

			// FFN
			ln3 := layerNorm1(h, wm.weights[fmt.Sprintf("dec.%d.ln3.w", l)].F32, wm.weights[fmt.Sprintf("dec.%d.ln3.b", l)].F32)
			fc1 := linearF16(ln3, wm.weights[fmt.Sprintf("dec.%d.fc1.w", l)], wm.weights[fmt.Sprintf("dec.%d.fc1.b", l)].F32)
			for i := range fc1 {
				fc1[i] = gelu(fc1[i])
			}
			fc2 := linearF16(fc1, wm.weights[fmt.Sprintf("dec.%d.fc2.w", l)], wm.weights[fmt.Sprintf("dec.%d.fc2.b", l)].F32)
			for i := 0; i < dModel; i++ {
				h[i] += fc2[i]
			}
		}

		return layerNorm1(h, wm.weights["dec.ln.w"].F32, wm.weights["dec.ln.b"].F32)
	}

	// Parallel argmax over tied 51,864-token embedding matrix
	argmaxLogits := func(h []float32, suppressBlank bool) int {
		workers := runtime.NumCPU()
		if workers > 8 {
			workers = 8
		}
		bestIDs := make([]int, workers)
		bestVals := make([]float32, workers)
		var wg sync.WaitGroup
		chunk := (vocabSize + workers - 1) / workers
		for wk := 0; wk < workers; wk++ {
			wg.Add(1)
			go func(wid int) {
				defer wg.Done()
				s0 := wid * chunk
				s1 := s0 + chunk
				if s1 > vocabSize {
					s1 = vocabSize
				}
				bid := -1
				bval := float32(-1e30)
				tf := tokEmb.F16
				for tid := s0; tid < s1; tid++ {
					// Suppress special tokens > EOT (timestamps, etc.)
					if tid > tokEOT {
						continue
					}
					if suppressBlank && (tid == 220 || tid == tokEOT) {
						continue
					}
					var dot float32
					row := tid * dModel
					for i := 0; i < dModel; i++ {
						dot += h[i] * f16LUT[tf[row+i]]
					}
					if dot > bval {
						bval = dot
						bid = tid
					}
				}
				bestIDs[wid] = bid
				bestVals[wid] = bval
			}(wk)
		}
		wg.Wait()
		bestID := tokEOT
		bestVal := float32(-1e30)
		for wk := 0; wk < workers; wk++ {
			if bestVals[wk] > bestVal {
				bestVal = bestVals[wk]
				bestID = bestIDs[wk]
			}
		}
		return bestID
	}

	// Feed SOT + NO_TIMESTAMPS prompt
	_ = stepForward(tokSOT, 0)
	h := stepForward(tokNoTimestamps, 1)

	var gen []int
	for step := 0; step < maxSteps-2; step++ {
		nextTok := argmaxLogits(h, step == 0)
		if nextTok == tokEOT {
			break
		}
		gen = append(gen, nextTok)
		// Simple repetition safety guard (same 4-token loop 3x)
		if len(gen) >= 12 {
			n := len(gen)
			if gen[n-1] == gen[n-5] && gen[n-2] == gen[n-6] && gen[n-3] == gen[n-7] && gen[n-4] == gen[n-8] &&
				gen[n-5] == gen[n-9] && gen[n-6] == gen[n-10] {
				gen = gen[:n-8]
				break
			}
		}
		h = stepForward(nextTok, step+2)
	}

	var out bytes.Buffer
	for _, tid := range gen {
		if tid < 0 || tid >= len(wm.vocabHex) {
			continue
		}
		s := wm.vocabHex[tid]
		if strings.HasPrefix(s, "!") {
			continue
		}
		if raw, err := hex.DecodeString(s); err == nil {
			out.Write(raw)
		}
	}
	return strings.TrimSpace(out.String()), len(gen)
}

func transcribeFile(modelDir, audioPath string) (string, time.Duration, time.Duration, bool, error) {
	tAll := time.Now()
	pcm, err := loadAudio16k(audioPath)
	if err != nil {
		return "", 0, 0, false, err
	}
	wm, err := openWhisper(modelDir)
	if err != nil {
		return "", 0, 0, false, err
	}
	defer wm.Close()

	mel := computeLogMel(pcm, wm.weights["mel_filters"].F32)
	encOut, aneDur, err := wm.encode(mel)
	if err != nil {
		return "", aneDur, time.Since(tAll), wm.inPlace, err
	}
	text, _ := wm.decode(encOut)
	return text, aneDur, time.Since(tAll), wm.inPlace, nil
}

// --- Desktop Dictation (start / stop / toggle) ---
func runtimePaths() (pidFile, wavFile string) {
	rt := os.Getenv("XDG_RUNTIME_DIR")
	if rt == "" {
		rt = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	return filepath.Join(rt, "ane-whisper.recording"), filepath.Join(rt, "ane-whisper-rec.wav")
}

func notify(title, body string, timeoutMs int) {
	_ = exec.Command("notify-send", "-a", "ANE Dictation",
		"-h", "string:x-canonical-private-synchronous:ane-whisper",
		"-t", strconv.Itoa(timeoutMs), title, body).Run()
}

func isRecording(pidFile string) (int, bool) {
	b, err := os.ReadFile(pidFile)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		_ = os.Remove(pidFile)
		return 0, false
	}
	if err := syscall.Kill(pid, 0); err != nil {
		_ = os.Remove(pidFile)
		return 0, false
	}
	return pid, true
}

func cmdStart() error {
	pidFile, wavFile := runtimePaths()
	if _, active := isRecording(pidFile); active {
		return nil
	}
	_ = os.Remove(wavFile)
	// Record 16kHz mono 16-bit WAV silently from default PipeWire mic
	cmd := exec.Command("pw-record", "--rate", "16000", "--channels", "1", "--format", "s16", wavFile)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("pw-record start: %w", err)
	}
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(cmd.Process.Pid)), 0o600); err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	notify("ANE Whisper · Listening…", "Speak now — press Super+H or Alt+Space to transcribe on H16 ANE", 30000)
	return nil
}

func cmdStop(modelDir string) error {
	pidFile, wavFile := runtimePaths()
	pid, active := isRecording(pidFile)
	if !active {
		return nil
	}
	_ = syscall.Kill(pid, syscall.SIGINT)
	for i := 0; i < 40; i++ {
		if err := syscall.Kill(pid, 0); err != nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = os.Remove(pidFile)

	fi, err := os.Stat(wavFile)
	if err != nil || fi.Size() < 1600 {
		notify("ANE Whisper", "Recording too short", 2000)
		return nil
	}
	notify("ANE Whisper", "Transcribing on H16 ANE…", 4000)

	text, aneDur, totalDur, _, err := transcribeFile(modelDir, wavFile)
	_ = os.Remove(wavFile)
	if err != nil {
		notify("ANE Whisper Error", err.Error(), 4000)
		return err
	}
	if text == "" {
		notify("ANE Whisper", "No speech detected", 2000)
		return nil
	}

	// Copy to Wayland clipboard as backup AND type directly into active window via wtype
	cp := exec.Command("wl-copy")
	cp.Stdin = strings.NewReader(text)
	_ = cp.Run()

	if wtypeBin, err := exec.LookPath("wtype"); err == nil {
		_ = exec.Command(wtypeBin, "--", text).Run()
	}

	preview := text
	if len(preview) > 90 {
		preview = preview[:90] + "…"
	}
	notify(fmt.Sprintf("ANE Whisper (ANE %.0fms / total %.0fms)", float64(aneDur.Microseconds())/1000.0, float64(totalDur.Microseconds())/1000.0), preview, 3500)
	fmt.Println(text)
	return nil
}

func main() {
	modelDir := os.Getenv("ANE_WHISPER_MODEL")
	if modelDir == "" {
		modelDir = "/usr/local/share/ane-apps/whisper-tiny-en"
	}
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, "Usage: ane-whisper <start|stop|toggle|status|transcribe <audio>>\n")
		os.Exit(1)
	}
	switch os.Args[1] {
	case "start":
		if err := cmdStart(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "stop":
		if err := cmdStop(modelDir); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "toggle":
		pidFile, _ := runtimePaths()
		if _, active := isRecording(pidFile); active {
			if err := cmdStop(modelDir); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		} else {
			if err := cmdStart(); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
	case "status":
		pidFile, _ := runtimePaths()
		if _, active := isRecording(pidFile); active {
			fmt.Println("recording")
		} else {
			fmt.Println("idle")
		}
	case "transcribe":
		if len(os.Args) < 3 {
			fmt.Fprintf(os.Stderr, "Usage: ane-whisper transcribe <audio-file>\n")
			os.Exit(1)
		}
		text, aneDur, totalDur, inPlace, err := transcribeFile(modelDir, os.Args[2])
		if err != nil {
			fmt.Fprintf(os.Stderr, "ane-whisper error: %v\n", err)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "ane-whisper: chip=H16 in_place=%v ane=%.2fms total=%.2fms\n",
			inPlace, float64(aneDur.Microseconds())/1000.0, float64(totalDur.Microseconds())/1000.0)
		fmt.Println(text)
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n", os.Args[1])
		os.Exit(1)
	}
}
