// ane-vad: ultra-low-power Voice Activity Detector running on Apple Silicon's
// Neural Engine (H16/H17) via VANE-compiled CNN + GlobalAveragePool (reduce mean).
package main

import (
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"math/cmplx"
	"os"
	"os/exec"
	"time"

	"ane-apps/pkg/aneh16"
)

const (
	sr      = 16000
	nFFT    = 512
	nBins   = nFFT/2 + 1
	hop     = 256
	nBands  = 32
	tFrames = 16
)

func fftRadix2(a []complex128) {
	n := len(a)
	for i, j := 1, 0; i < n; i++ {
		bit := n >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j ^= bit
		if i < j {
			a[i], a[j] = a[j], a[i]
		}
	}
	for l := 2; l <= n; l <<= 1 {
		ang := -2 * math.Pi / float64(l)
		wlen := cmplx.Rect(1, ang)
		for i := 0; i < n; i += l {
			w := complex(1, 0)
			for j := 0; j < l/2; j++ {
				u := a[i+j]
				v := a[i+j+l/2] * w
				a[i+j] = u + v
				a[i+j+l/2] = u - v
				w *= wlen
			}
		}
	}
}

func makeFB() (fb [nBands][nBins]float32) {
	hz2mel := func(f float64) float64 { return 2595.0 * math.Log10(1.0+f/700.0) }
	mel2hz := func(m float64) float64 { return 700.0 * (math.Pow(10.0, m/2595.0) - 1.0) }
	m0, m1 := hz2mel(80.0), hz2mel(7500.0)
	var hz [nBands + 2]float64
	for i := 0; i < nBands+2; i++ {
		hz[i] = mel2hz(m0 + (m1-m0)*float64(i)/float64(nBands+1))
	}
	for i := 0; i < nBands; i++ {
		lo, mid, hi := hz[i], hz[i+1], hz[i+2]
		sum := 0.0
		for b := 0; b < nBins; b++ {
			f := float64(b) * (float64(sr) / float64(nFFT))
			v := math.Max(0, math.Min((f-lo)/math.Max(mid-lo, 1e-6), (hi-f)/math.Max(hi-mid, 1e-6)))
			fb[i][b] = float32(v)
			sum += v
		}
		if sum < 1e-6 {
			sum = 1e-6
		}
		for b := 0; b < nBins; b++ {
			fb[i][b] /= float32(sum)
		}
	}
	return
}

func readWAV16k(path string) ([]float32, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(b) < 44 || string(b[0:4]) != "RIFF" {
		return nil, fmt.Errorf("invalid WAV")
	}
	var rate, ch, bits int
	var pcm []byte
	for pos := 12; pos+8 <= len(b); {
		id := string(b[pos : pos+4])
		sz := int(binary.LittleEndian.Uint32(b[pos+4 : pos+8]))
		pos += 8
		if pos+sz > len(b) {
			sz = len(b) - pos
		}
		if id == "fmt " && sz >= 16 {
			ch = int(binary.LittleEndian.Uint16(b[pos+2 : pos+4]))
			rate = int(binary.LittleEndian.Uint32(b[pos+4 : pos+8]))
			bits = int(binary.LittleEndian.Uint16(b[pos+14 : pos+16]))
		} else if id == "data" {
			pcm = b[pos : pos+sz]
		}
		pos += sz + (sz & 1)
	}
	if pcm == nil || bits != 16 || ch < 1 || rate <= 0 {
		return nil, fmt.Errorf("need 16-bit PCM WAV")
	}
	n := len(pcm) / (2 * ch)
	mono := make([]float32, n)
	for i := 0; i < n; i++ {
		s := float32(0)
		for c := 0; c < ch; c++ {
			o := (i*ch + c) * 2
			s += float32(int16(binary.LittleEndian.Uint16(pcm[o:o+2]))) / 32768.0
		}
		mono[i] = s / float32(ch)
	}
	if rate == sr {
		return mono, nil
	}
	outN := int(math.Round(float64(len(mono)) * float64(sr) / float64(rate)))
	out := make([]float32, outN)
	ratio := float64(rate) / float64(sr)
	for i := 0; i < outN; i++ {
		p := float64(i) * ratio
		i0 := int(p)
		if i0 >= len(mono)-1 {
			out[i] = mono[len(mono)-1]
			continue
		}
		f := float32(p - float64(i0))
		out[i] = mono[i0]*(1-f) + mono[i0+1]*f
	}
	return out, nil
}

type vadEngine struct {
	prog    *aneh16.Program
	inSurf  []byte
	outSurf []byte
	row     int
	fb      [nBands][nBins]float32
	hann    [nFFT]float64
}

func newVAD(modelDir string) (*vadEngine, error) {
	prog, err := aneh16.LoadDir(modelDir)
	if err != nil {
		return nil, err
	}
	inIdx, outIdx := 0, 1
	for i := 0; i < prog.NumSurfs; i++ {
		if prog.Directions[i] == 1 {
			inIdx = i
		} else if prog.Directions[i] == 2 {
			outIdx = i
		}
	}
	var hann [nFFT]float64
	for i := 0; i < nFFT; i++ {
		hann[i] = 0.5 - 0.5*math.Cos(2*math.Pi*float64(i)/float64(nFFT))
	}
	return &vadEngine{
		prog:    prog,
		inSurf:  prog.Surfaces[inIdx],
		outSurf: prog.Surfaces[outIdx],
		row:     aneh16.RowStrideBytes(tFrames),
		fb:      makeFB(),
		hann:    hann,
	}, nil
}

func (v *vadEngine) Close() { v.prog.Close() }

func (v *vadEngine) scoreChunk(samples []float32) (float32, time.Duration, error) {
	var buf [nFFT]complex128
	var mag [nBins]float32
	for t := 0; t < tFrames; t++ {
		start := t * hop
		for i := 0; i < nFFT; i++ {
			val := 0.0
			if start+i < len(samples) {
				val = float64(samples[start+i])
			}
			buf[i] = complex(val*v.hann[i], 0)
		}
		fftRadix2(buf[:])
		for b := 0; b < nBins; b++ {
			mag[b] = float32(cmplx.Abs(buf[b])) / float32(nFFT) * 2.0
		}
		for m := 0; m < nBands; m++ {
			s := float32(0)
			for b := 0; b < nBins; b++ {
				s += v.fb[m][b] * mag[b]
			}
			lm := float32(math.Log1p(float64(s)*10.0) / 4.0)
			aneh16.PutHalf(v.inSurf, m*v.row+t*2, aneh16.Float32ToHalf(lm))
		}
	}
	t0 := time.Now()
	if err := v.prog.Exec(); err != nil {
		return 0, 0, err
	}
	dur := time.Since(t0)
	prob := aneh16.HalfToFloat32(aneh16.GetHalf(v.outSurf, 0))
	return prob, dur, nil
}

type segment struct {
	StartSec float64 `json:"start_s"`
	EndSec   float64 `json:"end_s"`
	MeanProb float64 `json:"mean_prob"`
}

func main() {
	modelDir := flag.String("model", "/usr/local/share/ane-apps/vad", "VANE-compiled H16 VAD model directory")
	thresh := flag.Float64("threshold", 0.5, "speech probability threshold")
	asJSON := flag.Bool("json", false, "output JSON")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage:\n  ane-vad [flags] detect <in.wav>\n  ane-vad [flags] watch\n\nFlags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() < 1 {
		flag.Usage()
		os.Exit(2)
	}
	v, err := newVAD(*modelDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load ANE VAD: %v\n", err)
		os.Exit(1)
	}
	defer v.Close()

	chunkN := hop * (tFrames + 1)
	stepN := hop * tFrames

	switch flag.Arg(0) {
	case "detect":
		if flag.NArg() != 2 {
			flag.Usage()
			os.Exit(2)
		}
		pcm, err := readWAV16k(flag.Arg(1))
		if err != nil {
			fmt.Fprintf(os.Stderr, "read wav: %v\n", err)
			os.Exit(1)
		}
		var segs []segment
		var cur *segment
		var curSum float64
		var curCnt int
		var aneTotal time.Duration
		chunks := 0
		for pos := 0; pos < len(pcm); pos += stepN {
			end := pos + chunkN
			if end > len(pcm) {
				end = len(pcm)
			}
			prob, d, err := v.scoreChunk(pcm[pos:end])
			if err != nil {
				fmt.Fprintf(os.Stderr, "ANE exec: %v\n", err)
				os.Exit(1)
			}
			aneTotal += d
			chunks++
			t0 := float64(pos) / float64(sr)
			t1 := float64(min(pos+stepN, len(pcm))) / float64(sr)
			if float64(prob) >= *thresh {
				if cur == nil {
					cur = &segment{StartSec: t0, EndSec: t1}
					curSum = float64(prob)
					curCnt = 1
				} else {
					cur.EndSec = t1
					curSum += float64(prob)
					curCnt++
				}
			} else if cur != nil {
				cur.MeanProb = math.Round((curSum/float64(curCnt))*1000) / 1000
				segs = append(segs, *cur)
				cur = nil
			}
		}
		if cur != nil {
			cur.MeanProb = math.Round((curSum/float64(curCnt))*1000) / 1000
			segs = append(segs, *cur)
		}
		if *asJSON {
			out := map[string]any{
				"chip":       fmt.Sprintf("H%d", v.prog.ChipFamily),
				"in_place":   v.prog.InPlace,
				"duration_s": math.Round(float64(len(pcm))/float64(sr)*100) / 100,
				"chunks":     chunks,
				"ane_ms":     math.Round(float64(aneTotal.Microseconds())/10.0) / 100.0,
				"segments":   segs,
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			enc.Encode(out)
		} else {
			fmt.Printf("ane-vad: %.2fs audio | chip=H%d in_place=%v | chunks=%d ane=%.2f ms (%.3f ms/chunk) | %d speech segments\n",
				float64(len(pcm))/float64(sr), v.prog.ChipFamily, v.prog.InPlace, chunks,
				float64(aneTotal.Microseconds())/1000.0,
				float64(aneTotal.Microseconds())/1000.0/math.Max(float64(chunks), 1), len(segs))
			for _, s := range segs {
				fmt.Printf("  speech %.2fs - %.2fs (p=%.3f)\n", s.StartSec, s.EndSec, s.MeanProb)
			}
		}
	case "watch":
		rec := exec.Command("pw-cat", "--record", "--raw", "--rate", "16000", "--channels", "1", "--format", "s16", "-")
		r, err := rec.StdoutPipe()
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}
		if err := rec.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "pw-cat record: %v\n", err)
			os.Exit(1)
		}
		defer rec.Process.Kill()
		raw := make([]byte, stepN*2)
		floats := make([]float32, stepN)
		for {
			if _, err := io.ReadFull(r, raw); err != nil {
				break
			}
			for i := 0; i < stepN; i++ {
				floats[i] = float32(int16(binary.LittleEndian.Uint16(raw[i*2:i*2+2]))) / 32768.0
			}
			prob, d, err := v.scoreChunk(floats)
			if err != nil {
				fmt.Fprintf(os.Stderr, "ANE exec: %v\n", err)
				os.Exit(1)
			}
			fmt.Printf("{\"ts\":%d,\"speech\":%v,\"prob\":%.3f,\"ane_ms\":%.3f}\n",
				time.Now().UnixMilli(), float64(prob) >= *thresh, prob, float64(d.Microseconds())/1000.0)
		}
	default:
		flag.Usage()
		os.Exit(2)
	}
}
