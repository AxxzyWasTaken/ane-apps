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
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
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
	Category string    `json:"category"` // apps, images, videos, docs, files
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
	Path     string `json:"path"`
	Exec     string `json:"exec"`
}

type Daemon struct {
	home         string
	clipstralURL string
	sockPath     string
	indexPath    string
	thumbDir     string
	httpClient   *http.Client

	mu            sync.RWMutex
	items         map[string]*IndexItem
	queryCache    map[string][]float32
	queryCacheOrd []string

	stateMu        sync.RWMutex
	clipstralReady bool
	indexing       bool
	indexDone      int
	indexTotal     int
	currentFile    string
	lastUsed       time.Time
	gamePaused     bool
	clipStarting   bool
	pendingMu      sync.Mutex
	pendingPaths   map[string]bool
	reindexCh      chan struct{}
	fileEventCh    chan string
}

func newDaemon(home, clipstralURL, sockPath, dataDir, thumbDir string) *Daemon {
	return &Daemon{
		home:         home,
		clipstralURL: strings.TrimRight(clipstralURL, "/"),
		sockPath:     sockPath,
		indexPath:    filepath.Join(dataDir, "index.bin"),
		thumbDir:     thumbDir,
		httpClient:   &http.Client{Timeout: 60 * time.Second},
		items:        make(map[string]*IndexItem),
		queryCache:   make(map[string][]float32),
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
	if !unitActive("ane-clipstral.service") {
		d.stateMu.Lock()
		d.clipstralReady = false
		d.stateMu.Unlock()
		return
	}
	log.Printf("ane-spotlightd: stopping ane-clipstral.service (%s)", reason)
	_ = exec.Command("systemctl", "--user", "stop", "ane-clipstral.service").Run()
	d.stateMu.Lock()
	d.clipstralReady = false
	d.stateMu.Unlock()
}

// ensureClipstralAsync starts ane-clipstral.service on demand when no game is running.
func (d *Daemon) ensureClipstralAsync() {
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
		if prev, ok := d.items[it.ID]; ok && prev.Mtime == it.Mtime && prev.Size == it.Size && prev.HasVec {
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
	for _, root := range append(d.watchedRoots(), filepath.Join(d.home, ".local/share/applications")) {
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

	var qVec []float32
	mode := "recent"
	if q != "" {
		if v, ok := d.embedQuery(q); ok {
			qVec = v
			mode = "clipstral+fuzzy"
		} else {
			mode = "fuzzy"
		}
	}

	d.mu.RLock()
	cands := make([]SearchResult, 0, len(d.items))
	for _, it := range d.items {
		if cat != "all" && it.Category != cat {
			continue
		}
		if q == "" {
			// Empty query: show most recently modified files/images/docs or top apps
			sc := float64(it.Mtime) / 1e10
			if it.Category == "images" || it.Category == "docs" {
				sc += 0.05
			}
			cands = append(cands, SearchResult{
				ID: it.ID, Title: it.Title, Subtitle: it.Subtitle, Path: it.Path,
				Category: it.Category, Mime: it.Mime, Score: sc, MatchReason: "Recent",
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
		reason := "Filename"
		if qVec != nil && it.HasVec && semNorm >= 0.14 {
			pct := int(math.Min(99, math.Max(1, math.Round(semNorm*100))))
			if lex > 0.4 {
				reason = fmt.Sprintf("Match · Clipstral %d%%", pct)
			} else {
				reason = fmt.Sprintf("Clipstral ANE %d%%", pct)
			}
		}
		cands = append(cands, SearchResult{
			ID: it.ID, Title: it.Title, Subtitle: it.Subtitle, Path: it.Path,
			Category: it.Category, Mime: it.Mime, Score: total, MatchReason: reason,
			Snippet: trimSnippet(it.Snippet, 320), Thumb: it.Thumb, Icon: it.Icon,
			Exec: it.Exec, SizeBytes: it.Size, Mtime: it.Mtime,
		})
	}
	d.mu.RUnlock()

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].Score == cands[j].Score {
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
	var total, apps, images, videos, docs, files, embedded int
	for _, it := range d.items {
		total++
		if it.HasVec {
			embedded++
		}
		switch it.Category {
		case "apps":
			apps++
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
		cmd := exec.Command("/usr/local/bin/ane-whisper", "toggle")
		_ = cmd.Start()
		return map[string]any{"ok": true, "message": "Toggled ANE Whisper dictation"}

	case "upscale":
		if req.Path == "" {
			return map[string]any{"ok": false, "message": "missing path"}
		}
		ext := filepath.Ext(req.Path)
		outPath := strings.TrimSuffix(req.Path, ext) + "_2x_ane.png"
		out, err := exec.Command("/usr/local/bin/ane-upscale", req.Path, outPath).CombinedOutput()
		if err != nil {
			return map[string]any{"ok": false, "message": strings.TrimSpace(string(out))}
		}
		select {
		case d.fileEventCh <- outPath:
		default:
		}
		return map[string]any{"ok": true, "out_path": outPath, "message": strings.TrimSpace(string(out))}

	case "bg_blur":
		if req.Path == "" {
			return map[string]any{"ok": false, "message": "missing path"}
		}
		ext := filepath.Ext(req.Path)
		outPath := strings.TrimSuffix(req.Path, ext) + "_blur_ane.png"
		out, err := exec.Command("/usr/local/bin/ane-bg-blur", req.Path, outPath).CombinedOutput()
		if err != nil {
			return map[string]any{"ok": false, "message": strings.TrimSpace(string(out))}
		}
		select {
		case d.fileEventCh <- outPath:
		default:
		}
		return map[string]any{"ok": true, "out_path": outPath, "message": strings.TrimSpace(string(out))}

	case "open":
		if req.Exec != "" {
			cmd := exec.Command("sh", "-c", req.Exec)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			_ = cmd.Start()
			return map[string]any{"ok": true, "message": "Launched app"}
		}
		if req.Path != "" {
			cmd := exec.Command("xdg-open", req.Path)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			_ = cmd.Start()
			return map[string]any{"ok": true, "message": "Opened " + filepath.Base(req.Path)}
		}
		return map[string]any{"ok": false, "message": "missing path or exec"}

	case "reveal":
		if req.Path == "" {
			return map[string]any{"ok": false, "message": "missing path"}
		}
		cmd := exec.Command("xdg-open", filepath.Dir(req.Path))
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		_ = cmd.Start()
		return map[string]any{"ok": true, "message": "Opened folder"}

	default:
		return map[string]any{"ok": false, "message": "unknown action: " + req.Action}
	}
}

func (d *Daemon) handleConn(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(65 * time.Second))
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
					for _, p := range pending {
						if isGameRunning() {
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
