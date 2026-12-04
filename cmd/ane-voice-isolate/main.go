// ane-voice-isolate: real-time & offline AI voice isolation running on Apple
// Silicon's Neural Engine (H16/H17) via VANE-compiled spectral masking CNN.
package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"math"
	"math/cmplx"
	"os"
	"os/exec"
	"sort"
	"time"

	"ane-apps/pkg/aneh16"
)

const (
	sr      = 16000
	nFFT    = 512
	nBins   = nFFT/2 + 1
	hop     = 256
	nBands  = 64
	tFrames = 16
)

func fftRadix2(a []complex128, invert bool) {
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
		ang := 2 * math.Pi / float64(l)
		if !invert {
			ang = -ang
		}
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
	if invert {
		inv := complex(1.0/float64(n), 0)
		for i := range a {
			a[i] *= inv
		}
	}
}

func makeFilterbank() (fb [nBands][nBins]float32, fbInv [nBins][nBands]float32) {
	hz2mel := func(f float64) float64 { return 2595.0 * math.Log10(1.0+f/700.0) }
	mel2hz := func(m float64) float64 { return 700.0 * (math.Pow(10.0, m/2595.0) - 1.0) }
	m0 := hz2mel(50.0)
	m1 := hz2mel(float64(sr)/2.0 - 100.0)
	var hz [nBands + 2]float64
	for i := 0; i < nBands+2; i++ {
		hz[i] = mel2hz(m0 + (m1-m0)*float64(i)/float64(nBands+1))
	}
	var raw [nBands][nBins]float64
	var colSum [nBins]float64
	for i := 0; i < nBands; i++ {
		lo, mid, hi := hz[i], hz[i+1], hz[i+2]
		rowSum := 0.0
		for b := 0; b < nBins; b++ {
			f := float64(b) * (float64(sr) / float64(nFFT))
			up := (f - lo) / math.Max(mid-lo, 1e-6)
			dn := (hi - f) / math.Max(hi-mid, 1e-6)
			v := math.Max(0, math.Min(up, dn))
			raw[i][b] = v
			rowSum += v
			colSum[b] += v
		}
		if rowSum < 1e-6 {
			rowSum = 1e-6
		}
		for b := 0; b < nBins; b++ {
			fb[i][b] = float32(raw[i][b] / rowSum)
		}
	}
	for b := 0; b < nBins; b++ {
		cs := math.Max(colSum[b], 1e-6)
		for i := 0; i < nBands; i++ {
			fbInv[b][i] = float32(raw[i][b] / cs)
		}
	}
	return
}

func makeHann() [nFFT]float64 {
	var w [nFFT]float64
	for i := 0; i < nFFT; i++ {
		w[i] = 0.5 - 0.5*math.Cos(2*math.Pi*float64(i)/float64(nFFT))
	}
	return w
}

type wavData struct {
	sampleRate int
	channels   int
	samples    []float32 // mono float32 in [-1, 1]
}

func readWAV(path string) (wavData, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return wavData{}, err
	}
	if len(b) < 44 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return wavData{}, fmt.Errorf("not a valid RIFF/WAVE file")
	}
	var rate, ch, bits int
	var pcm []byte
	pos := 12
	for pos+8 <= len(b) {
		id := string(b[pos : pos+4])
		sz := int(binary.LittleEndian.Uint32(b[pos+4 : pos+8]))
		pos += 8
		if pos+sz > len(b) {
			sz = len(b) - pos
		}
		switch id {
		case "fmt ":
			if sz >= 16 {
				ch = int(binary.LittleEndian.Uint16(b[pos+2 : pos+4]))
				rate = int(binary.LittleEndian.Uint32(b[pos+4 : pos+8]))
				bits = int(binary.LittleEndian.Uint16(b[pos+14 : pos+16]))
			}
		case "data":
			pcm = b[pos : pos+sz]
		}
		pos += sz + (sz & 1)
	}
	if pcm == nil || bits != 16 || ch < 1 || rate <= 0 {
		return wavData{}, fmt.Errorf("unsupported WAV (need 16-bit PCM, got rate=%d ch=%d bits=%d)", rate, ch, bits)
	}
	nFrames := len(pcm) / (2 * ch)
	mono := make([]float32, nFrames)
	for i := 0; i < nFrames; i++ {
		sum := float32(0)
		for c := 0; c < ch; c++ {
			off := (i*ch + c) * 2
			s := int16(binary.LittleEndian.Uint16(pcm[off : off+2]))
			sum += float32(s) / 32768.0
		}
		mono[i] = sum / float32(ch)
	}
	return wavData{sampleRate: rate, channels: ch, samples: mono}, nil
}

func writeWAV(path string, rate int, samples []float32) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	dataBytes := uint32(len(samples) * 2)
	var hdr [44]byte
	copy(hdr[0:4], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:8], 36+dataBytes)
	copy(hdr[8:12], "WAVE")
	copy(hdr[12:16], "fmt ")
	binary.LittleEndian.PutUint32(hdr[16:20], 16)
	binary.LittleEndian.PutUint16(hdr[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(hdr[22:24], 1) // mono
	binary.LittleEndian.PutUint32(hdr[24:28], uint32(rate))
	binary.LittleEndian.PutUint32(hdr[28:32], uint32(rate*2))
	binary.LittleEndian.PutUint16(hdr[32:34], 2)
	binary.LittleEndian.PutUint16(hdr[34:36], 16)
	copy(hdr[36:40], "data")
	binary.LittleEndian.PutUint32(hdr[40:44], dataBytes)
	if _, err := f.Write(hdr[:]); err != nil {
		return err
	}
	buf := make([]byte, len(samples)*2)
	for i, s := range samples {
		if s > 0.9999 {
			s = 0.9999
		} else if s < -0.9999 {
			s = -0.9999
		}
		v := int16(math.Round(float64(s) * 32767.0))
		binary.LittleEndian.PutUint16(buf[i*2:i*2+2], uint16(v))
	}
	_, err = f.Write(buf)
	return err
}

func resampleLinear(in []float32, srcRate, dstRate int) []float32 {
	if srcRate == dstRate {
		return in
	}
	outLen := int(math.Round(float64(len(in)) * float64(dstRate) / float64(srcRate)))
	out := make([]float32, outLen)
	ratio := float64(srcRate) / float64(dstRate)
	for i := 0; i < outLen; i++ {
		pos := float64(i) * ratio
		i0 := int(pos)
		frac := float32(pos - float64(i0))
		i1 := i0 + 1
		if i0 >= len(in) {
			i0 = len(in) - 1
		}
		if i1 >= len(in) {
			i1 = len(in) - 1
		}
		out[i] = in[i0]*(1-frac) + in[i1]*frac
	}
	return out
}

type isolator struct {
	prog    *aneh16.Program
	inSurf  []byte
	outSurf []byte
	row     int
	plane   int
	fb      [nBands][nBins]float32
	fbInv   [nBins][nBands]float32
	hann    [nFFT]float64
	str     float32
}

func newIsolator(modelDir string, strength float32) (*isolator, error) {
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
	fb, fbInv := makeFilterbank()
	row := aneh16.RowStrideBytes(tFrames)
	return &isolator{
		prog:    prog,
		inSurf:  prog.Surfaces[inIdx],
		outSurf: prog.Surfaces[outIdx],
		row:     row,
		plane:   nBands * row,
		fb:      fb,
		fbInv:   fbInv,
		hann:    makeHann(),
		str:     strength,
	}, nil
}

func (iso *isolator) Close() { iso.prog.Close() }

func (iso *isolator) processBuffer(x []float32) ([]float32, time.Duration, int, error) {
	// Pad ends by hop for clean overlap-add
	nFrames := (len(x) + hop - 1) / hop
	if nFrames < 1 {
		return x, 0, 0, nil
	}
	specs := make([][nBins]complex128, nFrames)
	bandLog := make([][nBands]float32, nFrames)
	var fftBuf [nFFT]complex128
	for t := 0; t < nFrames; t++ {
		start := t*hop - hop
		for i := 0; i < nFFT; i++ {
			idx := start + i
			v := 0.0
			if idx >= 0 && idx < len(x) {
				v = float64(x[idx])
			}
			fftBuf[i] = complex(v*iso.hann[i], 0)
		}
		fftRadix2(fftBuf[:], false)
		var mag [nBins]float32
		for b := 0; b < nBins; b++ {
			specs[t][b] = fftBuf[b]
			mag[b] = float32(cmplx.Abs(fftBuf[b])) / float32(nFFT) * 2.0
		}
		for m := 0; m < nBands; m++ {
			sum := float32(0)
			for b := 0; b < nBins; b++ {
				sum += iso.fb[m][b] * mag[b]
			}
			bandLog[t][m] = float32(math.Log1p(float64(sum)*8.0) / 4.0)
		}
	}

	// Estimate per-band 20th-percentile noise floor
	var floor [nBands]float32
	tmp := make([]float64, nFrames)
	for m := 0; m < nBands; m++ {
		for t := 0; t < nFrames; t++ {
			tmp[t] = float64(bandLog[t][m])
		}
		sort.Float64s(tmp)
		floor[m] = float32(tmp[int(0.20*float64(nFrames-1))])
	}

	// Run ANE CNN in chunks of tFrames
	masks := make([][nBands]float32, nFrames)
	var aneDur time.Duration
	chunks := 0
	for st := 0; st < nFrames; st += tFrames {
		chunks++
		for m := 0; m < nBands; m++ {
			rOff := m * iso.row
			for dt := 0; dt < tFrames; dt++ {
				ti := st + dt
				if ti >= nFrames {
					ti = nFrames - 1
				}
				lm := bandLog[ti][m]
				snr := lm - floor[m]
				aneh16.PutHalf(iso.inSurf, rOff+dt*2, aneh16.Float32ToHalf(lm))
				aneh16.PutHalf(iso.inSurf, iso.plane+rOff+dt*2, aneh16.Float32ToHalf(snr))
			}
		}
		t0 := time.Now()
		if err := iso.prog.Exec(); err != nil {
			return nil, aneDur, chunks, err
		}
		aneDur += time.Since(t0)
		for m := 0; m < nBands; m++ {
			rOff := m * iso.row
			for dt := 0; dt < tFrames && st+dt < nFrames; dt++ {
				val := aneh16.HalfToFloat32(aneh16.GetHalf(iso.outSurf, rOff+dt*2))
				if val < 0.04 {
					val = 0.04
				} else if val > 1.0 {
					val = 1.0
				}
				// Blend with strength
				masks[st+dt][m] = 1.0 - iso.str*(1.0-val)
			}
		}
	}

	// ISTFT with overlap-add
	out := make([]float32, len(x)+nFFT)
	norm := make([]float32, len(x)+nFFT)
	for t := 0; t < nFrames; t++ {
		for b := 0; b < nBins; b++ {
			g := float32(0)
			for m := 0; m < nBands; m++ {
				g += iso.fbInv[b][m] * masks[t][m]
			}
			fftBuf[b] = specs[t][b] * complex(float64(g), 0)
			if b > 0 && b < nFFT/2 {
				fftBuf[nFFT-b] = cmplx.Conj(fftBuf[b])
			}
		}
		fftRadix2(fftBuf[:], true)
		start := t*hop - hop
		for i := 0; i < nFFT; i++ {
			idx := start + i
			if idx >= 0 && idx < len(out) {
				w := float32(iso.hann[i])
				out[idx] += float32(real(fftBuf[i])) * w
				norm[idx] += w * w
			}
		}
	}
	res := make([]float32, len(x))
	for i := range res {
		if norm[i] > 1e-6 {
			res[i] = out[i] / norm[i]
		}
	}
	return res, aneDur, chunks, nil
}

func runLive(iso *isolator) error {
	// Stream 16 kHz s16le mono from default PipeWire mic into an on-demand
	// virtual PipeWire source ("ANE Voice Isolated Mic") via pw-cat.
	rec := exec.Command("pw-cat", "--record", "--raw", "--rate", "16000", "--channels", "1", "--format", "s16", "-")
	play := exec.Command("pw-cat", "--playback", "--raw", "--rate", "16000", "--channels", "1", "--format", "s16",
		"--media-type", "Audio", "--media-category", "Capture", "--media-role", "Communication",
		"--properties", "node.name=ane-voice-isolated-mic node.description=\"ANE Voice Isolated Mic\" media.class=Audio/Source", "-")
	rPipe, err := rec.StdoutPipe()
	if err != nil {
		return err
	}
	wPipe, err := play.StdinPipe()
	if err != nil {
		return err
	}
	if err := rec.Start(); err != nil {
		return fmt.Errorf("start pw-cat record: %w", err)
	}
	if err := play.Start(); err != nil {
		rec.Process.Kill()
		return fmt.Errorf("start pw-cat virtual source: %w", err)
	}
	defer func() {
		wPipe.Close()
		rec.Process.Kill()
		play.Process.Kill()
	}()
	fmt.Fprintf(os.Stderr, "ane-voice-isolate: live PipeWire virtual source 'ANE Voice Isolated Mic' active (chip=H%d, in_place=%v)\n",
		iso.prog.ChipFamily, iso.prog.InPlace)

	chunkSamples := hop * tFrames // 256 ms block
	rawIn := make([]byte, chunkSamples*2)
	rawOut := make([]byte, chunkSamples*2)
	floats := make([]float32, chunkSamples)
	for {
		if _, err := io.ReadFull(rPipe, rawIn); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		for i := 0; i < chunkSamples; i++ {
			floats[i] = float32(int16(binary.LittleEndian.Uint16(rawIn[i*2:i*2+2]))) / 32768.0
		}
		clean, _, _, err := iso.processBuffer(floats)
		if err != nil {
			return err
		}
		for i := 0; i < chunkSamples; i++ {
			s := clean[i]
			if s > 0.9999 {
				s = 0.9999
			} else if s < -0.9999 {
				s = -0.9999
			}
			binary.LittleEndian.PutUint16(rawOut[i*2:i*2+2], uint16(int16(math.Round(float64(s)*32767.0))))
		}
		if _, err := wPipe.Write(rawOut); err != nil {
			return err
		}
	}
}

func main() {
	modelDir := flag.String("model", "/usr/local/share/ane-apps/voice-isolate", "VANE-compiled H16 voice-isolate model dir")
	strength := flag.Float64("strength", 0.92, "noise suppression strength (0.0..1.0)")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage:\n  ane-voice-isolate [flags] denoise <in.wav> <out.wav>\n  ane-voice-isolate [flags] live\n\nFlags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() < 1 {
		flag.Usage()
		os.Exit(2)
	}
	iso, err := newIsolator(*modelDir, float32(*strength))
	if err != nil {
		fmt.Fprintf(os.Stderr, "load ANE voice-isolate model: %v\n", err)
		os.Exit(1)
	}
	defer iso.Close()

	switch flag.Arg(0) {
	case "denoise":
		if flag.NArg() != 3 {
			flag.Usage()
			os.Exit(2)
		}
		wav, err := readWAV(flag.Arg(1))
		if err != nil {
			fmt.Fprintf(os.Stderr, "read wav: %v\n", err)
			os.Exit(1)
		}
		in16 := resampleLinear(wav.samples, wav.sampleRate, sr)
		t0 := time.Now()
		out16, aneDur, chunks, err := iso.processBuffer(in16)
		tot := time.Since(t0)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ANE exec failed: %v\n", err)
			os.Exit(1)
		}
		out := resampleLinear(out16, sr, wav.sampleRate)
		if err := writeWAV(flag.Arg(2), wav.sampleRate, out); err != nil {
			fmt.Fprintf(os.Stderr, "write wav: %v\n", err)
			os.Exit(1)
		}
		durSec := float64(len(in16)) / float64(sr)
		fmt.Printf("ane-voice-isolate: %.2fs audio (%d Hz) | chip=H%d in_place=%v | chunks=%d ane=%.2f ms (%.0fx realtime) total=%.2f ms -> %s\n",
			durSec, wav.sampleRate, iso.prog.ChipFamily, iso.prog.InPlace, chunks,
			float64(aneDur.Microseconds())/1000.0,
			(durSec*1000.0)/math.Max(float64(aneDur.Microseconds())/1000.0, 1e-3),
			float64(tot.Microseconds())/1000.0, flag.Arg(2))
	case "live":
		if err := runLive(iso); err != nil {
			fmt.Fprintf(os.Stderr, "live mode error: %v\n", err)
			os.Exit(1)
		}
	default:
		flag.Usage()
		os.Exit(2)
	}
}
