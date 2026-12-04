package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unsafe"
)

const (
	embedDim     = 1024
	indexMagic   = "ANESP01\x00"
	maxFileBytes = 25 * 1024 * 1024
)

type IndexItem struct {
	ID       string    `json:"id"`
	Title    string    `json:"title"`
	Subtitle string    `json:"subtitle"`
	Path     string    `json:"path"`
	Category string    `json:"category"` // apps, commands, images, videos, docs, files
	Mime     string    `json:"mime"`
	Snippet  string    `json:"snippet"`
	Thumb    string    `json:"thumb"`
	Icon     string    `json:"icon"`
	Exec     string    `json:"exec"`
	Size     int64     `json:"size_bytes"`
	Mtime    int64     `json:"mtime"`
	HasVec   bool      `json:"-"`
	Vec      []float32 `json:"-"` // L2-normalized 1024-dim Clipstral embedding
}

type SearchResult struct {
	ID          string  `json:"id"`
	Title       string  `json:"title"`
	Subtitle    string  `json:"subtitle"`
	Path        string  `json:"path"`
	Category    string  `json:"category"`
	Mime        string  `json:"mime"`
	Score       float64 `json:"score"`
	MatchReason string  `json:"match_reason"`
	Snippet     string  `json:"snippet"`
	CopyText    string  `json:"copy_text,omitempty"`
	Thumb       string  `json:"thumb"`
	Icon        string  `json:"icon"`
	Exec        string  `json:"exec"`
	SizeBytes   int64   `json:"size_bytes"`
	Mtime       int64   `json:"mtime"`
}

type Request struct {
	Op       string `json:"op"`
	Query    string `json:"query"`
	Category string `json:"category"`
	Limit    int    `json:"limit"`
	Action   string `json:"action"`
	ID       string `json:"id,omitempty"`
	Path     string `json:"path"`
	Exec     string `json:"exec"`
	Text     string `json:"text,omitempty"`
	URL      string `json:"url,omitempty"`
}

type FrecencyEntry struct {
	Count    int   `json:"count"`
	LastUsed int64 `json:"last_used"`
}

type Daemon struct {
	home         string
	clipstralURL string
	sockPath     string
	indexPath    string
	frecencyPath string
	thumbDir     string
	httpClient   *http.Client

	mu            sync.RWMutex
	items         map[string]*IndexItem
	queryCache    map[string][]float32
	queryCacheOrd []string

	frecMu     sync.RWMutex
	frecSaveMu sync.Mutex
	frecency   map[string]FrecencyEntry

	stateMu          sync.RWMutex
	clipstralReady   bool
	indexing         bool
	indexDone        int
	indexTotal       int
	currentFile      string
	lastUsed         time.Time
	gamePaused       bool
	clipStarting     bool
	disableSystemctl bool
	pendingMu        sync.Mutex
	pendingPaths     map[string]bool
	reindexCh        chan struct{}
	fileEventCh      chan string
}

func newDaemon(home, clipstralURL, sockPath, dataDir, thumbDir string) *Daemon {
	return &Daemon{
		home:         home,
		clipstralURL: strings.TrimRight(clipstralURL, "/"),
		sockPath:     sockPath,
		indexPath:    filepath.Join(dataDir, "index.bin"),
		frecencyPath: filepath.Join(dataDir, "frecency.json"),
		thumbDir:     thumbDir,
		httpClient:   &http.Client{Timeout: 60 * time.Second},
		items:        make(map[string]*IndexItem),
		queryCache:   make(map[string][]float32),
		frecency:     make(map[string]FrecencyEntry),
		pendingPaths: make(map[string]bool),
		reindexCh:    make(chan struct{}, 2),
		fileEventCh:  make(chan string, 512),
	}
}

// isGameRunning scans /proc/*/comm (and cmdline for Proton/FEX/Sober/Steam games)
// so Clipstral NEVER touches Vulkan GPU or H16 ANE while a game is running.
func isGameRunning() bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if len(name) == 0 || name[0] < '0' || name[0] > '9' {
			continue
		}
		commB, err := os.ReadFile(filepath.Join("/proc", name, "comm"))
		if err != nil {
			continue
		}
		comm := strings.ToLower(strings.TrimSpace(string(commB)))
		switch comm {
		case "fexinterpreter", "wine64-preload", "wine-preloader", "wineserver",
			"sober", "gamescope", "cs2", "scpsl.exe", "reaper", "lutris-wrapper":
			return true
		}
		if strings.HasSuffix(comm, ".exe") {
			return true
		}
		if len(comm) == 15 {
			if cmdB, err := os.ReadFile(filepath.Join("/proc", name, "cmdline")); err == nil && len(cmdB) > 0 {
				arg0 := strings.ToLower(strings.SplitN(string(cmdB), "\x00", 2)[0])
				if idx := strings.LastIndexAny(arg0, `/\`); idx >= 0 {
					arg0 = arg0[idx+1:]
				}
				if strings.HasSuffix(arg0, ".exe") {
					return true
				}
			}
		}
		if comm == "java" {
			if cmdB, err := os.ReadFile(filepath.Join("/proc", name, "cmdline")); err == nil {
				cmdL := strings.ToLower(string(cmdB))
				if strings.Contains(cmdL, "minecraft") || strings.Contains(cmdL, "lwjgl") || strings.Contains(cmdL, "prismlauncher") {
					return true
				}
			}
		}
	}
	return false
}

func (d *Daemon) touchClipstral() {
	d.stateMu.Lock()
	d.lastUsed = time.Now()
	d.stateMu.Unlock()
}

func (d *Daemon) stopClipstral(reason string) {
	if d.disableSystemctl {
		d.stateMu.Lock()
		d.clipstralReady = false
		d.lastUsed = time.Time{}
		d.stateMu.Unlock()
		return
	}
	if !unitActive("ane-clipstral.service") {
		d.stateMu.Lock()
		d.clipstralReady = false
		d.lastUsed = time.Time{}
		d.stateMu.Unlock()
		return
	}
	log.Printf("ane-spotlightd: stopping ane-clipstral.service (%s)", reason)
	_ = exec.Command("systemctl", "--user", "stop", "ane-clipstral.service").Run()
	d.stateMu.Lock()
	d.clipstralReady = false
	d.lastUsed = time.Time{}
	d.stateMu.Unlock()
}

// ensureClipstralAsync starts ane-clipstral.service on demand when no game is running.
func (d *Daemon) ensureClipstralAsync() {
	if d.disableSystemctl {
		return
	}
	if isGameRunning() {
		d.stateMu.Lock()
		d.gamePaused = true
		d.stateMu.Unlock()
		return
	}
	d.touchClipstral()
	d.stateMu.Lock()
	if d.clipstralReady || d.clipStarting {
		d.stateMu.Unlock()
		return
	}
	d.clipStarting = true
	d.stateMu.Unlock()

	go func() {
		defer func() {
			d.stateMu.Lock()
			d.clipStarting = false
			d.stateMu.Unlock()
		}()
		if isGameRunning() {
			return
		}
		if !unitActive("ane-clipstral.service") {
			log.Printf("ane-spotlightd: starting ane-clipstral.service on demand")
			if err := exec.Command("systemctl", "--user", "start", "ane-clipstral.service").Run(); err != nil {
				log.Printf("ane-spotlightd: start ane-clipstral failed: %v", err)
				return
			}
		}
		for i := 0; i < 20; i++ {
			if isGameRunning() {
				d.stopClipstral("game started during warmup")
				return
			}
			if d.checkClipstralHealth() {
				d.touchClipstral()
				return
			}
			time.Sleep(1 * time.Second)
		}
	}()
}

// ensureClipstralSync waits up to maxWait for on-demand Clipstral startup (aborts if game starts).
func (d *Daemon) ensureClipstralSync(maxWait time.Duration) bool {
	if d.disableSystemctl {
		return false
	}
	if isGameRunning() {
		d.stopClipstral("game active")
		return false
	}
	d.touchClipstral()
	if d.checkClipstralHealth() {
		return true
	}
	d.ensureClipstralAsync()
	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		if isGameRunning() {
			d.stopClipstral("game started")
			return false
		}
		if d.checkClipstralHealth() {
			d.touchClipstral()
			return true
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false
}

// --- FP16 helpers for compact persistent index ---
func f32ToF16(f float32) uint16 {
	b := math.Float32bits(f)
	sign := uint16((b >> 16) & 0x8000)
	exp := int((b>>23)&0xff) - 127 + 15
	frac := b & 0x7fffff
	if exp <= 0 {
		if exp < -10 {
			return sign
		}
		frac |= 0x800000
		shift := uint(14 - exp)
		return sign | uint16(frac>>shift)
	}
	if exp >= 31 {
		return sign | 0x7c00
	}
	return sign | uint16(exp<<10) | uint16((frac+0x1000)>>13)
}

func f16ToF32(h uint16) float32 {
	sign := uint32(h&0x8000) << 16
	exp := uint32((h >> 10) & 0x1f)
	frac := uint32(h & 0x3ff)
	if exp == 0 {
		if frac == 0 {
			return math.Float32frombits(sign)
		}
		exp = 1
		for (frac & 0x400) == 0 {
			frac <<= 1
			exp--
		}
		frac &= 0x3ff
		return math.Float32frombits(sign | ((exp + 127 - 15) << 23) | (frac << 13))
	}
	if exp == 31 {
		return math.Float32frombits(sign | 0x7f800000 | (frac << 13))
	}
	return math.Float32frombits(sign | ((exp + 127 - 15) << 23) | (frac << 13))
}

func normalizeVec(v []float32) []float32 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum <= 0 {
		return v
	}
	inv := float32(1.0 / math.Sqrt(sum))
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = x * inv
	}
	return out
}

func dotProduct(a, b []float32) float64 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	var s float64
	for i := 0; i < n; i++ {
		s += float64(a[i]) * float64(b[i])
	}
	return s
}

func (d *Daemon) saveIndex() error {
	d.mu.RLock()
	items := make([]*IndexItem, 0, len(d.items))
	for _, it := range d.items {
		items = append(items, it)
	}
	d.mu.RUnlock()

	if err := os.MkdirAll(filepath.Dir(d.indexPath), 0o755); err != nil {
		return err
	}
	tmp := d.indexPath + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	bw := bufio.NewWriterSize(f, 1<<20)
	if _, err := bw.WriteString(indexMagic); err != nil {
		f.Close()
		return err
	}
	if err := binary.Write(bw, binary.LittleEndian, uint32(len(items))); err != nil {
		f.Close()
		return err
	}
	var f16buf [embedDim * 2]byte
	for _, it := range items {
		meta, err := json.Marshal(it)
		if err != nil {
			f.Close()
			return err
		}
		if err := binary.Write(bw, binary.LittleEndian, uint32(len(meta))); err != nil {
			f.Close()
			return err
		}
		if _, err := bw.Write(meta); err != nil {
			f.Close()
			return err
		}
		var has byte
		if it.HasVec && len(it.Vec) == embedDim {
			has = 1
		}
		if err := bw.WriteByte(has); err != nil {
			f.Close()
			return err
		}
		if has == 1 {
			for i := 0; i < embedDim; i++ {
				binary.LittleEndian.PutUint16(f16buf[i*2:], f32ToF16(it.Vec[i]))
			}
			if _, err := bw.Write(f16buf[:]); err != nil {
				f.Close()
				return err
			}
		}
	}
	if err := bw.Flush(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, d.indexPath)
}

func (d *Daemon) loadIndex() {
	f, err := os.Open(d.indexPath)
	if err != nil {
		return
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 1<<20)
	magic := make([]byte, len(indexMagic))
	if _, err := io.ReadFull(br, magic); err != nil || string(magic) != indexMagic {
		return
	}
	var count uint32
	if err := binary.Read(br, binary.LittleEndian, &count); err != nil {
		return
	}
	loaded := make(map[string]*IndexItem, count)
	var f16buf [embedDim * 2]byte
	for i := uint32(0); i < count; i++ {
		var mlen uint32
		if err := binary.Read(br, binary.LittleEndian, &mlen); err != nil {
			break
		}
		meta := make([]byte, mlen)
		if _, err := io.ReadFull(br, meta); err != nil {
			break
		}
		var it IndexItem
		if err := json.Unmarshal(meta, &it); err != nil {
			continue
		}
		has, err := br.ReadByte()
		if err != nil {
			break
		}
		if has == 1 {
			if _, err := io.ReadFull(br, f16buf[:]); err != nil {
				break
			}
			vec := make([]float32, embedDim)
			for j := 0; j < embedDim; j++ {
				vec[j] = f16ToF32(binary.LittleEndian.Uint16(f16buf[j*2:]))
			}
			it.Vec = normalizeVec(vec)
			it.HasVec = true
		}
		loaded[it.ID] = &it
	}
	d.mu.Lock()
	d.items = loaded
	d.mu.Unlock()
	log.Printf("ane-spotlightd: loaded %d cached items from %s", len(loaded), d.indexPath)
}

// --- Clipstral HTTP client (/v1/embeddings) ---
type embedResp struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
}

func (d *Daemon) checkClipstralHealth() bool {
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(d.clipstralURL + "/health")
	if err != nil {
		d.stateMu.Lock()
		d.clipstralReady = false
		d.stateMu.Unlock()
		return false
	}
	resp.Body.Close()
	ok := resp.StatusCode == 200
	d.stateMu.Lock()
	d.clipstralReady = ok
	d.stateMu.Unlock()
	return ok
}

func (d *Daemon) callClipstral(payload map[string]any) ([][]float32, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest("POST", d.clipstralURL+"/v1/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.httpClient.Do(req)
	if err != nil {
		d.stateMu.Lock()
		d.clipstralReady = false
		d.stateMu.Unlock()
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("clipstral HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var er embedResp
	if err := json.NewDecoder(resp.Body).Decode(&er); err != nil {
		return nil, err
	}
	d.stateMu.Lock()
	d.clipstralReady = true
	d.stateMu.Unlock()
	out := make([][]float32, len(er.Data))
	for _, item := range er.Data {
		if item.Index >= 0 && item.Index < len(out) {
			out[item.Index] = normalizeVec(item.Embedding)
		}
	}
	return out, nil
}

func (d *Daemon) embedTexts(texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	return d.callClipstral(map[string]any{
		"model": "mistral-multimodal-embed-1b",
		"input": texts,
	})
}

func (d *Daemon) embedQuery(q string) ([]float32, bool) {
	key := strings.TrimSpace(strings.ToLower(q))
	if key == "" {
		return nil, false
	}
	d.mu.RLock()
	if v, ok := d.queryCache[key]; ok {
		d.mu.RUnlock()
		return v, true
	}
	d.mu.RUnlock()

	if isGameRunning() {
		return nil, false
	}
	d.touchClipstral()
	d.stateMu.RLock()
	ready := d.clipstralReady
	d.stateMu.RUnlock()
	if !ready {
		// Kick off on-demand warmup in background; serve instant fuzzy search right now!
		d.ensureClipstralAsync()
		return nil, false
	}

	vecs, err := d.embedTexts([]string{q})
	if err != nil || len(vecs) == 0 || len(vecs[0]) != embedDim {
		return nil, false
	}
	d.mu.Lock()
	if len(d.queryCacheOrd) >= 256 {
		evict := d.queryCacheOrd[0]
		d.queryCacheOrd = d.queryCacheOrd[1:]
		delete(d.queryCache, evict)
	}
	d.queryCache[key] = vecs[0]
	d.queryCacheOrd = append(d.queryCacheOrd, key)
	d.mu.Unlock()
	return vecs[0], true
}

func (d *Daemon) embedImageFile(path string) ([]float32, string, error) {
	thumbPath, jpegBytes, err := d.makeImageThumbAndBytes(path)
	if err != nil {
		return nil, "", err
	}
	dataURI := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpegBytes)
	vecs, err := d.callClipstral(map[string]any{
		"model":      "mistral-multimodal-embed-1b",
		"image_size": 448,
		"input": []any{
			map[string]any{
				"type":      "image_url",
				"image_url": map[string]any{"url": dataURI},
			},
		},
	})
	if err != nil || len(vecs) == 0 || len(vecs[0]) != embedDim {
		return nil, thumbPath, fmt.Errorf("clipstral image embed failed: %v", err)
	}
	return vecs[0], thumbPath, nil
}

func (d *Daemon) embedVideoFile(path string) ([]float32, string, error) {
	if err := os.MkdirAll(d.thumbDir, 0o755); err != nil {
		return nil, "", err
	}
	h := sha256.Sum256([]byte(path))
	hexID := hex.EncodeToString(h[:8])
	thumbPath := filepath.Join(d.thumbDir, hexID+".jpg")

	tmpDir, err := os.MkdirTemp("", "ane-vid-*")
	if err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(tmpDir)

	// Extract up to 8 uniformly spaced keyframes quickly via ffmpeg
	cmd := exec.Command("ffmpeg", "-v", "error", "-y", "-i", path,
		"-vf", "fps=1/2,scale='min(448,iw)':-2", "-vframes", "8", "-q:v", "4",
		filepath.Join(tmpDir, "f_%02d.jpg"))
	_ = cmd.Run()

	entries, _ := filepath.Glob(filepath.Join(tmpDir, "f_*.jpg"))
	sort.Strings(entries)
	if len(entries) == 0 {
		// Fallback: single frame from start
		_ = exec.Command("ffmpeg", "-v", "error", "-y", "-i", path,
			"-vframes", "1", "-vf", "scale='min(448,iw)':-2", "-q:v", "4",
			filepath.Join(tmpDir, "f_01.jpg")).Run()
		entries, _ = filepath.Glob(filepath.Join(tmpDir, "f_*.jpg"))
	}
	if len(entries) == 0 {
		return nil, "", fmt.Errorf("no frames extracted from video")
	}

	// Copy middle frame as poster thumbnail
	mid := entries[len(entries)/2]
	if data, err := os.ReadFile(mid); err == nil {
		_ = os.WriteFile(thumbPath, data, 0o644)
	}

	frames := make([]string, 0, len(entries))
	for _, ep := range entries {
		b, err := os.ReadFile(ep)
		if err != nil {
			continue
		}
		frames = append(frames, "data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString(b))
	}
	if len(frames) == 0 {
		return nil, thumbPath, fmt.Errorf("empty video frames")
	}
	vecs, err := d.callClipstral(map[string]any{
		"model":      "mistral-multimodal-embed-1b",
		"video_size": 224,
		"input": []any{
			map[string]any{
				"type":   "video",
				"frames": frames,
			},
		},
	})
	if err != nil || len(vecs) == 0 || len(vecs[0]) != embedDim {
		return nil, thumbPath, fmt.Errorf("clipstral video embed failed: %v", err)
	}
	return vecs[0], thumbPath, nil
}

func (d *Daemon) makeImageThumbAndBytes(path string) (string, []byte, error) {
	if err := os.MkdirAll(d.thumbDir, 0o755); err != nil {
		return "", nil, err
	}
	h := sha256.Sum256([]byte(path))
	thumbPath := filepath.Join(d.thumbDir, hex.EncodeToString(h[:8])+".jpg")

	ext := strings.ToLower(filepath.Ext(path))
	if ext == ".webp" || ext == ".bmp" || ext == ".tiff" || ext == ".tif" || ext == ".heic" {
		if err := exec.Command("ffmpeg", "-v", "error", "-y", "-i", path,
			"-vf", "scale='min(448,iw)':-2", "-q:v", "3", thumbPath).Run(); err != nil {
			return "", nil, err
		}
		b, err := os.ReadFile(thumbPath)
		return thumbPath, b, err
	}

	f, err := os.Open(path)
	if err != nil {
		return "", nil, err
	}
	img, _, err := image.Decode(f)
	f.Close()
	if err != nil {
		// Fallback to ffmpeg decode
		if err2 := exec.Command("ffmpeg", "-v", "error", "-y", "-i", path,
			"-vf", "scale='min(448,iw)':-2", "-q:v", "3", thumbPath).Run(); err2 != nil {
			return "", nil, err
		}
		b, err3 := os.ReadFile(thumbPath)
		return thumbPath, b, err3
	}

	resized := resizeNearestMax(img, 448)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, resized, &jpeg.Options{Quality: 85}); err != nil {
		return "", nil, err
	}
	b := buf.Bytes()
	_ = os.WriteFile(thumbPath, b, 0o644)
	return thumbPath, b, nil
}

func resizeNearestMax(src image.Image, maxEdge int) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= maxEdge && h <= maxEdge {
		return src
	}
	var nw, nh int
	if w >= h {
		nw = maxEdge
		nh = int(math.Round(float64(h) * float64(maxEdge) / float64(w)))
	} else {
		nh = maxEdge
		nw = int(math.Round(float64(w) * float64(maxEdge) / float64(h)))
	}
	if nw < 1 {
		nw = 1
	}
	if nh < 1 {
		nh = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	for y := 0; y < nh; y++ {
		sy := b.Min.Y + y*h/nh
		for x := 0; x < nw; x++ {
			sx := b.Min.X + x*w/nw
			dst.Set(x, y, src.At(sx, sy))
		}
	}
	return dst
}

// --- File & App Classification ---
var (
	imageExts = map[string]string{
		".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
		".webp": "image/webp", ".bmp": "image/bmp",
	}
	videoExts = map[string]string{
		".mp4": "video/mp4", ".mkv": "video/x-matroska", ".mov": "video/quicktime",
		".webm": "video/webm", ".m4v": "video/mp4",
	}
	docExts = map[string]string{
		".md": "text/markdown", ".txt": "text/plain", ".pdf": "application/pdf",
		".go": "text/x-go", ".rs": "text/x-rust", ".py": "text/x-python",
		".c": "text/x-c", ".h": "text/x-c", ".cpp": "text/x-c++",
		".lua": "text/x-lua", ".sh": "text/x-shellscript", ".json": "application/json",
		".toml": "application/toml", ".yaml": "text/yaml", ".yml": "text/yaml",
		".css": "text/css", ".html": "text/html", ".js": "text/javascript",
		".ts": "text/typescript", ".org": "text/org", ".csv": "text/csv",
		".log": "text/plain", ".conf": "text/plain",
	}
	skipDirs = map[string]bool{
		".git": true, "node_modules": true, "target": true, "__pycache__": true,
		".cache": true, ".venv": true, "venv": true, ".lake": true, "build": true,
		"dist": true, ".cargo": true, ".rustup": true, ".steam": true,
	}
)

func (d *Daemon) watchedRoots() []string {
	candidates := []string{
		"Pictures", "Wallpapers", "Videos", "Documents",
		"Downloads", "Desktop", "aurora-notes", "Projects", "Work", "Music",
	}
	var out []string
	for _, c := range candidates {
		p := filepath.Join(d.home, c)
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			out = append(out, p)
		}
	}
	return out
}

func (d *Daemon) appDirs() []string {
	return []string{
		filepath.Join(d.home, ".local/share/applications"),
		"/usr/local/share/applications",
		"/usr/share/applications",
	}
}

func parseDesktopFile(path string) *IndexItem {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil
	}
	var name, generic, comment, keywords, execCmd, icon, typ string
	var noDisplay, hidden bool
	inEntry := false
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			inEntry = line == "[Desktop Entry]"
			continue
		}
		if !inEntry {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "Name":
			name = v
		case "GenericName":
			generic = v
		case "Comment":
			comment = v
		case "Keywords":
			keywords = v
		case "Exec":
			execCmd = cleanExec(v)
		case "Icon":
			icon = v
		case "Type":
			typ = v
		case "NoDisplay":
			noDisplay = strings.EqualFold(v, "true")
		case "Hidden":
			hidden = strings.EqualFold(v, "true")
		}
	}
	if typ != "Application" || name == "" || execCmd == "" || noDisplay || hidden {
		return nil
	}
	sub := comment
	if sub == "" {
		sub = generic
	}
	if sub == "" {
		sub = "Application"
	}
	snip := strings.TrimSpace(strings.Join([]string{name, generic, comment, strings.ReplaceAll(keywords, ";", " ")}, " · "))
	return &IndexItem{
		ID:       "app:" + filepath.Base(path),
		Title:    name,
		Subtitle: sub,
		Path:     path,
		Category: "apps",
		Mime:     "application/x-desktop",
		Snippet:  snip,
		Icon:     icon,
		Exec:     execCmd,
		Size:     fi.Size(),
		Mtime:    fi.ModTime().Unix(),
	}
}

func cleanExec(s string) string {
	// Strip freedesktop field codes (%u, %U, %f, %F, %i, %c, %k)
	parts := strings.Fields(s)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if strings.HasPrefix(p, "%") && len(p) == 2 {
			continue
		}
		out = append(out, p)
	}
	return strings.Join(out, " ")
}

func (d *Daemon) shortPath(p string) string {
	if strings.HasPrefix(p, d.home+"/") {
		return "~/" + strings.TrimPrefix(p, d.home+"/")
	}
	return p
}

func extractDocText(path, ext string) string {
	if ext == ".pdf" {
		out, err := exec.Command("pdftotext", "-l", "6", path, "-").Output()
		if err != nil {
			return ""
		}
		s := strings.TrimSpace(string(out))
		if len(s) > 2000 {
			s = s[:2000]
		}
		return s
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, 4096)
	n, _ := f.Read(buf)
	raw := buf[:n]
	// Reject binary files
	for _, c := range raw {
		if c == 0 {
			return ""
		}
	}
	s := strings.TrimSpace(string(raw))
	if len(s) > 1500 {
		s = s[:1500]
	}
	return s
}

func (d *Daemon) inspectFile(path string) *IndexItem {
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() || fi.Size() == 0 {
		return nil
	}
	name := filepath.Base(path)
	if strings.HasPrefix(name, ".") {
		return nil
	}
	ext := strings.ToLower(filepath.Ext(name))
	if ext == ".desktop" {
		return parseDesktopFile(path)
	}
	dir := d.shortPath(filepath.Dir(path))
	if mime, ok := imageExts[ext]; ok && fi.Size() <= maxFileBytes {
		return &IndexItem{
			ID:       path,
			Title:    name,
			Subtitle: fmt.Sprintf("%s · %s", dir, humanSize(fi.Size())),
			Path:     path,
			Category: "images",
			Mime:     mime,
			Size:     fi.Size(),
			Mtime:    fi.ModTime().Unix(),
		}
	}
	if mime, ok := videoExts[ext]; ok {
		return &IndexItem{
			ID:       path,
			Title:    name,
			Subtitle: fmt.Sprintf("%s · %s", dir, humanSize(fi.Size())),
			Path:     path,
			Category: "videos",
			Mime:     mime,
			Size:     fi.Size(),
			Mtime:    fi.ModTime().Unix(),
		}
	}
	if mime, ok := docExts[ext]; ok && fi.Size() <= 20*1024*1024 {
		snip := extractDocText(path, ext)
		return &IndexItem{
			ID:       path,
			Title:    name,
			Subtitle: fmt.Sprintf("%s · %s", dir, humanSize(fi.Size())),
			Path:     path,
			Category: "docs",
			Mime:     mime,
			Snippet:  snip,
			Size:     fi.Size(),
			Mtime:    fi.ModTime().Unix(),
		}
	}
	return &IndexItem{
		ID:       path,
		Title:    name,
		Subtitle: fmt.Sprintf("%s · %s", dir, humanSize(fi.Size())),
		Path:     path,
		Category: "files",
		Mime:     "application/octet-stream",
		Size:     fi.Size(),
		Mtime:    fi.ModTime().Unix(),
	}
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// --- Omarchy Super+Space Menu JSONC Parser & Command Loader ---
type omarchyMenuEntry struct {
	Icon        string   `json:"icon"`
	Label       string   `json:"label"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Aliases     []string `json:"aliases"`
	Action      string   `json:"action"`
	Provider    string   `json:"provider"`
	When        string   `json:"when"`
	Disabled    string   `json:"disabled"`
}

// stripJSONC strips // line comments, /* */ block comments, and trailing commas
// before } or ] while leaving string literals untouched.
func stripJSONC(src []byte) []byte {
	// Pass 1: strip line and block comments outside double-quoted string literals.
	noComments := make([]byte, 0, len(src))
	inString := false
	escaped := false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inString {
			noComments = append(noComments, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			noComments = append(noComments, c)
			continue
		}
		if c == '/' && i+1 < len(src) {
			next := src[i+1]
			if next == '/' {
				i += 2
				for i < len(src) && src[i] != '\n' {
					i++
				}
				if i < len(src) && src[i] == '\n' {
					noComments = append(noComments, '\n')
				}
				continue
			}
			if next == '*' {
				i += 2
				for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
					if src[i] == '\n' {
						noComments = append(noComments, '\n')
					}
					i++
				}
				if i+1 < len(src) {
					i++ // skip '/'
				} else {
					break
				}
				continue
			}
		}
		noComments = append(noComments, c)
	}

	// Pass 2: strip trailing commas before } or ] outside string literals.
	out := make([]byte, 0, len(noComments))
	inString = false
	escaped = false
	for i := 0; i < len(noComments); i++ {
		c := noComments[i]
		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(noComments) && (noComments[j] == ' ' || noComments[j] == '\t' || noComments[j] == '\r' || noComments[j] == '\n') {
				j++
			}
			if j < len(noComments) && (noComments[j] == '}' || noComments[j] == ']') {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

func formatOmarchySlug(seg string) string {
	acronyms := map[string]string{
		"ai": "AI", "aur": "AUR", "cli": "CLI", "dns": "DNS",
		"gpu": "GPU", "hw": "Hardware", "qr": "QR", "ssh": "SSH",
		"sshd": "SSHD", "tui": "TUI", "ui": "UI", "vpn": "VPN",
		"wifi": "Wi-Fi",
	}
	parts := strings.FieldsFunc(seg, func(r rune) bool {
		return r == '-' || r == '_'
	})
	for i, p := range parts {
		pl := strings.ToLower(p)
		if a, ok := acronyms[pl]; ok {
			parts[i] = a
		} else if len(p) > 0 {
			rs := []rune(p)
			rs[0] = unicode.ToUpper(rs[0])
			parts[i] = string(rs)
		}
	}
	return strings.Join(parts, " ")
}

func omarchyBreadcrumb(id string) string {
	parts := strings.Split(id, ".")
	if len(parts) == 0 {
		return "Omarchy"
	}
	if len(parts) == 1 {
		return "Omarchy · " + formatOmarchySlug(parts[0])
	}
	// 2-segment IDs (e.g. system.lock -> "System · Lock", appearance.theme -> "Appearance · Theme");
	// 3+ segment IDs show parent path (e.g. trigger.capture.screenshot -> "Trigger · Capture").
	limit := len(parts)
	if len(parts) >= 3 {
		limit = len(parts) - 1
	}
	segs := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		segs = append(segs, formatOmarchySlug(parts[i]))
	}
	return strings.Join(segs, " · ")
}

func iconNameForOmarchy(id string) string {
	switch id {
	case "omarchy.classic-menu", "apps":
		return "view-app-grid-symbolic"
	case "system.lock":
		return "system-lock-screen-symbolic"
	case "system.reboot", "system.firmware":
		return "system-reboot-symbolic"
	case "system.shutdown":
		return "system-shutdown-symbolic"
	case "system.suspend", "system.hibernate":
		return "weather-clear-night-symbolic"
	case "system.logout":
		return "system-log-out-symbolic"
	case "system.about":
		return "help-about-symbolic"
	}
	prefix := id
	if dot := strings.IndexByte(id, '.'); dot >= 0 {
		prefix = id[:dot]
	}
	switch prefix {
	case "appearance":
		return "applications-graphics-symbolic"
	case "setup":
		return "preferences-system-symbolic"
	case "trigger":
		return "camera-photo-symbolic"
	case "update":
		return "system-software-update-symbolic"
	case "learn":
		return "help-contents-symbolic"
	case "install":
		return "list-add-symbolic"
	case "remove":
		return "user-trash-symbolic"
	default:
		return "system-run-symbolic"
	}
}

var omarchyExtraKeywords = map[string][]string{
	"system.suspend":             {"sleep", "suspend", "standby"},
	"system.shutdown":            {"poweroff", "power off", "halt"},
	"system.reboot":              {"restart", "reboot"},
	"system.lock":                {"lock", "lockscreen", "screen lock"},
	"appearance.background":      {"wallpaper", "background"},
	"appearance.theme":           {"theme", "themes", "colorscheme"},
	"trigger.capture.screenshot": {"screenshot", "capture", "screen"},
	"learn.keybindings":          {"keybindings", "shortcuts", "hotkeys"},
	"setup.keyboard.keybindings": {"keybindings", "shortcuts", "hotkeys"},
	"update.hardware.wifi":       {"wifi", "wi-fi", "wireless", "network"},
	"update.hardware.bluetooth":  {"bluetooth", "bt"},
	"update.hardware.audio":      {"audio", "sound", "volume", "pipewire"},
	"update.omarchy":             {"update", "upgrade", "omarchy"},
}

func parseOmarchyJSONCFile(path string) (map[string]omarchyMenuEntry, int64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, err
	}
	var mtime int64
	if fi, err := os.Stat(path); err == nil {
		mtime = fi.ModTime().Unix()
	}
	clean := stripJSONC(raw)
	entries := make(map[string]omarchyMenuEntry)
	if err := json.Unmarshal(clean, &entries); err != nil {
		return nil, mtime, err
	}
	return entries, mtime, nil
}

func loadOmarchyCommands(defaultPath, extPath string) []*IndexItem {
	merged := make(map[string]omarchyMenuEntry)
	var maxMtime int64

	if defaultPath != "" {
		if m, mt, err := parseOmarchyJSONCFile(defaultPath); err == nil {
			for k, v := range m {
				merged[k] = v
			}
			if mt > maxMtime {
				maxMtime = mt
			}
		} else if !os.IsNotExist(err) {
			log.Printf("ane-spotlightd: parse %s failed: %v", defaultPath, err)
		}
	}

	if extPath != "" {
		if m, mt, err := parseOmarchyJSONCFile(extPath); err == nil {
			for k, ext := range m {
				if prev, ok := merged[k]; ok {
					if ext.Icon != "" {
						prev.Icon = ext.Icon
					}
					if ext.Label != "" {
						prev.Label = ext.Label
					}
					if ext.Title != "" {
						prev.Title = ext.Title
					}
					if ext.Description != "" {
						prev.Description = ext.Description
					}
					if len(ext.Aliases) > 0 {
						prev.Aliases = ext.Aliases
					}
					if ext.Action != "" {
						prev.Action = ext.Action
					}
					if ext.Provider != "" {
						prev.Provider = ext.Provider
					}
					if ext.When != "" {
						prev.When = ext.When
					}
					if ext.Disabled != "" {
						prev.Disabled = ext.Disabled
					}
					merged[k] = prev
				} else {
					merged[k] = ext
				}
			}
			if mt > maxMtime {
				maxMtime = mt
			}
		} else if !os.IsNotExist(err) {
			log.Printf("ane-spotlightd: parse %s failed: %v", extPath, err)
		}
	}

	// Synthetic Omarchy Classic Menu entry (can still be overridden by user extension)
	if _, exists := merged["omarchy.classic-menu"]; !exists {
		merged["omarchy.classic-menu"] = omarchyMenuEntry{
			Label:       "Omarchy Classic Menu",
			Description: "Open the original Omarchy root menu",
			Aliases:     []string{"omarchy", "menu", "root"},
			Action:      "omarchy-menu toggle root",
		}
	}

	ids := make([]string, 0, len(merged))
	for id := range merged {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	out := make([]*IndexItem, 0, len(ids))
	for _, id := range ids {
		entry := merged[id]
		action := strings.TrimSpace(entry.Action)
		if action == "" {
			continue
		}
		title := strings.TrimSpace(entry.Label)
		if title == "" {
			parts := strings.Split(id, ".")
			title = formatOmarchySlug(parts[len(parts)-1])
		}
		subtitle := omarchyBreadcrumb(id)
		if id == "omarchy.classic-menu" && entry.Description != "" {
			subtitle = entry.Description
		}

		var snipParts []string
		addSnip := func(s string) {
			s = strings.TrimSpace(s)
			if s != "" {
				snipParts = append(snipParts, s)
			}
		}
		addSnip(title)
		addSnip(subtitle)
		addSnip(entry.Description)
		for _, a := range entry.Aliases {
			addSnip(a)
		}
		// Include immediate/ancestor menu aliases and labels for richer lexical & semantic recall
		parts := strings.Split(id, ".")
		for i := 1; i < len(parts); i++ {
			ancID := strings.Join(parts[:i], ".")
			if anc, ok := merged[ancID]; ok {
				addSnip(anc.Label)
				for _, a := range anc.Aliases {
					addSnip(a)
				}
			}
		}
		addSnip(strings.ReplaceAll(id, ".", " "))
		if extra, ok := omarchyExtraKeywords[id]; ok {
			for _, kw := range extra {
				addSnip(kw)
			}
		}
		// Normalize hyphenated terms like Wi-Fi -> wifi in snippet
		if strings.Contains(strings.ToLower(title), "wi-fi") {
			addSnip("wifi")
		}
		// Deduplicate snippet tokens while preserving order
		seenSnip := make(map[string]bool, len(snipParts))
		uniq := make([]string, 0, len(snipParts))
		for _, p := range snipParts {
			k := strings.ToLower(p)
			if !seenSnip[k] {
				seenSnip[k] = true
				uniq = append(uniq, p)
			}
		}
		snippet := strings.Join(uniq, " · ")

		out = append(out, &IndexItem{
			ID:       "cmd:" + id,
			Title:    title,
			Subtitle: subtitle,
			Path:     id,
			Category: "commands",
			Mime:     "application/x-omarchy-action",
			Snippet:  snippet,
			Icon:     iconNameForOmarchy(id),
			Exec:     action,
			Size:     int64(len(title) + len(subtitle) + len(snippet) + len(action)),
			Mtime:    maxMtime,
		})
	}
	return out
}

func (d *Daemon) omarchyMenuPaths() (string, string) {
	return "/usr/share/omarchy/default/omarchy/omarchy-menu.jsonc",
		filepath.Join(d.home, ".config/omarchy/extensions/omarchy-menu.jsonc")
}

// --- Full + Incremental Indexing ---
func (d *Daemon) scanAll() {
	d.stateMu.Lock()
	if d.indexing {
		d.stateMu.Unlock()
		return
	}
	d.indexing = true
	d.indexDone = 0
	d.indexTotal = 0
	d.currentFile = "Scanning files & apps…"
	d.stateMu.Unlock()

	defer func() {
		d.stateMu.Lock()
		d.indexing = false
		d.currentFile = ""
		d.stateMu.Unlock()
	}()

	seen := make(map[string]bool)
	var discovered []*IndexItem

	// 1. Desktop applications (user ~/.local overrides system /usr/share)
	seenAppIDs := make(map[string]bool)
	for _, dir := range d.appDirs() {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".desktop") {
				continue
			}
			id := "app:" + e.Name()
			if seenAppIDs[id] {
				continue
			}
			if it := parseDesktopFile(filepath.Join(dir, e.Name())); it != nil {
				seenAppIDs[id] = true
				seen[it.ID] = true
				discovered = append(discovered, it)
			}
		}
	}

	// 1b. Omarchy Super+Space menu commands (default + user extensions)
	defaultMenu, extMenu := d.omarchyMenuPaths()
	for _, it := range loadOmarchyCommands(defaultMenu, extMenu) {
		seen[it.ID] = true
		discovered = append(discovered, it)
	}

	// 2. User folders
	for _, root := range d.watchedRoots() {
		_ = filepath.WalkDir(root, func(p string, de os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if de.IsDir() {
				name := de.Name()
				if p != root && (strings.HasPrefix(name, ".") || skipDirs[name]) {
					return filepath.SkipDir
				}
				return nil
			}
			if it := d.inspectFile(p); it != nil {
				seen[it.ID] = true
				discovered = append(discovered, it)
			}
			return nil
		})
	}

	// Merge metadata immediately so lexical/fuzzy search works even before vectors finish
	var toEmbed []*IndexItem
	d.mu.Lock()
	for id := range d.items {
		if !seen[id] {
			delete(d.items, id)
		}
	}
	for _, it := range discovered {
		if prev, ok := d.items[it.ID]; ok && prev.Mtime == it.Mtime && prev.Size == it.Size && prev.Title == it.Title && prev.Exec == it.Exec && prev.HasVec {
			// Keep existing embedding & thumb
			if prev.Thumb != "" {
				if _, err := os.Stat(prev.Thumb); err == nil {
					it.Thumb = prev.Thumb
				}
			}
			it.HasVec = true
			it.Vec = prev.Vec
			d.items[it.ID] = it
		} else {
			d.items[it.ID] = it
			toEmbed = append(toEmbed, it)
		}
	}
	d.mu.Unlock()

	if len(toEmbed) == 0 {
		log.Printf("ane-spotlightd: index up to date (%d items)", len(discovered))
		return
	}

	if isGameRunning() {
		log.Printf("ane-spotlightd: game active; deferring %d Clipstral embeddings until idle", len(toEmbed))
		return
	}

	if !d.ensureClipstralSync(25 * time.Second) {
		log.Printf("ane-spotlightd: Clipstral not ready yet; %d items searchable lexically", len(discovered))
		return
	}

	d.stateMu.Lock()
	d.indexTotal = len(toEmbed)
	d.indexDone = 0
	d.stateMu.Unlock()

	log.Printf("ane-spotlightd: embedding %d new/changed items with Clipstral (ANE+Vulkan)...", len(toEmbed))
	t0 := time.Now()

	// Partition into text-like (batchable!) vs images vs videos
	var textBatch []*IndexItem
	var mediaItems []*IndexItem
	for _, it := range toEmbed {
		if it.Category == "images" || it.Category == "videos" {
			mediaItems = append(mediaItems, it)
		} else {
			textBatch = append(textBatch, it)
		}
	}

	// Batch-embed apps/docs/files in chunks of 16
	const batchSz = 16
	for i := 0; i < len(textBatch); i += batchSz {
		if isGameRunning() {
			log.Printf("ane-spotlightd: game detected mid-index; pausing Clipstral immediately")
			d.stopClipstral("game started mid-index")
			_ = d.saveIndex()
			return
		}
		d.touchClipstral()
		end := i + batchSz
		if end > len(textBatch) {
			end = len(textBatch)
		}
		chunk := textBatch[i:end]
		inputs := make([]string, len(chunk))
		for j, it := range chunk {
			inputs[j] = buildTextEmbedInput(it)
		}
		d.stateMu.Lock()
		d.currentFile = chunk[0].Title
		d.stateMu.Unlock()

		vecs, err := d.embedTexts(inputs)
		if err == nil && len(vecs) == len(chunk) {
			d.mu.Lock()
			for j, it := range chunk {
				if len(vecs[j]) == embedDim {
					it.Vec = vecs[j]
					it.HasVec = true
					d.items[it.ID] = it
				}
			}
			d.mu.Unlock()
		} else if err != nil {
			log.Printf("ane-spotlightd: text batch embed error: %v", err)
		}
		d.stateMu.Lock()
		d.indexDone += len(chunk)
		d.stateMu.Unlock()
	}

	// Embed images & videos individually (with thumbnail caching)
	for idx, it := range mediaItems {
		if isGameRunning() {
			log.Printf("ane-spotlightd: game detected mid-media-index; pausing Clipstral immediately")
			d.stopClipstral("game started mid-index")
			_ = d.saveIndex()
			return
		}
		d.touchClipstral()
		d.stateMu.Lock()
		d.currentFile = it.Title
		d.stateMu.Unlock()

		var vec []float32
		var thumb string
		var err error
		if it.Category == "images" {
			vec, thumb, err = d.embedImageFile(it.Path)
		} else {
			vec, thumb, err = d.embedVideoFile(it.Path)
		}
		if err == nil && len(vec) == embedDim {
			d.mu.Lock()
			it.Vec = vec
			it.Thumb = thumb
			it.HasVec = true
			d.items[it.ID] = it
			d.mu.Unlock()
		} else if err != nil {
			// Fallback: embed filename + folder so it's still semantically searchable
			if vecs, err2 := d.embedTexts([]string{buildTextEmbedInput(it)}); err2 == nil && len(vecs) == 1 {
				d.mu.Lock()
				it.Vec = vecs[0]
				it.Thumb = thumb
				it.HasVec = true
				d.items[it.ID] = it
				d.mu.Unlock()
			}
		}
		d.stateMu.Lock()
		d.indexDone++
		d.stateMu.Unlock()
		if (idx+1)%25 == 0 {
			_ = d.saveIndex()
		}
	}

	if err := d.saveIndex(); err != nil {
		log.Printf("ane-spotlightd: saveIndex error: %v", err)
	}
	log.Printf("ane-spotlightd: indexed %d items in %.2fs (total %d)", len(toEmbed), time.Since(t0).Seconds(), len(discovered))
}

func buildTextEmbedInput(it *IndexItem) string {
	var b strings.Builder
	b.WriteString(it.Title)
	if it.Subtitle != "" {
		b.WriteString(" — ")
		b.WriteString(it.Subtitle)
	}
	if it.Snippet != "" {
		b.WriteString("\n")
		snip := it.Snippet
		if len(snip) > 900 {
			snip = snip[:900]
		}
		b.WriteString(snip)
	}
	return b.String()
}

func (d *Daemon) indexSinglePath(path string) {
	if filepath.Base(path) == "omarchy-menu.jsonc" {
		select {
		case d.reindexCh <- struct{}{}:
		default:
		}
		return
	}
	fi, err := os.Stat(path)
	if err != nil {
		// Deleted
		d.mu.Lock()
		delete(d.items, path)
		delete(d.items, "app:"+filepath.Base(path))
		d.mu.Unlock()
		_ = d.saveIndex()
		return
	}
	if fi.IsDir() {
		return
	}
	it := d.inspectFile(path)
	if it == nil {
		return
	}
	d.mu.Lock()
	d.items[it.ID] = it
	d.mu.Unlock()

	if isGameRunning() {
		d.pendingMu.Lock()
		d.pendingPaths[path] = true
		d.pendingMu.Unlock()
		return
	}
	if !d.ensureClipstralSync(20 * time.Second) {
		return
	}
	switch it.Category {
	case "images":
		if vec, thumb, err := d.embedImageFile(it.Path); err == nil {
			d.mu.Lock()
			it.Vec = vec
			it.Thumb = thumb
			it.HasVec = true
			d.items[it.ID] = it
			d.mu.Unlock()
		}
	case "videos":
		if vec, thumb, err := d.embedVideoFile(it.Path); err == nil {
			d.mu.Lock()
			it.Vec = vec
			it.Thumb = thumb
			it.HasVec = true
			d.items[it.ID] = it
			d.mu.Unlock()
		}
	default:
		if vecs, err := d.embedTexts([]string{buildTextEmbedInput(it)}); err == nil && len(vecs) == 1 {
			d.mu.Lock()
			it.Vec = vecs[0]
			it.HasVec = true
			d.items[it.ID] = it
			d.mu.Unlock()
		}
	}
	_ = d.saveIndex()
}

// --- Pure stdlib Linux inotify real-time watcher ---
func (d *Daemon) runInotifyWatcher() {
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC)
	if err != nil {
		log.Printf("ane-spotlightd: inotify init failed: %v", err)
		return
	}
	defer syscall.Close(fd)

	wdToDir := make(map[int32]string)
	mask := uint32(syscall.IN_CLOSE_WRITE | syscall.IN_MOVED_TO | syscall.IN_MOVED_FROM | syscall.IN_DELETE | syscall.IN_CREATE)
	addWatch := func(dir string) {
		wd, err := syscall.InotifyAddWatch(fd, dir, mask)
		if err == nil {
			wdToDir[int32(wd)] = dir
		}
	}
	watchDirs := append(d.watchedRoots(), filepath.Join(d.home, ".local/share/applications"))
	extDir := filepath.Join(d.home, ".config/omarchy/extensions")
	if fi, err := os.Stat(extDir); err == nil && fi.IsDir() {
		watchDirs = append(watchDirs, extDir)
	}
	for _, root := range watchDirs {
		_ = filepath.WalkDir(root, func(p string, de os.DirEntry, err error) error {
			if err != nil || !de.IsDir() {
				return nil
			}
			if p != root && (strings.HasPrefix(de.Name(), ".") || skipDirs[de.Name()]) {
				return filepath.SkipDir
			}
			addWatch(p)
			return nil
		})
	}
	log.Printf("ane-spotlightd: watching %d directories via inotify", len(wdToDir))

	buf := make([]byte, 32*1024)
	for {
		n, err := syscall.Read(fd, buf)
		if err != nil {
			time.Sleep(500 * time.Millisecond)
			continue
		}
		var off int
		for off+syscall.SizeofInotifyEvent <= n {
			ev := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[off]))
			nameLen := int(ev.Len)
			var name string
			if nameLen > 0 && off+syscall.SizeofInotifyEvent+nameLen <= n {
				raw := buf[off+syscall.SizeofInotifyEvent : off+syscall.SizeofInotifyEvent+nameLen]
				name = strings.TrimRight(string(raw), "\x00")
			}
			off += syscall.SizeofInotifyEvent + nameLen
			dir, ok := wdToDir[ev.Wd]
			if !ok || name == "" || strings.HasPrefix(name, ".") {
				continue
			}
			full := filepath.Join(dir, name)
			if (ev.Mask&syscall.IN_ISDIR) != 0 && (ev.Mask&syscall.IN_CREATE) != 0 {
				if !skipDirs[name] {
					addWatch(full)
				}
				continue
			}
			if (ev.Mask & (syscall.IN_CLOSE_WRITE | syscall.IN_MOVED_TO | syscall.IN_MOVED_FROM | syscall.IN_DELETE)) != 0 {
				select {
				case d.fileEventCh <- full:
				default:
				}
			}
		}
	}
}

// --- Frecency Launch Tracking ---
func (d *Daemon) loadFrecency() {
	raw, err := os.ReadFile(d.frecencyPath)
	if err != nil {
		return
	}
	loaded := make(map[string]FrecencyEntry)
	if err := json.Unmarshal(raw, &loaded); err != nil {
		log.Printf("ane-spotlightd: loadFrecency parse error: %v", err)
		return
	}
	d.frecMu.Lock()
	d.frecency = loaded
	d.frecMu.Unlock()
}

func (d *Daemon) saveFrecency() error {
	d.frecSaveMu.Lock()
	defer d.frecSaveMu.Unlock()

	d.frecMu.RLock()
	snap := make(map[string]FrecencyEntry, len(d.frecency))
	for k, v := range d.frecency {
		snap[k] = v
	}
	d.frecMu.RUnlock()

	if err := os.MkdirAll(filepath.Dir(d.frecencyPath), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	tmp := d.frecencyPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, d.frecencyPath)
}

func (d *Daemon) saveFrecencyAsync() {
	go func() {
		if err := d.saveFrecency(); err != nil {
			log.Printf("ane-spotlightd: saveFrecency error: %v", err)
		}
	}()
}

func (d *Daemon) resolveItemID(req Request) string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if req.ID != "" {
		if _, ok := d.items[req.ID]; ok {
			return req.ID
		}
	}
	if req.Exec != "" {
		for _, it := range d.items {
			if it.Exec == req.Exec && (it.Category == "apps" || it.Category == "commands") {
				return it.ID
			}
		}
	}
	if req.Path != "" {
		if it, ok := d.items[req.Path]; ok {
			return it.ID
		}
		for _, it := range d.items {
			if it.Path == req.Path {
				return it.ID
			}
		}
	}
	return ""
}

func (d *Daemon) recordLaunch(req Request) {
	id := d.resolveItemID(req)
	if id == "" || strings.HasPrefix(id, "web:") || strings.HasPrefix(id, "calc:") {
		return
	}
	now := time.Now().Unix()
	d.frecMu.Lock()
	e := d.frecency[id]
	e.Count++
	e.LastUsed = now
	d.frecency[id] = e
	d.frecMu.Unlock()
	d.saveFrecencyAsync()
}

// frecencyBoost returns min(0.65, 0.12 * log2(1 + count)) gently decayed by recency.
func frecencyBoost(entry FrecencyEntry, now int64) float64 {
	if entry.Count <= 0 {
		return 0
	}
	base := 0.12 * math.Log2(1.0+float64(entry.Count))
	if base > 0.65 {
		base = 0.65
	}
	ageDays := float64(now-entry.LastUsed) / 86400.0
	if ageDays < 0 {
		ageDays = 0
	}
	// Gentle exponential decay (30-day half-life, floored at 0.35 so heavy favorites remain boosted).
	decay := 0.35 + 0.65*math.Exp(-ageDays*math.Ln2/30.0)
	return base * decay
}

func (d *Daemon) isTrustedExec(execCmd string) bool {
	if execCmd == "" {
		return false
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	for _, it := range d.items {
		if (it.Category == "apps" || it.Category == "commands") && it.Exec == execCmd {
			return true
		}
	}
	return false
}

// --- Instant Built-in Calculator & Unit/Base Converter (< 0.5 ms) ---
type calcTokKind int

const (
	tokEOF calcTokKind = iota
	tokNum
	tokIdent
	tokPlus
	tokMinus
	tokMul
	tokDiv
	tokMod
	tokPow
	tokLParen
	tokRParen
)

type calcTok struct {
	kind    calcTokKind
	num     float64
	text    string
	isBase  bool
}

type calcParser struct {
	toks           []calcTok
	pos            int
	hasBinaryOp    bool
	hasFunc        bool
	hasBaseLiteral bool
}

func tokenizeCalc(s string) ([]calcTok, bool) {
	var toks []calcTok
	n := len(s)
	i := 0
	for i < n {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		switch c {
		case '+':
			toks = append(toks, calcTok{kind: tokPlus, text: "+"})
			i++
			continue
		case '-':
			toks = append(toks, calcTok{kind: tokMinus, text: "-"})
			i++
			continue
		case '*':
			if i+1 < n && s[i+1] == '*' {
				toks = append(toks, calcTok{kind: tokPow, text: "**"})
				i += 2
			} else {
				toks = append(toks, calcTok{kind: tokMul, text: "*"})
				i++
			}
			continue
		case '/':
			toks = append(toks, calcTok{kind: tokDiv, text: "/"})
			i++
			continue
		case '%':
			toks = append(toks, calcTok{kind: tokMod, text: "%"})
			i++
			continue
		case '^':
			toks = append(toks, calcTok{kind: tokPow, text: "^"})
			i++
			continue
		case '(':
			toks = append(toks, calcTok{kind: tokLParen, text: "("})
			i++
			continue
		case ')':
			toks = append(toks, calcTok{kind: tokRParen, text: ")"})
			i++
			continue
		}

		// Number literal (0x..., 0b..., 0o..., or decimal)
		if (c >= '0' && c <= '9') || (c == '.' && i+1 < n && s[i+1] >= '0' && s[i+1] <= '9') {
			if c == '0' && i+1 < n && (s[i+1] == 'x' || s[i+1] == 'X' || s[i+1] == 'b' || s[i+1] == 'B' || s[i+1] == 'o' || s[i+1] == 'O') {
				baseChar := s[i+1]
				start := i
				i += 2
				dStart := i
				var base int
				switch baseChar {
				case 'x', 'X':
					base = 16
					for i < n && ((s[i] >= '0' && s[i] <= '9') || (s[i] >= 'a' && s[i] <= 'f') || (s[i] >= 'A' && s[i] <= 'F') || s[i] == '_') {
						i++
					}
				case 'b', 'B':
					base = 2
					for i < n && (s[i] == '0' || s[i] == '1' || s[i] == '_') {
						i++
					}
				case 'o', 'O':
					base = 8
					for i < n && ((s[i] >= '0' && s[i] <= '7') || s[i] == '_') {
						i++
					}
				}
				digits := strings.ReplaceAll(s[dStart:i], "_", "")
				if digits == "" {
					return nil, false
				}
				// Ensure no stray alphanumeric immediately attached (e.g. 0x12g)
				if i < n && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= '0' && s[i] <= '9')) {
					return nil, false
				}
				u, err := strconv.ParseUint(digits, base, 64)
				if err != nil {
					return nil, false
				}
				toks = append(toks, calcTok{kind: tokNum, num: float64(u), text: s[start:i], isBase: true})
				continue
			}

			start := i
			hasDot := false
			for i < n {
				if s[i] >= '0' && s[i] <= '9' {
					i++
				} else if s[i] == '.' && !hasDot {
					hasDot = true
					i++
				} else {
					break
				}
			}
			// Optional scientific notation: only consume e/E if followed by [+-]?digit
			if i < n && (s[i] == 'e' || s[i] == 'E') {
				j := i + 1
				if j < n && (s[j] == '+' || s[j] == '-') {
					j++
				}
				if j < n && s[j] >= '0' && s[j] <= '9' {
					i = j
					for i < n && s[i] >= '0' && s[i] <= '9' {
						i++
					}
				}
			}
			v, err := strconv.ParseFloat(s[start:i], 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, false
			}
			toks = append(toks, calcTok{kind: tokNum, num: v, text: s[start:i]})
			continue
		}

		// Identifier (constants or functions)
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			start := i
			for i < n && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= '0' && s[i] <= '9')) {
				i++
			}
			toks = append(toks, calcTok{kind: tokIdent, text: strings.ToLower(s[start:i])})
			continue
		}

		return nil, false
	}
	toks = append(toks, calcTok{kind: tokEOF})
	return toks, true
}

func (p *calcParser) peek() calcTok {
	if p.pos >= len(p.toks) {
		return calcTok{kind: tokEOF}
	}
	return p.toks[p.pos]
}

func (p *calcParser) next() calcTok {
	t := p.peek()
	if p.pos < len(p.toks) {
		p.pos++
	}
	return t
}

func (p *calcParser) parseAddSub() (float64, bool) {
	left, ok := p.parseMulDiv()
	if !ok {
		return 0, false
	}
	for {
		t := p.peek()
		if t.kind == tokPlus {
			p.next()
			p.hasBinaryOp = true
			right, ok := p.parseMulDiv()
			if !ok {
				return 0, false
			}
			left += right
		} else if t.kind == tokMinus {
			p.next()
			p.hasBinaryOp = true
			right, ok := p.parseMulDiv()
			if !ok {
				return 0, false
			}
			left -= right
		} else {
			break
		}
	}
	return left, true
}

func canStartUnary(k calcTokKind) bool {
	return k == tokNum || k == tokIdent || k == tokLParen || k == tokPlus || k == tokMinus
}

func (p *calcParser) parseMulDiv() (float64, bool) {
	left, ok := p.parseUnary()
	if !ok {
		return 0, false
	}
	for {
		t := p.peek()
		switch t.kind {
		case tokMul:
			p.next()
			p.hasBinaryOp = true
			right, ok := p.parseUnary()
			if !ok {
				return 0, false
			}
			left *= right
		case tokDiv:
			p.next()
			p.hasBinaryOp = true
			right, ok := p.parseUnary()
			if !ok || right == 0 {
				return 0, false
			}
			left /= right
		case tokMod:
			p.next()
			p.hasBinaryOp = true
			// Support postfix percent (e.g. "50%") when not followed by a right-hand operand
			if !canStartUnary(p.peek().kind) {
				left /= 100.0
			} else {
				right, ok := p.parseUnary()
				if !ok || right == 0 {
					return 0, false
				}
				left = math.Mod(left, right)
			}
		case tokLParen, tokIdent:
			// Implicit multiplication: e.g. 2(3+4) or 2pi
			p.hasBinaryOp = true
			right, ok := p.parseUnary()
			if !ok {
				return 0, false
			}
			left *= right
		default:
			return left, true
		}
	}
}

func (p *calcParser) parseUnary() (float64, bool) {
	t := p.peek()
	if t.kind == tokPlus {
		p.next()
		return p.parseUnary()
	}
	if t.kind == tokMinus {
		p.next()
		v, ok := p.parseUnary()
		if !ok {
			return 0, false
		}
		return -v, true
	}
	return p.parsePower()
}

func (p *calcParser) parsePower() (float64, bool) {
	base, ok := p.parsePrimary()
	if !ok {
		return 0, false
	}
	if p.peek().kind == tokPow {
		p.next()
		p.hasBinaryOp = true
		exp, ok := p.parseUnary()
		if !ok {
			return 0, false
		}
		res := math.Pow(base, exp)
		if math.IsNaN(res) || math.IsInf(res, 0) {
			return 0, false
		}
		return res, true
	}
	return base, true
}

func (p *calcParser) parsePrimary() (float64, bool) {
	t := p.peek()
	switch t.kind {
	case tokNum:
		p.next()
		if t.isBase {
			p.hasBaseLiteral = true
		}
		return t.num, true
	case tokLParen:
		p.next()
		v, ok := p.parseAddSub()
		if !ok || p.peek().kind != tokRParen {
			return 0, false
		}
		p.next()
		return v, true
	case tokIdent:
		p.next()
		switch t.text {
		case "pi":
			return math.Pi, true
		case "e":
			return math.E, true
		case "tau":
			return 2 * math.Pi, true
		}
		// Function call: ident '(' expr ')'
		if p.peek().kind != tokLParen {
			return 0, false
		}
		p.next()
		arg, ok := p.parseAddSub()
		if !ok || p.peek().kind != tokRParen {
			return 0, false
		}
		p.next()
		p.hasFunc = true
		var res float64
		switch t.text {
		case "sqrt":
			if arg < 0 {
				return 0, false
			}
			res = math.Sqrt(arg)
		case "sin":
			res = math.Sin(arg)
		case "cos":
			res = math.Cos(arg)
		case "tan":
			res = math.Tan(arg)
		case "abs":
			res = math.Abs(arg)
		case "log", "log10":
			if arg <= 0 {
				return 0, false
			}
			res = math.Log10(arg)
		case "log2":
			if arg <= 0 {
				return 0, false
			}
			res = math.Log2(arg)
		case "ln":
			if arg <= 0 {
				return 0, false
			}
			res = math.Log(arg)
		case "round":
			res = math.Round(arg)
		case "floor":
			res = math.Floor(arg)
		case "ceil":
			res = math.Ceil(arg)
		default:
			return 0, false
		}
		if math.IsNaN(res) || math.IsInf(res, 0) {
			return 0, false
		}
		return res, true
	default:
		return 0, false
	}
}

func evalMathExpr(expr string, requireOp bool) (float64, bool) {
	toks, ok := tokenizeCalc(expr)
	if !ok || len(toks) <= 1 {
		return 0, false
	}
	p := &calcParser{toks: toks}
	val, ok := p.parseAddSub()
	if !ok || p.peek().kind != tokEOF {
		return 0, false
	}
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, false
	}
	if requireOp && !p.hasBinaryOp && !p.hasFunc && !p.hasBaseLiteral {
		return 0, false
	}
	return val, true
}

type unitDef struct {
	kind   string  // length, mass, temp, data, time
	factor float64 // multiplier to base unit (unused for temp)
	label  string  // canonical display unit
}

var calcUnits = map[string]unitDef{
	// Length (base: meters)
	"mm":     {kind: "length", factor: 0.001, label: "mm"},
	"cm":     {kind: "length", factor: 0.01, label: "cm"},
	"m":      {kind: "length", factor: 1, label: "m"},
	"km":     {kind: "length", factor: 1000, label: "km"},
	"in":     {kind: "length", factor: 0.0254, label: "in"},
	"inch":   {kind: "length", factor: 0.0254, label: "in"},
	"inches": {kind: "length", factor: 0.0254, label: "in"},
	"ft":     {kind: "length", factor: 0.3048, label: "ft"},
	"foot":   {kind: "length", factor: 0.3048, label: "ft"},
	"feet":   {kind: "length", factor: 0.3048, label: "ft"},
	"yd":     {kind: "length", factor: 0.9144, label: "yd"},
	"mi":     {kind: "length", factor: 1609.344, label: "mi"},
	"mile":   {kind: "length", factor: 1609.344, label: "mi"},
	"miles":  {kind: "length", factor: 1609.344, label: "mi"},

	// Mass (base: grams)
	"mg":  {kind: "mass", factor: 0.001, label: "mg"},
	"g":   {kind: "mass", factor: 1, label: "g"},
	"kg":  {kind: "mass", factor: 1000, label: "kg"},
	"oz":  {kind: "mass", factor: 28.349523125, label: "oz"},
	"lb":  {kind: "mass", factor: 453.59237, label: "lb"},
	"lbs": {kind: "mass", factor: 453.59237, label: "lb"},

	// Temperature
	"c":          {kind: "temp", label: "°C"},
	"°c":         {kind: "temp", label: "°C"},
	"celsius":    {kind: "temp", label: "°C"},
	"f":          {kind: "temp", label: "°F"},
	"°f":         {kind: "temp", label: "°F"},
	"fahrenheit": {kind: "temp", label: "°F"},
	"k":          {kind: "temp", label: "K"},
	"kelvin":     {kind: "temp", label: "K"},

	// Data sizes (binary 1024-based, consistent with humanSize)
	"b":     {kind: "data", factor: 1, label: "B"},
	"byte":  {kind: "data", factor: 1, label: "B"},
	"bytes": {kind: "data", factor: 1, label: "B"},
	"kb":    {kind: "data", factor: 1024, label: "KB"},
	"kib":   {kind: "data", factor: 1024, label: "KiB"},
	"mb":    {kind: "data", factor: 1024 * 1024, label: "MB"},
	"mib":   {kind: "data", factor: 1024 * 1024, label: "MiB"},
	"gb":    {kind: "data", factor: 1024 * 1024 * 1024, label: "GB"},
	"gib":   {kind: "data", factor: 1024 * 1024 * 1024, label: "GiB"},
	"tb":    {kind: "data", factor: 1024 * 1024 * 1024 * 1024, label: "TB"},
	"tib":   {kind: "data", factor: 1024 * 1024 * 1024 * 1024, label: "TiB"},

	// Time (base: seconds)
	"ms":      {kind: "time", factor: 0.001, label: "ms"},
	"s":       {kind: "time", factor: 1, label: "s"},
	"sec":     {kind: "time", factor: 1, label: "s"},
	"secs":    {kind: "time", factor: 1, label: "s"},
	"second":  {kind: "time", factor: 1, label: "s"},
	"seconds": {kind: "time", factor: 1, label: "s"},
	"min":     {kind: "time", factor: 60, label: "min"},
	"mins":    {kind: "time", factor: 60, label: "min"},
	"minute":  {kind: "time", factor: 60, label: "min"},
	"minutes": {kind: "time", factor: 60, label: "min"},
	"h":       {kind: "time", factor: 3600, label: "h"},
	"hr":      {kind: "time", factor: 3600, label: "h"},
	"hrs":     {kind: "time", factor: 3600, label: "h"},
	"hour":    {kind: "time", factor: 3600, label: "h"},
	"hours":   {kind: "time", factor: 3600, label: "h"},
	"d":       {kind: "time", factor: 86400, label: "d"},
	"day":     {kind: "time", factor: 86400, label: "d"},
	"days":    {kind: "time", factor: 86400, label: "d"},
}

func convertTemp(v float64, from, to string) (float64, bool) {
	var c float64
	switch from {
	case "°C":
		c = v
	case "°F":
		c = (v - 32.0) * 5.0 / 9.0
	case "K":
		c = v - 273.15
	default:
		return 0, false
	}
	switch to {
	case "°C":
		return c, true
	case "°F":
		return c*9.0/5.0 + 32.0, true
	case "K":
		return c + 273.15, true
	default:
		return 0, false
	}
}

func addThousandsCommas(numStr string) string {
	neg := false
	if strings.HasPrefix(numStr, "-") {
		neg = true
		numStr = numStr[1:]
	}
	intPart, fracPart, hasDot := strings.Cut(numStr, ".")
	if len(intPart) <= 3 {
		if neg {
			return "-" + numStr
		}
		return numStr
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	rem := len(intPart) % 3
	if rem > 0 {
		b.WriteString(intPart[:rem])
		if len(intPart) > rem {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(intPart); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(intPart[i : i+3])
	}
	if hasDot {
		b.WriteByte('.')
		b.WriteString(fracPart)
	}
	return b.String()
}

func formatCalcNumber(v float64, maxDecimals int) (display string, raw string) {
	if math.Abs(v) < 1e-12 {
		v = 0
	}
	if math.Abs(v-math.Round(v)) < 1e-9 && math.Abs(v) < 1e15 {
		iv := int64(math.Round(v))
		raw = strconv.FormatInt(iv, 10)
		return addThousandsCommas(raw), raw
	}
	if math.Abs(v) >= 1e12 || (math.Abs(v) > 0 && math.Abs(v) < 1e-6) {
		raw = strconv.FormatFloat(v, 'g', 10, 64)
		return raw, raw
	}
	dec := maxDecimals
	if math.Abs(v) < 0.01 && dec < 6 {
		dec = 6
	}
	s := strconv.FormatFloat(v, 'f', dec, 64)
	if strings.ContainsRune(s, '.') {
		s = strings.TrimRight(s, "0")
		s = strings.TrimRight(s, ".")
	}
	if s == "-0" || s == "" {
		s = "0"
	}
	return addThousandsCommas(s), s
}

func splitLastConversion(s string) (left, right string, ok bool) {
	lower := strings.ToLower(s)
	bestIdx := -1
	bestLen := 0
	for _, sep := range []string{" to ", " in "} {
		if idx := strings.LastIndex(lower, sep); idx > bestIdx {
			bestIdx = idx
			bestLen = len(sep)
		}
	}
	if bestIdx <= 0 {
		return "", "", false
	}
	left = strings.TrimSpace(s[:bestIdx])
	right = strings.TrimSpace(s[bestIdx+bestLen:])
	if left == "" || right == "" {
		return "", "", false
	}
	return left, right, true
}

var (
	pctOfRe        = regexp.MustCompile(`(?i)^(.+?)%\s+of\s+(.+)$`)
	trailingUnitRe = regexp.MustCompile(`^(.*?)\s*(°?[a-zA-Z]+)$`)
)

func evalCalculator(query string) *SearchResult {
	expr := strings.TrimSpace(query)
	if expr == "" || len(expr) > 200 {
		return nil
	}

	makeResult := func(title, raw string) *SearchResult {
		return &SearchResult{
			ID:          "calc:result",
			Title:       title,
			Subtitle:    expr + " · Press Enter to copy",
			Category:    "calc",
			Mime:        "text/plain",
			Score:       10.0,
			MatchReason: "Calculator",
			Snippet:     raw,
			CopyText:    raw,
			Icon:        "accessories-calculator-symbolic",
		}
	}

	// 1. Base / Unit conversions: "<expr> [unit] (to|in) <target>"
	if left, right, ok := splitLastConversion(expr); ok {
		rightL := strings.ToLower(right)
		// 1a. Base conversion (hex/dec/bin/oct)
		switch rightL {
		case "hex", "hexadecimal", "dec", "decimal", "bin", "binary", "oct", "octal":
			val, ok := evalMathExpr(left, false)
			if !ok || math.Abs(val-math.Round(val)) > 1e-9 || math.Abs(val) > 9e15 {
				return nil
			}
			iv := int64(math.Round(val))
			neg := iv < 0
			abs := uint64(iv)
			if neg {
				abs = uint64(-iv)
			}
			prefix := ""
			if neg {
				prefix = "-"
			}
			switch rightL {
			case "hex", "hexadecimal":
				ans := prefix + "0x" + strconv.FormatUint(abs, 16)
				return makeResult(ans, ans)
			case "bin", "binary":
				ans := prefix + "0b" + strconv.FormatUint(abs, 2)
				return makeResult(ans, ans)
			case "oct", "octal":
				ans := prefix + "0o" + strconv.FormatUint(abs, 8)
				return makeResult(ans, ans)
			case "dec", "decimal":
				raw := strconv.FormatInt(iv, 10)
				return makeResult(addThousandsCommas(raw), raw)
			}
		}

		// 1b. Unit conversion
		if toU, ok := calcUnits[rightL]; ok {
			m := trailingUnitRe.FindStringSubmatch(left)
			if len(m) == 3 {
				exprPart := strings.TrimSpace(m[1])
				fromKey := strings.ToLower(m[2])
				if fromU, ok := calcUnits[fromKey]; ok && fromU.kind == toU.kind && exprPart != "" {
					val, ok := evalMathExpr(exprPart, false)
					if !ok {
						return nil
					}
					var converted float64
					if fromU.kind == "temp" {
						converted, ok = convertTemp(val, fromU.label, toU.label)
						if !ok {
							return nil
						}
					} else {
						converted = val * fromU.factor / toU.factor
					}
					if math.IsNaN(converted) || math.IsInf(converted, 0) {
						return nil
					}
					disp, raw := formatCalcNumber(converted, 4)
					return makeResult(disp+" "+toU.label, raw)
				}
			}
		}
		return nil
	}

	// 2. Percentage expression: "<lhs>% of <rhs>"
	if m := pctOfRe.FindStringSubmatch(expr); len(m) == 3 {
		lhs, ok1 := evalMathExpr(strings.TrimSpace(m[1]), false)
		rhs, ok2 := evalMathExpr(strings.TrimSpace(m[2]), false)
		if ok1 && ok2 {
			val := (lhs / 100.0) * rhs
			if !math.IsNaN(val) && !math.IsInf(val, 0) {
				disp, raw := formatCalcNumber(val, 6)
				return makeResult(disp, raw)
			}
		}
		return nil
	}

	// 3. General math expression (rejects plain single decimal numbers like "2026")
	val, ok := evalMathExpr(expr, true)
	if !ok {
		return nil
	}
	disp, raw := formatCalcNumber(val, 6)
	return makeResult(disp, raw)
}

// --- Smart Web Search & Direct URL Results ---
var webTLDs = map[string]bool{
	"com": true, "org": true, "net": true, "io": true, "dev": true, "app": true,
	"ai": true, "gg": true, "co": true, "edu": true, "gov": true, "uk": true,
	"de": true, "fr": true, "jp": true, "ca": true, "au": true, "nl": true,
	"se": true, "ch": true, "es": true, "it": true, "br": true, "in": true,
	"kr": true, "eu": true, "us": true, "me": true, "tv": true, "xyz": true,
	"info": true, "site": true, "cloud": true, "land": true, "wiki": true,
	"news": true, "social": true, "page": true, "live": true, "run": true,
	"fm": true, "ly": true, "be": true, "to": true, "cc": true, "tr": true,
	"pl": true, "fi": true, "no": true, "dk": true, "nz": true, "sg": true,
	"tw": true, "ru": true, "ua": true, "pro": true, "tech": true, "online": true,
	"design": true, "studio": true, "tools": true, "systems": true,
}

func isSafeHTTPURL(raw string) bool {
	if raw == "" || len(raw) > 2048 {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] == 0x7f {
			return false
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	host := u.Hostname()
	if host == "" {
		return false
	}
	return true
}

func parseDirectURL(q string) (string, bool) {
	if strings.ContainsAny(q, " \t\r\n") {
		return "", false
	}
	lower := strings.ToLower(q)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		if isSafeHTTPURL(q) {
			return q, true
		}
		return "", false
	}
	// Reject explicit non-http schemes (e.g. javascript:, file:) or relative file paths
	if strings.Contains(q, "://") || strings.HasPrefix(q, "/") || strings.HasPrefix(q, "./") || strings.HasPrefix(q, "~/") || strings.HasPrefix(lower, "javascript:") || strings.HasPrefix(lower, "file:") || strings.HasPrefix(lower, "data:") {
		return "", false
	}
	// Check bare domain.tld[/path]
	hostPort := q
	if idx := strings.IndexAny(hostPort, "/?#"); idx >= 0 {
		hostPort = hostPort[:idx]
	}
	host := hostPort
	if colon := strings.LastIndexByte(hostPort, ':'); colon >= 0 {
		port := hostPort[colon+1:]
		if port == "" {
			return "", false
		}
		for i := 0; i < len(port); i++ {
			if port[i] < '0' || port[i] > '9' {
				return "", false
			}
		}
		host = hostPort[:colon]
	}
	if host == "" || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return "", false
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return "", false
	}
	for _, lbl := range labels {
		if lbl == "" || strings.HasPrefix(lbl, "-") || strings.HasSuffix(lbl, "-") {
			return "", false
		}
		for i := 0; i < len(lbl); i++ {
			c := lbl[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
				return "", false
			}
		}
	}
	tld := strings.ToLower(labels[len(labels)-1])
	if !webTLDs[tld] {
		return "", false
	}
	candidate := "https://" + q
	if !isSafeHTTPURL(candidate) {
		return "", false
	}
	return candidate, true
}

func evalWebQuery(query string) *SearchResult {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil
	}

	// 1. Search engine prefixes: g <q>, yt <q>, gh <q>, wiki <q>
	if sp := strings.IndexByte(q, ' '); sp > 0 {
		prefix := strings.ToLower(q[:sp])
		term := strings.TrimSpace(q[sp+1:])
		if term != "" {
			type engineSpec struct {
				id     string
				name   string
				urlFmt string
			}
			engines := map[string]engineSpec{
				"g":    {id: "web:google", name: "Google", urlFmt: "https://www.google.com/search?q=%s"},
				"yt":   {id: "web:youtube", name: "YouTube", urlFmt: "https://www.youtube.com/results?search_query=%s"},
				"gh":   {id: "web:github", name: "GitHub", urlFmt: "https://github.com/search?q=%s"},
				"wiki": {id: "web:wikipedia", name: "Wikipedia", urlFmt: "https://en.wikipedia.org/w/index.php?search=%s"},
			}
			if eng, ok := engines[prefix]; ok {
				safeURL := fmt.Sprintf(eng.urlFmt, url.QueryEscape(term))
				return &SearchResult{
					ID:          eng.id,
					Title:       fmt.Sprintf("Search %s: %s", eng.name, term),
					Subtitle:    fmt.Sprintf("Open %s search in browser", eng.name),
					Path:        safeURL,
					Category:    "web",
					Mime:        "text/uri-list",
					Score:       9.5,
					MatchReason: eng.name,
					Snippet:     safeURL,
					Icon:        "web-browser-symbolic",
					Exec:        "", // Never run untrusted query through sh -c; opened directly via xdg-open(Path)
				}
			}
		}
	}

	// 2. Direct URL (https://..., http://..., or domain.tld/...)
	if safeURL, ok := parseDirectURL(q); ok {
		return &SearchResult{
			ID:          "web:url",
			Title:       "Open " + safeURL,
			Subtitle:    "Open URL in browser",
			Path:        safeURL,
			Category:    "web",
			Mime:        "text/uri-list",
			Score:       9.5,
			MatchReason: "URL",
			Snippet:     safeURL,
			Icon:        "web-browser-symbolic",
			Exec:        "", // Opened directly via xdg-open(Path) without sh -c
		}
	}

	return nil
}

// Curated Omarchy quick actions surfaced on empty query alongside top frecency items
var quickActionPriority = map[string]float64{
	"cmd:appearance.theme":           0.09,
	"cmd:appearance.background":      0.08,
	"cmd:trigger.capture.screenshot": 0.07,
	"cmd:system.lock":                0.06,
	"cmd:update.omarchy":             0.05,
	"cmd:learn.keybindings":          0.04,
	"cmd:omarchy.classic-menu":       0.03,
}

// --- Hybrid Search (Clipstral semantic + lexical boost) ---
func lexicalScore(qLower string, terms []string, it *IndexItem) float64 {
	titleL := strings.ToLower(it.Title)
	pathL := strings.ToLower(it.Path)
	subL := strings.ToLower(it.Subtitle)
	snipL := strings.ToLower(it.Snippet)

	var score float64
	if titleL == qLower {
		score += 1.2
	} else if strings.HasPrefix(titleL, qLower) {
		score += 0.85
	} else if strings.Contains(titleL, qLower) {
		score += 0.55
	} else if strings.Contains(subL, qLower) {
		score += 0.35
	} else if strings.Contains(pathL, qLower) {
		score += 0.25
	} else if strings.Contains(snipL, qLower) {
		score += 0.22
	}

	if len(terms) > 1 {
		hits := 0
		for _, t := range terms {
			if strings.Contains(titleL, t) || strings.Contains(subL, t) || strings.Contains(pathL, t) || strings.Contains(snipL, t) {
				hits++
			}
		}
		if hits == len(terms) {
			score += 0.30
		} else if hits > 0 {
			score += 0.12 * float64(hits) / float64(len(terms))
		}
	}
	if it.Category == "apps" && score > 0 {
		score += 0.15
	} else if it.Category == "commands" && score > 0 {
		// Boost primary Omarchy actions, but keep install.*/remove.* below installed apps on bare app-name queries.
		if strings.HasPrefix(it.Path, "install.") || strings.HasPrefix(it.Path, "remove.") {
			score -= 0.05
		} else {
			score += 0.10
		}
	}
	return score
}

func (d *Daemon) handleSearch(req Request) map[string]any {
	t0 := time.Now()
	limit := req.Limit
	if limit <= 0 || limit > 60 {
		limit = 24
	}
	cat := strings.ToLower(strings.TrimSpace(req.Category))
	if cat == "" {
		cat = "all"
	}
	q := strings.TrimSpace(req.Query)
	qLower := strings.ToLower(q)
	terms := strings.Fields(qLower)

	var instantResults []SearchResult
	if q != "" {
		if cat == "all" || cat == "calc" {
			if cr := evalCalculator(q); cr != nil {
				instantResults = append(instantResults, *cr)
			}
		}
		if cat == "all" || cat == "web" {
			if wr := evalWebQuery(q); wr != nil {
				instantResults = append(instantResults, *wr)
			}
		}
	}

	if cat == "calc" || cat == "web" {
		return map[string]any{
			"ok":       true,
			"query_ms": math.Round(float64(time.Since(t0).Microseconds())/100.0) / 10.0,
			"mode":     cat,
			"results":  instantResults,
		}
	}

	var qVec []float32
	mode := "recent"
	if q != "" {
		if len(instantResults) > 0 {
			// Instant calc/web result: avoid Clipstral HTTP latency so response stays < 0.5 ms.
			mode = instantResults[0].Category + "+fuzzy"
		} else if v, ok := d.embedQuery(q); ok {
			qVec = v
			mode = "clipstral+fuzzy"
		} else {
			mode = "fuzzy"
		}
	}

	now := time.Now().Unix()
	d.mu.RLock()
	d.frecMu.RLock()
	cands := make([]SearchResult, 0, len(instantResults)+len(d.items))
	cands = append(cands, instantResults...)
	for _, it := range d.items {
		if cat != "all" && it.Category != cat {
			continue
		}
		if q == "" {
			// Empty query: top frecency apps & commands + curated quick actions + recent files
			var sc float64
			reason := "Recent"
			if entry, ok := d.frecency[it.ID]; ok && entry.Count > 0 && (it.Category == "apps" || it.Category == "commands") {
				sc = 2.0 + frecencyBoost(entry, now)
				reason = "Frequent"
			} else if it.Category == "commands" {
				if prio, ok := quickActionPriority[it.ID]; ok {
					sc = 1.2 + prio
					reason = "Quick Action"
				} else if cat == "commands" {
					sc = 0.5 + float64(it.Mtime)/1e12
					reason = "Command"
				} else {
					continue
				}
			} else if it.Category == "apps" {
				if cat == "apps" {
					sc = 0.8 + float64(it.Mtime)/1e12
				} else {
					sc = float64(it.Mtime) / 1e10
				}
				reason = "Application"
			} else {
				sc = float64(it.Mtime) / 1e10
				if it.Category == "images" || it.Category == "docs" {
					sc += 0.05
				}
			}
			cands = append(cands, SearchResult{
				ID: it.ID, Title: it.Title, Subtitle: it.Subtitle, Path: it.Path,
				Category: it.Category, Mime: it.Mime, Score: sc, MatchReason: reason,
				Snippet: trimSnippet(it.Snippet, 260), Thumb: it.Thumb, Icon: it.Icon,
				Exec: it.Exec, SizeBytes: it.Size, Mtime: it.Mtime,
			})
			continue
		}

		lex := lexicalScore(qLower, terms, it)
		var sem float64
		if qVec != nil && it.HasVec {
			sem = dotProduct(qVec, it.Vec)
		}
		// Clipstral cross-modal (text->image/video) cosine ranges ~0.16..0.48 for strong matches;
		// text->text cosine baseline is ~0.48..0.85. Calibrate both onto a clean 0..1 scale.
		var semNorm float64
		if it.Category == "images" || it.Category == "videos" {
			semNorm = (sem - 0.14) * 2.8
		} else {
			semNorm = (sem - 0.52) * 2.6
		}
		if semNorm < 0 {
			semNorm = 0
		}
		total := semNorm + lex
		if lex == 0 && semNorm < 0.14 {
			continue
		}
		var fBoost float64
		if it.Category == "apps" || it.Category == "commands" {
			if entry, ok := d.frecency[it.ID]; ok && entry.Count > 0 {
				fBoost = frecencyBoost(entry, now)
				total += fBoost
			}
		}
		reason := "Filename"
		if it.Category == "commands" {
			reason = "Command"
		} else if it.Category == "apps" {
			reason = "Application"
		}
		if qVec != nil && it.HasVec && semNorm >= 0.14 {
			pct := int(math.Min(99, math.Max(1, math.Round(semNorm*100))))
			if lex > 0.4 {
				reason = fmt.Sprintf("Match · Clipstral %d%%", pct)
			} else {
				reason = fmt.Sprintf("Clipstral ANE %d%%", pct)
			}
		} else if fBoost > 0 {
			reason = "Frequent"
		}
		cands = append(cands, SearchResult{
			ID: it.ID, Title: it.Title, Subtitle: it.Subtitle, Path: it.Path,
			Category: it.Category, Mime: it.Mime, Score: total, MatchReason: reason,
			Snippet: trimSnippet(it.Snippet, 320), Thumb: it.Thumb, Icon: it.Icon,
			Exec: it.Exec, SizeBytes: it.Size, Mtime: it.Mtime,
		})
	}
	d.frecMu.RUnlock()
	d.mu.RUnlock()

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].Score == cands[j].Score {
			if cands[i].Mtime == cands[j].Mtime {
				return cands[i].Title < cands[j].Title
			}
			return cands[i].Mtime > cands[j].Mtime
		}
		return cands[i].Score > cands[j].Score
	})
	if len(cands) > limit {
		cands = cands[:limit]
	}

	return map[string]any{
		"ok":       true,
		"query_ms": math.Round(float64(time.Since(t0).Microseconds())/100.0) / 10.0,
		"mode":     mode,
		"results":  cands,
	}
}

func trimSnippet(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "…"
}

func unitActive(unit string) bool {
	return exec.Command("systemctl", "--user", "is-active", "--quiet", unit).Run() == nil
}

func whisperRecording() bool {
	rt := os.Getenv("XDG_RUNTIME_DIR")
	if rt == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(rt, "ane-whisper.recording"))
	return err == nil
}

func (d *Daemon) handleStatus() map[string]any {
	d.mu.RLock()
	var total, apps, commands, images, videos, docs, files, embedded int
	for _, it := range d.items {
		total++
		if it.HasVec {
			embedded++
		}
		switch it.Category {
		case "apps":
			apps++
		case "commands":
			commands++
		case "images":
			images++
		case "videos":
			videos++
		case "docs":
			docs++
		default:
			files++
		}
	}
	d.mu.RUnlock()

	d.stateMu.RLock()
	ready := d.clipstralReady
	indexing := d.indexing
	done := d.indexDone
	todo := d.indexTotal
	cur := d.currentFile
	d.stateMu.RUnlock()

	gameActive := isGameRunning()
	backendStr := "H16 ANE + G17P Vulkan (standby)"
	if gameActive {
		backendStr = "Paused while gaming (safe mode)"
	} else if ready {
		backendStr = "H16 ANE + G17P Vulkan"
	}

	prog := 1.0
	if indexing && todo > 0 {
		prog = float64(done) / float64(todo)
	}
	_, whisperErr := exec.LookPath("ane-whisper")

	return map[string]any{
		"ok": true,
		"clipstral": map[string]any{
			"ready":   ready,
			"backend": backendStr,
			"model":   "Mistral-Multimodal-Embed-1B",
		},
		"index": map[string]any{
			"total":        total,
			"embedded":     embedded,
			"apps":         apps,
			"commands":     commands,
			"images":       images,
			"videos":       videos,
			"docs":         docs,
			"files":        files,
			"indexing":     indexing,
			"progress":     prog,
			"current_file": cur,
		},
		"services": map[string]any{
			"voice_isolate": map[string]any{
				"active": unitActive("ane-voice-isolate.service"),
				"device": "ANE Voice Isolated Mic",
			},
			"camera_denoise": map[string]any{
				"active": unitActive("aurora-camera-denoise.service"),
				"models": "VGA / 720p / 1080p H16 ANE",
			},
			"whisper": map[string]any{
				"ready":     whisperErr == nil,
				"recording": whisperRecording(),
				"hotkey":    "Super+H / Alt+Space",
			},
		},
	}
}

var aneMsRe = regexp.MustCompile(`\bane=([0-9]+(?:\.[0-9]+)?)\s*ms\b`)

func parseANEMs(s string) (float64, bool) {
	m := aneMsRe.FindStringSubmatch(s)
	if len(m) < 2 {
		return 0, false
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func unquoteSystemdVal(v string) string {
	if len(v) >= 3 && strings.HasPrefix(v, "$'") && strings.HasSuffix(v, "'") {
		v = v[2 : len(v)-1]
		v = strings.ReplaceAll(v, `\'`, `'`)
		v = strings.ReplaceAll(v, `\\`, `\`)
		return v
	}
	if len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
		return v[1 : len(v)-1]
	}
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		return v[1 : len(v)-1]
	}
	return v
}

// sessionEnv returns the live graphical user session environment so apps,
// Omarchy actions, xdg-open, and wl-copy always see WAYLAND_DISPLAY, DISPLAY,
// HYPRLAND_INSTANCE_SIGNATURE, OMARCHY_PATH, and /usr/share/omarchy/bin even
// if ane-spotlightd booted before the compositor finished importing them.
func (d *Daemon) sessionEnv() []string {
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	if !d.disableSystemctl {
		if out, err := exec.Command("systemctl", "--user", "show-environment").Output(); err == nil {
			for _, line := range strings.Split(string(out), "\n") {
				line = strings.TrimSpace(line)
				if k, v, ok := strings.Cut(line, "="); ok && k != "" {
					envMap[k] = unquoteSystemdVal(v)
				}
			}
		}
	}
	rt := envMap["XDG_RUNTIME_DIR"]
	if rt == "" {
		rt = fmt.Sprintf("/run/user/%d", os.Getuid())
		envMap["XDG_RUNTIME_DIR"] = rt
	}
	if envMap["WAYLAND_DISPLAY"] == "" {
		if entries, err := os.ReadDir(rt); err == nil {
			for _, e := range entries {
				name := e.Name()
				if strings.HasPrefix(name, "wayland-") && !strings.HasSuffix(name, ".lock") {
					envMap["WAYLAND_DISPLAY"] = name
					break
				}
			}
		}
	}
	if envMap["HYPRLAND_INSTANCE_SIGNATURE"] == "" {
		if entries, err := os.ReadDir(filepath.Join(rt, "hypr")); err == nil {
			for _, e := range entries {
				if e.IsDir() {
					envMap["HYPRLAND_INSTANCE_SIGNATURE"] = e.Name()
					break
				}
			}
		}
	}
	if st, err := os.Stat("/usr/share/omarchy/bin"); err == nil && st.IsDir() {
		p := envMap["PATH"]
		if !strings.Contains(":"+p+":", ":/usr/share/omarchy/bin:") {
			if p == "" {
				envMap["PATH"] = "/usr/share/omarchy/bin:/usr/local/bin:/usr/bin"
			} else {
				envMap["PATH"] = "/usr/share/omarchy/bin:" + p
			}
		}
	}
	out := make([]string, 0, len(envMap))
	for k, v := range envMap {
		out = append(out, k+"="+v)
	}
	return out
}

func (d *Daemon) startDetached(name string, args ...string) error {
	// Launch user apps and commands in their own transient app.slice scope so
	// restarting ane-spotlightd.service never kills apps launched from Spotlight.
	launchName := name
	launchArgs := args
	if !d.disableSystemctl {
		if sr, err := exec.LookPath("systemd-run"); err == nil {
			launchName = sr
			launchArgs = append([]string{"--user", "--scope", "--quiet", "--collect", "--slice=app.slice", "--", name}, args...)
		}
	}
	cmd := exec.Command(launchName, launchArgs...)
	cmd.Env = d.sessionEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		log.Printf("ane-spotlightd: start %s failed: %v", name, err)
		return err
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}

func (d *Daemon) handleAction(req Request) map[string]any {
	switch req.Action {
	case "toggle_voice_isolate":
		active := unitActive("ane-voice-isolate.service")
		verb := "start"
		if active {
			verb = "stop"
		}
		if err := exec.Command("systemctl", "--user", verb, "ane-voice-isolate.service").Run(); err != nil {
			return map[string]any{"ok": false, "message": err.Error()}
		}
		msg := "ANE Voice Isolated Mic enabled"
		if active {
			msg = "ANE Voice Isolated Mic paused"
		}
		return map[string]any{"ok": true, "active": !active, "message": msg}

	case "reindex":
		select {
		case d.reindexCh <- struct{}{}:
		default:
		}
		return map[string]any{"ok": true, "message": "Incremental Clipstral re-index started"}

	case "whisper_toggle":
		if err := d.startDetached("/usr/local/bin/ane-whisper", "toggle"); err != nil {
			return map[string]any{"ok": false, "message": "ane-whisper failed: " + err.Error()}
		}
		return map[string]any{"ok": true, "message": "Toggled ANE Whisper dictation"}

	case "upscale":
		if req.Path == "" {
			return map[string]any{"ok": false, "message": "missing path"}
		}
		ext := filepath.Ext(req.Path)
		outPath := strings.TrimSuffix(req.Path, ext) + "_2x_ane.png"
		out, err := exec.Command("/usr/local/bin/ane-upscale", req.Path, outPath).CombinedOutput()
		msg := strings.TrimSpace(string(out))
		if err != nil {
			return map[string]any{"ok": false, "message": msg}
		}
		select {
		case d.fileEventCh <- outPath:
		default:
		}
		resp := map[string]any{"ok": true, "out_path": outPath, "message": msg}
		if aneMs, ok := parseANEMs(msg); ok {
			resp["ane_ms"] = aneMs
		}
		return resp

	case "bg_blur":
		if req.Path == "" {
			return map[string]any{"ok": false, "message": "missing path"}
		}
		ext := filepath.Ext(req.Path)
		outPath := strings.TrimSuffix(req.Path, ext) + "_blur_ane.png"
		out, err := exec.Command("/usr/local/bin/ane-bg-blur", req.Path, outPath).CombinedOutput()
		msg := strings.TrimSpace(string(out))
		if err != nil {
			return map[string]any{"ok": false, "message": msg}
		}
		select {
		case d.fileEventCh <- outPath:
		default:
		}
		resp := map[string]any{"ok": true, "out_path": outPath, "message": msg}
		if aneMs, ok := parseANEMs(msg); ok {
			resp["ane_ms"] = aneMs
		}
		return resp

	case "copy_text":
		txt := req.Text
		if txt == "" {
			txt = req.Path
		}
		if txt == "" {
			return map[string]any{"ok": false, "message": "missing text"}
		}
		var cmd *exec.Cmd
		if len(txt) < 32768 {
			cmd = exec.Command("wl-copy", "--", txt)
		} else {
			cmd = exec.Command("wl-copy")
			cmd.Stdin = strings.NewReader(txt)
		}
		cmd.Env = d.sessionEnv()
		if err := cmd.Run(); err != nil {
			return map[string]any{"ok": false, "message": "wl-copy failed: " + err.Error()}
		}
		return map[string]any{"ok": true, "message": "Copied to clipboard"}

	case "open_url":
		target := req.URL
		if target == "" {
			target = req.Path
		}
		if target == "" {
			target = req.Text
		}
		if !isSafeHTTPURL(target) {
			return map[string]any{"ok": false, "message": "invalid or unsupported URL"}
		}
		if err := d.startDetached("xdg-open", target); err != nil {
			return map[string]any{"ok": false, "message": err.Error()}
		}
		return map[string]any{"ok": true, "message": "Opened " + target}

	case "open":
		if isSafeHTTPURL(req.URL) {
			if err := d.startDetached("xdg-open", req.URL); err != nil {
				return map[string]any{"ok": false, "message": err.Error()}
			}
			return map[string]any{"ok": true, "message": "Opened " + req.URL}
		}
		if isSafeHTTPURL(req.Path) {
			if err := d.startDetached("xdg-open", req.Path); err != nil {
				return map[string]any{"ok": false, "message": err.Error()}
			}
			return map[string]any{"ok": true, "message": "Opened " + req.Path}
		}
		if req.ID != "" {
			d.mu.RLock()
			it, ok := d.items[req.ID]
			var itemExec, itemCat, itemID, itemPath string
			if ok {
				itemExec = it.Exec
				itemCat = it.Category
				itemID = it.ID
				itemPath = it.Path
			}
			d.mu.RUnlock()
			if ok && (itemCat == "apps" || itemCat == "commands") && (itemExec != "" || strings.HasSuffix(itemPath, ".desktop")) {
				d.recordLaunch(Request{ID: itemID})
				if itemCat == "apps" && strings.HasSuffix(itemPath, ".desktop") {
					if _, err := exec.LookPath("gio"); err == nil {
						if err := d.startDetached("gio", "launch", itemPath); err == nil {
							return map[string]any{"ok": true, "message": "Launched app"}
						}
					}
				}
				if itemExec != "" {
					if err := d.startDetached("sh", "-c", itemExec); err != nil {
						return map[string]any{"ok": false, "message": err.Error()}
					}
					return map[string]any{"ok": true, "message": "Launched app"}
				}
			}
		}
		if req.Exec != "" {
			if !d.isTrustedExec(req.Exec) {
				return map[string]any{"ok": false, "message": "untrusted exec command"}
			}
			d.recordLaunch(req)
			if err := d.startDetached("sh", "-c", req.Exec); err != nil {
				return map[string]any{"ok": false, "message": err.Error()}
			}
			return map[string]any{"ok": true, "message": "Launched app"}
		}
		if req.Path != "" {
			pLower := strings.ToLower(req.Path)
			if strings.HasPrefix(pLower, "javascript:") || strings.HasPrefix(pLower, "data:") {
				return map[string]any{"ok": false, "message": "unsupported URI scheme"}
			}
			if strings.HasPrefix(req.Path, "-") || !filepath.IsAbs(req.Path) {
				return map[string]any{"ok": false, "message": "invalid file path"}
			}
			d.recordLaunch(req)
			if err := d.startDetached("xdg-open", req.Path); err != nil {
				return map[string]any{"ok": false, "message": err.Error()}
			}
			return map[string]any{"ok": true, "message": "Opened " + filepath.Base(req.Path)}
		}
		return map[string]any{"ok": false, "message": "missing path or exec"}

	case "reveal":
		if req.Path == "" {
			return map[string]any{"ok": false, "message": "missing path"}
		}
		if err := d.startDetached("xdg-open", filepath.Dir(req.Path)); err != nil {
			return map[string]any{"ok": false, "message": err.Error()}
		}
		return map[string]any{"ok": true, "message": "Opened folder"}

	default:
		return map[string]any{"ok": false, "message": "unknown action: " + req.Action}
	}
}

func (d *Daemon) handleConn(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(185 * time.Second))
	scanner := bufio.NewScanner(c)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	if !scanner.Scan() {
		return
	}
	var req Request
	if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
		b, _ := json.Marshal(map[string]any{"ok": false, "message": err.Error()})
		_, _ = c.Write(append(b, '\n'))
		return
	}
	var resp map[string]any
	switch req.Op {
	case "search":
		resp = d.handleSearch(req)
	case "status":
		resp = d.handleStatus()
	case "action":
		resp = d.handleAction(req)
	default:
		resp = map[string]any{"ok": false, "message": "unknown op"}
	}
	b, _ := json.Marshal(resp)
	_, _ = c.Write(append(b, '\n'))
}

func main() {
	home, _ := os.UserHomeDir()
	rt := os.Getenv("XDG_RUNTIME_DIR")
	if rt == "" {
		rt = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	clipstralURL := flag.String("clipstral", "http://127.0.0.1:8788", "Clipstral lily server URL")
	sockPath := flag.String("sock", filepath.Join(rt, "ane-spotlight.sock"), "Unix socket path")
	dataDir := flag.String("data", filepath.Join(home, ".local/share/ane-spotlight"), "Persistent index dir")
	thumbDir := flag.String("thumbs", filepath.Join(home, ".cache/ane-spotlight/thumbs"), "Thumbnail cache dir")
	flag.Parse()

	d := newDaemon(home, *clipstralURL, *sockPath, *dataDir, *thumbDir)
	d.loadIndex()
	d.loadFrecency()

	_ = os.Remove(*sockPath)
	ln, err := net.Listen("unix", *sockPath)
	if err != nil {
		log.Fatalf("listen %s: %v", *sockPath, err)
	}
	_ = os.Chmod(*sockPath, 0o600)
	log.Printf("ane-spotlightd listening on %s (clipstral=%s)", *sockPath, *clipstralURL)

	// Background health, game-safe guard, auto-idle-unload (3m), & incremental loop
	go func() {
		d.scanAll()
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-d.reindexCh:
				d.scanAll()
			case p := <-d.fileEventCh:
				time.Sleep(150 * time.Millisecond)
				d.indexSinglePath(p)
			case <-ticker.C:
				if isGameRunning() {
					d.stateMu.Lock()
					d.gamePaused = true
					d.stateMu.Unlock()
					d.stopClipstral("game detected")
					continue
				}
				d.stateMu.Lock()
				wasPaused := d.gamePaused
				d.gamePaused = false
				last := d.lastUsed
				busy := d.indexing
				d.stateMu.Unlock()

				// Drain queued inotify updates once game exits
				if wasPaused {
					d.pendingMu.Lock()
					pending := make([]string, 0, len(d.pendingPaths))
					for p := range d.pendingPaths {
						pending = append(pending, p)
					}
					d.pendingPaths = make(map[string]bool)
					d.pendingMu.Unlock()
					for i, p := range pending {
						if isGameRunning() {
							d.pendingMu.Lock()
							for _, rem := range pending[i:] {
								d.pendingPaths[rem] = true
							}
							d.pendingMu.Unlock()
							break
						}
						d.indexSinglePath(p)
					}
				}

				// Auto-unload Clipstral after 3 minutes idle to free 1.75 GB GPU RAM & 126 ANE programs
				if !busy && !last.IsZero() && time.Since(last) > 3*time.Minute {
					d.stopClipstral("idle timeout (3m)")
				} else if unitActive("ane-clipstral.service") {
					d.checkClipstralHealth()
				}
			}
		}
	}()

	go d.runInotifyWatcher()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		_ = os.Remove(*sockPath)
		os.Exit(0)
	}()

	for {
		c, err := ln.Accept()
		if err != nil {
			continue
		}
		go d.handleConn(c)
	}
}
