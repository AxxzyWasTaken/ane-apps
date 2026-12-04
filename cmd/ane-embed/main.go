// ane-embed: local semantic text embedding & search engine running
// sentence-transformers/all-MiniLM-L6-v2 (6-layer, 12-head, 384-dim Transformer)
// natively on Apple Silicon's Neural Engine (H16/H17) via VANE-compiled HWX.
package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"ane-apps/pkg/aneh16"
)

const (
	seqLen  = 32
	dim     = 384
	nLayers = 6
	clsID   = 101
	sepID   = 102
	unkID   = 100
	padID   = 0
)

type tokenizer struct {
	vocab map[string]int
}

func loadTokenizer(vocabPath string) (*tokenizer, error) {
	f, err := os.Open(vocabPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	v := make(map[string]int, 32000)
	sc := bufio.NewScanner(f)
	idx := 0
	for sc.Scan() {
		v[sc.Text()] = idx
		idx++
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return &tokenizer{vocab: v}, nil
}

func isPunct(r rune) bool {
	if (r >= 33 && r <= 47) || (r >= 58 && r <= 64) || (r >= 91 && r <= 96) || (r >= 123 && r <= 126) {
		return true
	}
	return unicode.IsPunct(r)
}

func basicTokenize(text string) []string {
	text = strings.ToLower(text)
	var words []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}
	for _, r := range text {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			flush()
		} else if isPunct(r) {
			flush()
			words = append(words, string(r))
		} else {
			cur.WriteRune(r)
		}
	}
	flush()
	return words
}

func (t *tokenizer) encode(text string) (ids [seqLen]int, nValid int) {
	out := []int{clsID}
	for _, w := range basicTokenize(text) {
		if len(out) >= seqLen-1 {
			break
		}
		if id, ok := t.vocab[w]; ok {
			out = append(out, id)
			continue
		}
		// Greedy longest-match WordPiece
		runes := []rune(w)
		start := 0
		var sub []int
		bad := false
		for start < len(runes) {
			end := len(runes)
			found := -1
			for end > start {
				piece := string(runes[start:end])
				if start > 0 {
					piece = "##" + piece
				}
				if id, ok := t.vocab[piece]; ok {
					found = id
					break
				}
				end--
			}
			if found < 0 {
				bad = true
				break
			}
			sub = append(sub, found)
			start = end
		}
		if bad {
			out = append(out, unkID)
		} else {
			for _, id := range sub {
				if len(out) >= seqLen-1 {
					break
				}
				out = append(out, id)
			}
		}
	}
	out = append(out, sepID)
	nValid = len(out)
	for i := 0; i < nValid && i < seqLen; i++ {
		ids[i] = out[i]
	}
	return ids, nValid
}

type miniLMEngine struct {
	tok     *tokenizer
	wordEmb []uint16  // [30522 * 384] fp16
	posType []float32 // [32 * 384] fp32
	lnW     []float32 // [384]
	lnB     []float32 // [384]
	layers  [nLayers]*aneh16.Program
	xIdx    [nLayers]int
	mIdx    [nLayers]int
	yIdx    [nLayers]int
	rowX    int
	rowM    int
}

func readF32File(path string) ([]float32, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	out := make([]float32, len(b)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4 : i*4+4]))
	}
	return out, nil
}

func readU16File(path string) ([]uint16, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	out := make([]uint16, len(b)/2)
	for i := range out {
		out[i] = binary.LittleEndian.Uint16(b[i*2 : i*2+2])
	}
	return out, nil
}

func loadMiniLM(modelDir string) (*miniLMEngine, error) {
	tok, err := loadTokenizer(filepath.Join(modelDir, "vocab.txt"))
	if err != nil {
		return nil, fmt.Errorf("vocab: %w", err)
	}
	embDir := filepath.Join(modelDir, "embed")
	wordEmb, err := readU16File(filepath.Join(embDir, "word_emb_f16.bin"))
	if err != nil {
		return nil, err
	}
	posType, err := readF32File(filepath.Join(embDir, "pos_type_f32.bin"))
	if err != nil {
		return nil, err
	}
	lnW, err := readF32File(filepath.Join(embDir, "ln_w_f32.bin"))
	if err != nil {
		return nil, err
	}
	lnB, err := readF32File(filepath.Join(embDir, "ln_b_f32.bin"))
	if err != nil {
		return nil, err
	}

	eng := &miniLMEngine{
		tok:     tok,
		wordEmb: wordEmb,
		posType: posType,
		lnW:     lnW,
		lnB:     lnB,
		rowX:    aneh16.RowStrideBytes(seqLen),
		rowM:    aneh16.RowStrideBytes(seqLen),
	}

	xBytes := uint64(aneh16.SurfaceBytes(dim, 1, seqLen))
	mBytes := uint64(aneh16.SurfaceBytes(1, 1, seqLen))
	for l := 0; l < nLayers; l++ {
		p, err := aneh16.LoadDir(filepath.Join(modelDir, fmt.Sprintf("layer_%d", l)))
		if err != nil {
			eng.Close()
			return nil, fmt.Errorf("load layer_%d: %w", l, err)
		}
		eng.layers[l] = p
		eng.xIdx[l], eng.mIdx[l], eng.yIdx[l] = -1, -1, -1
		for i := 0; i < p.NumSurfs; i++ {
			if p.Directions[i] == 2 {
				eng.yIdx[l] = i
			} else if p.Directions[i] == 1 {
				if p.Sizes[i] == xBytes && eng.xIdx[l] == -1 {
					eng.xIdx[l] = i
				} else if p.Sizes[i] == mBytes && eng.mIdx[l] == -1 {
					eng.mIdx[l] = i
				}
			}
		}
		if eng.xIdx[l] < 0 || eng.mIdx[l] < 0 || eng.yIdx[l] < 0 {
			eng.Close()
			return nil, fmt.Errorf("layer_%d: unexpected surfaces sizes=%v dirs=%v", l, p.Sizes, p.Directions)
		}
	}
	return eng, nil
}

func (e *miniLMEngine) Close() {
	for l := 0; l < nLayers; l++ {
		if e.layers[l] != nil {
			e.layers[l].Close()
			e.layers[l] = nil
		}
	}
}

func (e *miniLMEngine) embed(text string) ([dim]float32, time.Duration, int, error) {
	ids, nValid := e.tok.encode(text)
	// Build [1, 384, 1, 32] embedding tensor on host with embedding LayerNorm
	var emb [seqLen][dim]float32
	for t := 0; t < seqLen; t++ {
		tokID := ids[t]
		wOff := tokID * dim
		pOff := t * dim
		mean := float32(0)
		for c := 0; c < dim; c++ {
			v := aneh16.HalfToFloat32(e.wordEmb[wOff+c]) + e.posType[pOff+c]
			emb[t][c] = v
			mean += v
		}
		mean /= float32(dim)
		vr := float32(0)
		for c := 0; c < dim; c++ {
			d := emb[t][c] - mean
			vr += d * d
		}
		invStd := float32(1.0 / math.Sqrt(float64(vr/float32(dim))+1e-12))
		for c := 0; c < dim; c++ {
			emb[t][c] = (emb[t][c]-mean)*invStd*e.lnW[c] + e.lnB[c]
		}
	}

	// Write input x [1, 384, 1, 32] to layer 0 and attn_mask [1, 1, 1, 32] to all 6 layers
	in0 := e.layers[0].Surfaces[e.xIdx[0]]
	for c := 0; c < dim; c++ {
		cOff := c * e.rowX
		for t := 0; t < seqLen; t++ {
			aneh16.PutHalf(in0, cOff+t*2, aneh16.Float32ToHalf(emb[t][c]))
		}
	}
	var maskH [seqLen]uint16
	zeroH := aneh16.Float32ToHalf(0.0)
	negH := aneh16.Float32ToHalf(-1000.0)
	for t := 0; t < seqLen; t++ {
		if t < nValid {
			maskH[t] = zeroH
		} else {
			maskH[t] = negH
		}
	}
	for l := 0; l < nLayers; l++ {
		ms := e.layers[l].Surfaces[e.mIdx[l]]
		for t := 0; t < seqLen; t++ {
			aneh16.PutHalf(ms, t*2, maskH[t])
		}
	}

	// Execute all 6 Transformer layers on the ANE
	var aneDur time.Duration
	xSize := dim * e.rowX
	for l := 0; l < nLayers; l++ {
		t0 := time.Now()
		if err := e.layers[l].Exec(); err != nil {
			return [dim]float32{}, aneDur, nValid, fmt.Errorf("layer_%d exec: %w", l, err)
		}
		aneDur += time.Since(t0)
		if l+1 < nLayers {
			copy(e.layers[l+1].Surfaces[e.xIdx[l+1]][:xSize], e.layers[l].Surfaces[e.yIdx[l]][:xSize])
		}
	}

	// Masked mean pooling over valid tokens + L2 normalization
	outLast := e.layers[nLayers-1].Surfaces[e.yIdx[nLayers-1]]
	var vec [dim]float32
	normSq := float64(0)
	invN := float32(1.0 / float64(max(nValid, 1)))
	for c := 0; c < dim; c++ {
		cOff := c * e.rowX
		sum := float32(0)
		for t := 0; t < nValid; t++ {
			sum += aneh16.HalfToFloat32(aneh16.GetHalf(outLast, cOff+t*2))
		}
		v := sum * invN
		vec[c] = v
		normSq += float64(v) * float64(v)
	}
	invNorm := float32(1.0 / math.Sqrt(math.Max(normSq, 1e-12)))
	for c := 0; c < dim; c++ {
		vec[c] *= invNorm
	}
	return vec, aneDur, nValid, nil
}

func cosine(a, b [dim]float32) float64 {
	s := 0.0
	for i := 0; i < dim; i++ {
		s += float64(a[i]) * float64(b[i])
	}
	return s
}

type chunk struct {
	File string
	Line int
	Text string
}

func collectChunks(target string) ([]chunk, error) {
	info, err := os.Stat(target)
	if err != nil {
		return nil, err
	}
	var files []string
	if !info.IsDir() {
		files = []string{target}
	} else {
		filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				name := d.Name()
				if strings.HasPrefix(name, ".") || name == "node_modules" || name == "build" || name == "target" {
					return filepath.SkipDir
				}
				return nil
			}
			ext := strings.ToLower(filepath.Ext(p))
			if ext == ".md" || ext == ".txt" || ext == ".rst" || ext == ".org" {
				files = append(files, p)
			}
			return nil
		})
	}
	var out []chunk
	for _, fp := range files {
		b, err := os.ReadFile(fp)
		if err != nil {
			continue
		}
		lines := strings.Split(string(b), "\n")
		var cur []string
		startLine := 1
		flush := func() {
			txt := strings.TrimSpace(strings.Join(cur, " "))
			if len(txt) >= 24 {
				// Split very long lines into ~220-char windows
				for off := 0; off < len(txt); off += 200 {
					end := min(len(txt), off+240)
					seg := strings.TrimSpace(txt[off:end])
					if len(seg) >= 24 {
						out = append(out, chunk{File: fp, Line: startLine, Text: seg})
					}
					if end == len(txt) {
						break
					}
				}
			}
			cur = nil
		}
		for i, ln := range lines {
			t := strings.TrimSpace(ln)
			if t == "" || strings.HasPrefix(t, "#") {
				flush()
				startLine = i + 1
				if strings.HasPrefix(t, "#") {
					cur = append(cur, t)
				}
			} else {
				if len(cur) == 0 {
					startLine = i + 1
				}
				cur = append(cur, t)
				if len(cur) >= 3 {
					flush()
				}
			}
		}
		flush()
	}
	return out, nil
}

func main() {
	modelDir := flag.String("model", "/usr/local/share/ane-apps/minilm", "VANE-compiled all-MiniLM-L6-v2 H16 directory")
	topK := flag.Int("top", 5, "number of results for search")
	asJSON := flag.Bool("json", false, "output JSON")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage:\n  ane-embed [flags] embed <text>\n  ane-embed [flags] sim <textA> <textB>\n  ane-embed [flags] search <file-or-dir> <query>\n\nFlags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() < 2 {
		flag.Usage()
		os.Exit(2)
	}

	tLoad := time.Now()
	eng, err := loadMiniLM(*modelDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load all-MiniLM-L6-v2 ANE: %v\n", err)
		os.Exit(1)
	}
	defer eng.Close()
	loadDur := time.Since(tLoad)

	switch flag.Arg(0) {
	case "embed":
		vec, aneDur, nTok, err := eng.embed(strings.Join(flag.Args()[1:], " "))
		if err != nil {
			fmt.Fprintf(os.Stderr, "embed failed: %v\n", err)
			os.Exit(1)
		}
		if *asJSON {
			json.NewEncoder(os.Stdout).Encode(map[string]any{
				"chip":    fmt.Sprintf("H%d", eng.layers[0].ChipFamily),
				"tokens":  nTok,
				"ane_ms":  float64(aneDur.Microseconds()) / 1000.0,
				"load_ms": float64(loadDur.Microseconds()) / 1000.0,
				"vector":  vec[:],
			})
		} else {
			fmt.Printf("ane-embed: 6-layer MiniLM-L6-v2 | chip=H%d in_place=%v | tokens=%d ane=%.2f ms (load=%.1f ms)\n  vec[0..7]=%v\n",
				eng.layers[0].ChipFamily, eng.layers[0].InPlace, nTok,
				float64(aneDur.Microseconds())/1000.0, float64(loadDur.Microseconds())/1000.0, vec[:8])
		}
	case "sim":
		if flag.NArg() != 3 {
			flag.Usage()
			os.Exit(2)
		}
		va, da, _, err := eng.embed(flag.Arg(1))
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}
		vb, db, _, err := eng.embed(flag.Arg(2))
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}
		fmt.Printf("cosine_sim=%.4f | ane=%.2f ms (2 embeddings, chip=H%d in_place=%v)\n",
			cosine(va, vb), float64((da+db).Microseconds())/1000.0, eng.layers[0].ChipFamily, eng.layers[0].InPlace)
	case "search":
		if flag.NArg() < 3 {
			flag.Usage()
			os.Exit(2)
		}
		target := flag.Arg(1)
		query := strings.Join(flag.Args()[2:], " ")
		chunks, err := collectChunks(target)
		if err != nil {
			fmt.Fprintf(os.Stderr, "scan %s: %v\n", target, err)
			os.Exit(1)
		}
		qv, qd, _, err := eng.embed(query)
		if err != nil {
			fmt.Fprintf(os.Stderr, "query embed: %v\n", err)
			os.Exit(1)
		}
		type hit struct {
			Score float64 `json:"score"`
			File  string  `json:"file"`
			Line  int     `json:"line"`
			Text  string  `json:"text"`
		}
		hits := make([]hit, 0, len(chunks))
		totalANE := qd
		for _, ch := range chunks {
			cv, cd, _, err := eng.embed(ch.Text)
			if err != nil {
				fmt.Fprintf(os.Stderr, "embed chunk: %v\n", err)
				os.Exit(1)
			}
			totalANE += cd
			hits = append(hits, hit{Score: cosine(qv, cv), File: ch.File, Line: ch.Line, Text: ch.Text})
		}
		sort.Slice(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
		if len(hits) > *topK {
			hits = hits[:*topK]
		}
		if *asJSON {
			json.NewEncoder(os.Stdout).Encode(map[string]any{
				"query":    query,
				"chunks":   len(chunks),
				"ane_ms":   float64(totalANE.Microseconds()) / 1000.0,
				"chip":     fmt.Sprintf("H%d", eng.layers[0].ChipFamily),
				"in_place": eng.layers[0].InPlace,
				"hits":     hits,
			})
		} else {
			fmt.Printf("ane-embed search: %d passages embedded on H%d ANE (in_place=%v) in %.1f ms (%.2f ms/passage)\n",
				len(chunks), eng.layers[0].ChipFamily, eng.layers[0].InPlace,
				float64(totalANE.Microseconds())/1000.0,
				float64(totalANE.Microseconds())/1000.0/math.Max(float64(len(chunks)+1), 1))
			for i, h := range hits {
				snippet := h.Text
				if len(snippet) > 140 {
					snippet = snippet[:140] + "..."
				}
				fmt.Printf("  #%d [%.3f] %s:%d — %s\n", i+1, h.Score, filepath.Base(h.File), h.Line, snippet)
			}
		}
	default:
		flag.Usage()
		os.Exit(2)
	}
}
