package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	"unicode/utf8"
	"unsafe"
)

const (
	embedDim          = 1024
	indexMagic        = "ANESP01\x00"
	maxFileBytes      = 25 * 1024 * 1024
	maxIndexItems     = 500_000
	maxIndexMetaBytes = 4 * 1024 * 1024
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

	// Pre-computed in-memory search fields (never serialized; immutable once in d.items)
	titleLow    string
	subLow      string
	pathLow     string
	snipLow     string
	snipShort   string
	snipSearch  string
	isInstallRm bool
	lowerReady  bool
}

func (it *IndexItem) prepareSearchFields() {
	it.titleLow = strings.ToLower(it.Title)
	it.subLow = strings.ToLower(it.Subtitle)
	it.pathLow = strings.ToLower(it.Path)
	it.snipLow = strings.ToLower(it.Snippet)
	it.snipShort = trimSnippet(it.Snippet, 260)
	it.snipSearch = trimSnippet(it.Snippet, 320)
	it.isInstallRm = strings.HasPrefix(it.Path, "install.") || strings.HasPrefix(it.Path, "remove.")
	it.lowerReady = true
}

type unitCacheEntry struct {
	active    bool
	checkedAt time.Time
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
	queryClient  *http.Client
	healthClient *http.Client

	mu    sync.RWMutex
	items map[string]*IndexItem

	indexSaveMu sync.Mutex

	queryCacheMu  sync.Mutex
	queryCache    map[string][]float32
	queryCacheOrd []string

	frecMu      sync.RWMutex
	frecSaveMu  sync.Mutex
	frecSchedMu sync.Mutex
	frecDirty   bool
	frecSaving  bool
	frecency    map[string]FrecencyEntry

	gameMu        sync.Mutex
	gameRunning   bool
	gameCheckedAt time.Time

	envMu        sync.Mutex
	cachedEnv    []string
	envCheckedAt time.Time

	unitMu    sync.Mutex
	unitCache map[string]unitCacheEntry

	whisperMu        sync.Mutex
	whisperReady     bool
	whisperCheckedAt time.Time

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
	tr := &http.Transport{
		MaxIdleConns:        8,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     60 * time.Second,
	}
	return &Daemon{
		home:         home,
		clipstralURL: strings.TrimRight(clipstralURL, "/"),
		sockPath:     sockPath,
		indexPath:    filepath.Join(dataDir, "index.bin"),
		frecencyPath: filepath.Join(dataDir, "frecency.json"),
		thumbDir:     thumbDir,
		httpClient:   &http.Client{Timeout: 60 * time.Second, Transport: tr},
		queryClient:  &http.Client{Timeout: 2 * time.Second, Transport: tr},
		healthClient: &http.Client{Timeout: 2 * time.Second, Transport: tr},
		items:        make(map[string]*IndexItem),
		queryCache:   make(map[string][]float32),
		frecency:     make(map[string]FrecencyEntry),
		unitCache:    make(map[string]unitCacheEntry),
		pendingPaths: make(map[string]bool),
		reindexCh:    make(chan struct{}, 2),
		fileEventCh:  make(chan string, 512),
	}
}

func isGameProcess(comm, cmdline string) bool {
	comm = strings.ToLower(strings.TrimSpace(comm))
	switch comm {
	case "fexinterpreter", "wine64-preload", "wine-preloader", "wineserver",
		"sober", "cordial", "cordial-run", "cordial-shell", "gamescope",
		"cs2", "scpsl.exe", "reaper", "lutris-wrapper":
		return true
	}
	if strings.HasSuffix(comm, ".exe") {
		return true
	}
	if cmdline != "" {
		cmdL := strings.ToLower(cmdline)
		if comm == "main" && (strings.Contains(cmdL, "cordial-run") || strings.Contains(cmdL, "io.github.luohoa97.cordial") || strings.Contains(cmdL, "libroblox")) {
			return true
		}
		if len(comm) == 15 {
			arg0 := strings.SplitN(cmdL, "\x00", 2)[0]
			if idx := strings.LastIndexAny(arg0, `/\`); idx >= 0 {
				arg0 = arg0[idx+1:]
			}
			if strings.HasSuffix(arg0, ".exe") {
				return true
			}
		}
		if comm == "java" && (strings.Contains(cmdL, "minecraft") || strings.Contains(cmdL, "lwjgl") || strings.Contains(cmdL, "prismlauncher")) {
			return true
		}
	}
	return false
}

// isGameRunning scans /proc/*/comm (and cmdline for Proton/FEX/Sober/Cordial/Steam games)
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
		var cmdline string
		if comm == "main" || comm == "java" || len(comm) == 15 {
			if cmdB, err := os.ReadFile(filepath.Join("/proc", name, "cmdline")); err == nil && len(cmdB) > 0 {
				cmdline = string(cmdB)
			}
		}
		if isGameProcess(comm, cmdline) {
			return true
		}
	}
	return false
}

// refreshGameRunning scans /proc now and updates the cached status.
func (d *Daemon) refreshGameRunning() bool {
	running := isGameRunning()
	d.gameMu.Lock()
	d.gameRunning = running
	d.gameCheckedAt = time.Now()
	d.gameMu.Unlock()
	return running
}

// isGameRunningCached returns the cached /proc game check (2s TTL, refreshed by the 5s ticker).
func (d *Daemon) isGameRunningCached() bool {
	d.gameMu.Lock()
	if !d.gameCheckedAt.IsZero() && time.Since(d.gameCheckedAt) < 2*time.Second {
		v := d.gameRunning
		d.gameMu.Unlock()
		return v
	}
	d.gameMu.Unlock()
	return d.refreshGameRunning()
}

func (d *Daemon) invalidateUnitCache(unit string) {
	d.unitMu.Lock()
	delete(d.unitCache, unit)
	d.unitMu.Unlock()
}

func (d *Daemon) unitActiveCached(unit string, ttl time.Duration) bool {
	if d.disableSystemctl {
		return false
	}
	if ttl > 0 {
		d.unitMu.Lock()
		if e, ok := d.unitCache[unit]; ok && time.Since(e.checkedAt) < ttl {
			v := e.active
			d.unitMu.Unlock()
			return v
		}
		d.unitMu.Unlock()
	}
	active := unitActive(unit)
	d.unitMu.Lock()
	d.unitCache[unit] = unitCacheEntry{active: active, checkedAt: time.Now()}
	d.unitMu.Unlock()
	return active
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
		d.invalidateUnitCache("ane-clipstral.service")
		d.stateMu.Lock()
		d.clipstralReady = false
		d.lastUsed = time.Time{}
		d.stateMu.Unlock()
		return
	}
	log.Printf("ane-spotlightd: stopping ane-clipstral.service (%s)", reason)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = exec.CommandContext(ctx, "systemctl", "--user", "stop", "ane-clipstral.service").Run()
	cancel()
	d.invalidateUnitCache("ane-clipstral.service")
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
	if d.isGameRunningCached() {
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
		if d.refreshGameRunning() {
			return
		}
		if !unitActive("ane-clipstral.service") {
			log.Printf("ane-spotlightd: starting ane-clipstral.service on demand")
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			err := exec.CommandContext(ctx, "systemctl", "--user", "start", "ane-clipstral.service").Run()
			cancel()
			d.invalidateUnitCache("ane-clipstral.service")
			if err != nil {
				log.Printf("ane-spotlightd: start ane-clipstral failed: %v", err)
				return
			}
		}
		for i := 0; i < 20; i++ {
			if d.refreshGameRunning() {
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
		if d.isGameRunningCached() {
			return false
		}
		return d.checkClipstralHealth()
	}
	if d.refreshGameRunning() {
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
		if d.refreshGameRunning() {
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
	if n == 0 {
		return 0
	}
	_ = a[n-1]
	_ = b[n-1]
	var s0, s1, s2, s3 float64
	i := 0
	for ; i+3 < n; i += 4 {
		s0 += float64(a[i]) * float64(b[i])
		s1 += float64(a[i+1]) * float64(b[i+1])
		s2 += float64(a[i+2]) * float64(b[i+2])
		s3 += float64(a[i+3]) * float64(b[i+3])
	}
	s := (s0 + s1) + (s2 + s3)
	for ; i < n; i++ {
		s += float64(a[i]) * float64(b[i])
	}
	return s
}

func (d *Daemon) saveIndex() error {
	d.indexSaveMu.Lock()
	defer d.indexSaveMu.Unlock()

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
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()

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
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, d.indexPath); err != nil {
		return err
	}
	cleanup = false
	return nil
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
	if count > maxIndexItems {
		log.Printf("ane-spotlightd: ignoring corrupt index %s (count=%d > max)", d.indexPath, count)
		return
	}
	initCap := int(count)
	if initCap > 65536 {
		initCap = 65536
	}
	loaded := make(map[string]*IndexItem, initCap)
	var f16buf [embedDim * 2]byte
	for i := uint32(0); i < count; i++ {
		var mlen uint32
		if err := binary.Read(br, binary.LittleEndian, &mlen); err != nil {
			break
		}
		if mlen == 0 || mlen > maxIndexMetaBytes {
			log.Printf("ane-spotlightd: stopping index load on invalid record size %d", mlen)
			break
		}
		meta := make([]byte, mlen)
		if _, err := io.ReadFull(br, meta); err != nil {
			break
		}
		var it IndexItem
		metaErr := json.Unmarshal(meta, &it)
		has, err := br.ReadByte()
		if err != nil {
			break
		}
		if has != 0 && has != 1 {
			log.Printf("ane-spotlightd: stopping index load on invalid vec flag %d", has)
			break
		}
		if has == 1 {
			if _, err := io.ReadFull(br, f16buf[:]); err != nil {
				break
			}
			if metaErr == nil {
				vec := make([]float32, embedDim)
				for j := 0; j < embedDim; j++ {
					vec[j] = f16ToF32(binary.LittleEndian.Uint16(f16buf[j*2:]))
				}
				it.Vec = normalizeVec(vec)
				it.HasVec = true
			}
		}
		if metaErr != nil || it.ID == "" {
			continue
		}
		it.prepareSearchFields()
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
	resp, err := d.healthClient.Get(d.clipstralURL + "/health")
	if err != nil {
		d.stateMu.Lock()
		d.clipstralReady = false
		d.stateMu.Unlock()
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	ok := resp.StatusCode == 200
	d.stateMu.Lock()
	d.clipstralReady = ok
	d.stateMu.Unlock()
	return ok
}

func (d *Daemon) callClipstralWithClient(client *http.Client, payload map[string]any) ([][]float32, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest("POST", d.clipstralURL+"/v1/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		if !errors.Is(err, context.DeadlineExceeded) {
			d.stateMu.Lock()
			d.clipstralReady = false
			d.stateMu.Unlock()
		}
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

func (d *Daemon) callClipstral(payload map[string]any) ([][]float32, error) {
	return d.callClipstralWithClient(d.httpClient, payload)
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

// shouldColdStartSemantic decides whether a query warrants cold-loading the
// multimodal Clipstral server (lily) when it is currently parked/stopped.
// App launches, Omarchy commands, calc/web queries, and short prefixes stay
// 100% lexical (<1 ms, 0 GPU/ANE allocation) instead of waking a 5 GB model.
func shouldColdStartSemantic(q, cat string, terms []string, top []scoredCand) bool {
	if utf8.RuneCountInString(q) < 3 {
		return false
	}
	switch cat {
	case "apps", "commands", "calc", "web":
		return false
	case "images", "videos", "docs", "files":
		return true
	}

	var bestLex, bestAppCmdLex float64
	for _, sc := range top {
		if sc.lex > bestLex {
			bestLex = sc.lex
		}
		if (sc.it.Category == "apps" || sc.it.Category == "commands") && sc.lex > bestAppCmdLex {
			bestAppCmdLex = sc.lex
		}
	}

	// Strong app or command prefix/exact match (e.g. "cordial", "roblox", "theme"): never cold-start lily.
	if bestAppCmdLex >= 0.85 {
		return false
	}
	// Multi-word descriptive query without a strong app/command hit (e.g. "cat on couch"): semantic search.
	if len(terms) >= 2 {
		return true
	}
	// Single word >= 3 runes only wakes Clipstral when lexical search has no strong title/prefix match.
	return bestLex < 0.80
}

func (d *Daemon) embedQuery(q string, allowColdStart bool) ([]float32, bool) {
	key := strings.TrimSpace(strings.ToLower(q))
	if key == "" || utf8.RuneCountInString(key) < 2 {
		return nil, false
	}
	d.queryCacheMu.Lock()
	if v, ok := d.queryCache[key]; ok {
		d.queryCacheMu.Unlock()
		return v, true
	}
	d.queryCacheMu.Unlock()

	if d.isGameRunningCached() {
		return nil, false
	}
	d.stateMu.RLock()
	ready := d.clipstralReady
	d.stateMu.RUnlock()
	if !ready {
		if allowColdStart {
			// Kick off on-demand warmup in background for genuine semantic queries.
			d.ensureClipstralAsync()
		}
		return nil, false
	}
	d.touchClipstral()

	vecs, err := d.callClipstralWithClient(d.queryClient, map[string]any{
		"model": "mistral-multimodal-embed-1b",
		"input": []string{q},
	})
	if err != nil || len(vecs) == 0 || len(vecs[0]) != embedDim {
		return nil, false
	}
	d.queryCacheMu.Lock()
	if _, exists := d.queryCache[key]; !exists {
		if len(d.queryCacheOrd) >= 256 {
			evict := d.queryCacheOrd[0]
			d.queryCacheOrd = d.queryCacheOrd[1:]
			delete(d.queryCache, evict)
		}
		d.queryCacheOrd = append(d.queryCacheOrd, key)
	}
	d.queryCache[key] = vecs[0]
	d.queryCacheMu.Unlock()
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
	ctx1, cancel1 := context.WithTimeout(context.Background(), 30*time.Second)
	cmd := exec.CommandContext(ctx1, "ffmpeg", "-v", "error", "-y", "-i", path,
		"-vf", "fps=1/2,scale='min(448,iw)':-2", "-vframes", "8", "-q:v", "4",
		filepath.Join(tmpDir, "f_%02d.jpg"))
	_ = cmd.Run()
	cancel1()

	entries, _ := filepath.Glob(filepath.Join(tmpDir, "f_*.jpg"))
	sort.Strings(entries)
	if len(entries) == 0 {
		// Fallback: single frame from start
		ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Second)
		_ = exec.CommandContext(ctx2, "ffmpeg", "-v", "error", "-y", "-i", path,
			"-vframes", "1", "-vf", "scale='min(448,iw)':-2", "-q:v", "4",
			filepath.Join(tmpDir, "f_01.jpg")).Run()
		cancel2()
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
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-y", "-i", path,
			"-vf", "scale='min(448,iw)':-2", "-q:v", "3", thumbPath).Run()
		cancel()
		if err != nil {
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
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err2 := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-y", "-i", path,
			"-vf", "scale='min(448,iw)':-2", "-q:v", "3", thumbPath).Run()
		cancel()
		if err2 != nil {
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

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

func isIgnoredTempName(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") || strings.HasSuffix(name, "~") {
		return true
	}
	if strings.HasPrefix(name, "#") && strings.HasSuffix(name, "#") {
		return true
	}
	lower := strings.ToLower(name)
	for _, suf := range []string{".tmp", ".temp", ".swp", ".swo", ".swx", ".part", ".crdownload", ".download"} {
		if strings.HasSuffix(lower, suf) {
			return true
		}
	}
	return false
}

func (d *Daemon) watchedRoots() []string {
	candidates := []string{
		"Pictures", "Wallpapers", "Videos", "Documents",
		// No "aurora-notes": the agent rewrites NOTES.md there every few minutes, and each rewrite
		// used to cold-start Clipstral (see indexAll).
		"Downloads", "Desktop", "Projects", "Work", "Music",
	}
	seenReal := make(map[string]bool, len(candidates))
	var out []string
	for _, c := range candidates {
		p := filepath.Join(d.home, c)
		fi, err := os.Stat(p)
		if err != nil || !fi.IsDir() {
			continue
		}
		realP, err := filepath.EvalSymlinks(p)
		if err != nil {
			realP = filepath.Clean(p)
		}
		if seenReal[realP] {
			continue
		}
		seenReal[realP] = true
		out = append(out, p)
	}
	return out
}

func (d *Daemon) appDirs() []string {
	var dirs []string
	seen := make(map[string]bool)
	add := func(p string) {
		p = filepath.Clean(p)
		if p == "" || p == "." || seen[p] {
			return
		}
		seen[p] = true
		dirs = append(dirs, p)
	}
	// 1. User applications & user-installed Flatpaks take highest priority.
	add(filepath.Join(d.home, ".local/share/applications"))
	if xdh := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdh != "" && filepath.IsAbs(xdh) {
		add(filepath.Join(xdh, "applications"))
	}
	add(filepath.Join(d.home, ".local/share/flatpak/exports/share/applications"))
	// 2. All XDG_DATA_DIRS (covers system/user Flatpak exports, Aurora overrides, etc.).
	if xdd := strings.TrimSpace(os.Getenv("XDG_DATA_DIRS")); xdd != "" {
		for _, entry := range filepath.SplitList(xdd) {
			entry = strings.TrimSpace(entry)
			if entry == "" || !filepath.IsAbs(entry) {
				continue
			}
			add(filepath.Join(entry, "applications"))
		}
	}
	// 3. Standard system fallbacks even if XDG_DATA_DIRS is unset or stripped.
	add("/var/lib/flatpak/exports/share/applications")
	add("/usr/local/share/applications")
	add("/usr/share/applications")
	return dirs
}

func (d *Daemon) isAppDirPath(path string) bool {
	dir := filepath.Clean(filepath.Dir(path))
	for _, ad := range d.appDirs() {
		if dir == filepath.Clean(ad) {
			return true
		}
	}
	return false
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
	it := &IndexItem{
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
	it.prepareSearchFields()
	return it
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
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		out, err := exec.CommandContext(ctx, "pdftotext", "-l", "6", path, "-").Output()
		cancel()
		if err != nil {
			return ""
		}
		return truncateUTF8(strings.TrimSpace(string(out)), 2000)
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
	return truncateUTF8(strings.TrimSpace(string(raw)), 1500)
}

func (d *Daemon) inspectFile(path string) *IndexItem {
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() || fi.Size() == 0 {
		return nil
	}
	name := filepath.Base(path)
	if isIgnoredTempName(name) {
		return nil
	}
	ext := strings.ToLower(filepath.Ext(name))
	if ext == ".desktop" {
		// Only parse .desktop launchers inside standard application directories or ~/Desktop
		// so source-repo or downloaded .desktop files never hijack/duplicate app:* IDs.
		dirClean := filepath.Clean(filepath.Dir(path))
		desktopDir := filepath.Clean(filepath.Join(d.home, "Desktop"))
		if d.isAppDirPath(path) || dirClean == desktopDir {
			return parseDesktopFile(path)
		}
	}
	dir := d.shortPath(filepath.Dir(path))
	var it *IndexItem
	if mime, ok := imageExts[ext]; ok && fi.Size() <= maxFileBytes {
		it = &IndexItem{
			ID:       path,
			Title:    name,
			Subtitle: fmt.Sprintf("%s · %s", dir, humanSize(fi.Size())),
			Path:     path,
			Category: "images",
			Mime:     mime,
			Size:     fi.Size(),
			Mtime:    fi.ModTime().Unix(),
		}
	} else if mime, ok := videoExts[ext]; ok {
		it = &IndexItem{
			ID:       path,
			Title:    name,
			Subtitle: fmt.Sprintf("%s · %s", dir, humanSize(fi.Size())),
			Path:     path,
			Category: "videos",
			Mime:     mime,
			Size:     fi.Size(),
			Mtime:    fi.ModTime().Unix(),
		}
	} else if mime, ok := docExts[ext]; ok && fi.Size() <= 20*1024*1024 {
		snip := extractDocText(path, ext)
		it = &IndexItem{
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
	} else {
		it = &IndexItem{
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
	it.prepareSearchFields()
	return it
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

		it := &IndexItem{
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
		}
		it.prepareSearchFields()
		out = append(out, it)
	}
	return out
}

func (d *Daemon) omarchyMenuPaths() (string, string) {
	return "/usr/share/omarchy/default/omarchy/omarchy-menu.jsonc",
		filepath.Join(d.home, ".config/omarchy/extensions/omarchy-menu.jsonc")
}

// itemMatchesCached reports whether a freshly scanned item can reuse a cached embedding.
func itemMatchesCached(prev, cur *IndexItem) bool {
	return prev != nil &&
		prev.HasVec &&
		len(prev.Vec) == embedDim &&
		prev.Mtime == cur.Mtime &&
		prev.Size == cur.Size &&
		prev.Title == cur.Title &&
		prev.Exec == cur.Exec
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

	// 1. Desktop applications (user ~/.local overrides /usr/local overrides /usr/share)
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
			if seen[id] {
				continue
			}
			if it := parseDesktopFile(filepath.Join(dir, e.Name())); it != nil {
				seen[it.ID] = true
				discovered = append(discovered, it)
			}
		}
	}

	// 1b. Omarchy Super+Space menu commands (default + user extensions)
	defaultMenu, extMenu := d.omarchyMenuPaths()
	for _, it := range loadOmarchyCommands(defaultMenu, extMenu) {
		if seen[it.ID] {
			continue
		}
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
				if seen[it.ID] {
					return nil
				}
				seen[it.ID] = true
				discovered = append(discovered, it)
			}
			return nil
		})
	}

	// Snapshot previous items outside the write lock so thumb os.Stat never blocks searches.
	d.mu.RLock()
	prevItems := make(map[string]*IndexItem, len(d.items))
	for id, it := range d.items {
		prevItems[id] = it
	}
	d.mu.RUnlock()

	removed := 0
	for id := range prevItems {
		if !seen[id] {
			removed++
		}
	}

	newItems := make(map[string]*IndexItem, len(discovered))
	var toEmbed []*IndexItem
	for _, it := range discovered {
		if !it.lowerReady {
			it.prepareSearchFields()
		}
		if prev := prevItems[it.ID]; itemMatchesCached(prev, it) {
			// Keep existing embedding & thumb
			if prev.Thumb != "" {
				if _, err := os.Stat(prev.Thumb); err == nil {
					it.Thumb = prev.Thumb
				}
			}
			it.HasVec = true
			it.Vec = prev.Vec
			newItems[it.ID] = it
		} else {
			newItems[it.ID] = it
			toEmbed = append(toEmbed, it)
		}
	}

	// Publish metadata immediately so lexical/fuzzy search works even before vectors finish.
	d.mu.Lock()
	d.items = newItems
	d.mu.Unlock()

	if len(toEmbed) == 0 {
		if removed > 0 {
			if err := d.saveIndex(); err != nil {
				log.Printf("ane-spotlightd: saveIndex error after pruning %d removed items: %v", removed, err)
			}
		}
		log.Printf("ane-spotlightd: index up to date (%d items)", len(discovered))
		return
	}

	if d.isGameRunningCached() {
		log.Printf("ane-spotlightd: game active; deferring %d Clipstral embeddings until idle", len(toEmbed))
		return
	}

	// Background indexing never cold-starts Clipstral. Loading it (126 ANE programs and 1.75 GB of GPU
	// memory) froze the whole Max twice right after a file change: 4 Dec during a game, 11 Dec on the
	// desktop. New items stay searchable lexically and get their vectors the next time Clipstral is
	// already warm because the user asked a semantic query.
	if !d.checkClipstralHealth() {
		log.Printf("ane-spotlightd: Clipstral not warm; deferring %d embeddings (items searchable lexically)", len(toEmbed))
		return
	}
	d.touchClipstral()

	d.stateMu.Lock()
	d.indexTotal = len(toEmbed)
	d.indexDone = 0
	d.stateMu.Unlock()

	sampleCount := len(toEmbed)
	if sampleCount > 5 {
		sampleCount = 5
	}
	samples := make([]string, sampleCount)
	for i := 0; i < sampleCount; i++ {
		samples[i] = toEmbed[i].Category + ":" + toEmbed[i].Title
	}
	log.Printf("ane-spotlightd: embedding %d new/changed items (%s) with Clipstral (ANE+Vulkan)...", len(toEmbed), strings.Join(samples, ", "))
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

	publishVec := func(it *IndexItem, vec []float32, thumb string) {
		updated := *it
		updated.Vec = vec
		updated.HasVec = true
		if thumb != "" {
			updated.Thumb = thumb
		}
		d.mu.Lock()
		d.items[updated.ID] = &updated
		d.mu.Unlock()
	}

	// Batch-embed apps/docs/files in chunks of 16
	const batchSz = 16
	for i := 0; i < len(textBatch); i += batchSz {
		if d.isGameRunningCached() {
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
					updated := *it
					updated.Vec = vecs[j]
					updated.HasVec = true
					d.items[updated.ID] = &updated
				}
			}
			d.mu.Unlock()
		} else if err != nil {
			log.Printf("ane-spotlightd: text batch embed error: %v", err)
			// If Clipstral is still healthy, isolate any bad item by retrying individually.
			if len(chunk) > 1 && d.checkClipstralHealth() {
				for j, it := range chunk {
					if d.isGameRunningCached() {
						d.stopClipstral("game started mid-index")
						_ = d.saveIndex()
						return
					}
					if one, err2 := d.embedTexts([]string{inputs[j]}); err2 == nil && len(one) == 1 && len(one[0]) == embedDim {
						publishVec(it, one[0], "")
					}
				}
			}
		}
		d.stateMu.Lock()
		d.indexDone += len(chunk)
		d.stateMu.Unlock()
	}

	// Embed images & videos individually (with thumbnail caching)
	for idx, it := range mediaItems {
		if d.isGameRunningCached() {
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
			publishVec(it, vec, thumb)
		} else if err != nil {
			// Fallback: embed filename + folder so it's still semantically searchable
			if vecs, err2 := d.embedTexts([]string{buildTextEmbedInput(it)}); err2 == nil && len(vecs) == 1 && len(vecs[0]) == embedDim {
				publishVec(it, vecs[0], thumb)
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
		b.WriteString(truncateUTF8(it.Snippet, 900))
	}
	return b.String()
}

func (d *Daemon) indexSinglePathNoSave(path string) bool {
	base := filepath.Base(path)
	if base == "omarchy-menu.jsonc" {
		select {
		case d.reindexCh <- struct{}{}:
		default:
		}
		return false
	}
	if isIgnoredTempName(base) {
		return false
	}
	fi, err := os.Stat(path)
	if err != nil {
		// Deleted: remove only entries actually backed by this path.
		removed := false
		d.mu.Lock()
		if _, ok := d.items[path]; ok {
			delete(d.items, path)
			removed = true
		}
		appID := "app:" + base
		if prev, ok := d.items[appID]; ok && prev.Path == path {
			delete(d.items, appID)
			removed = true
		}
		d.mu.Unlock()
		return removed
	}
	if fi.IsDir() {
		return false
	}
	it := d.inspectFile(path)
	if it == nil {
		return false
	}
	d.mu.Lock()
	prev := d.items[it.ID]
	// Never let a ~/Desktop shortcut clobber an installed app from appDirs().
	if prev != nil && it.Category == "apps" && prev.Path != it.Path && d.isAppDirPath(prev.Path) && !d.isAppDirPath(it.Path) {
		d.mu.Unlock()
		return false
	}
	// If metadata matches an already-embedded entry, skip re-embedding and don't wake Clipstral.
	if itemMatchesCached(prev, it) {
		d.mu.Unlock()
		return false
	}
	d.items[it.ID] = it
	d.mu.Unlock()

	if d.isGameRunningCached() {
		d.pendingMu.Lock()
		d.pendingPaths[path] = true
		d.pendingMu.Unlock()
		return true
	}
	// Never cold-start Clipstral for a file change (see indexAll): leave it for the next warm pass.
	if !d.checkClipstralHealth() {
		d.pendingMu.Lock()
		d.pendingPaths[path] = true
		d.pendingMu.Unlock()
		return true
	}
	d.touchClipstral()
	switch it.Category {
	case "images":
		if vec, thumb, err := d.embedImageFile(it.Path); err == nil && len(vec) == embedDim {
			updated := *it
			updated.Vec = vec
			updated.Thumb = thumb
			updated.HasVec = true
			d.mu.Lock()
			d.items[updated.ID] = &updated
			d.mu.Unlock()
		}
	case "videos":
		if vec, thumb, err := d.embedVideoFile(it.Path); err == nil && len(vec) == embedDim {
			updated := *it
			updated.Vec = vec
			updated.Thumb = thumb
			updated.HasVec = true
			d.mu.Lock()
			d.items[updated.ID] = &updated
			d.mu.Unlock()
		}
	default:
		if vecs, err := d.embedTexts([]string{buildTextEmbedInput(it)}); err == nil && len(vecs) == 1 && len(vecs[0]) == embedDim {
			updated := *it
			updated.Vec = vecs[0]
			updated.HasVec = true
			d.mu.Lock()
			d.items[updated.ID] = &updated
			d.mu.Unlock()
		}
	}
	return true
}

func (d *Daemon) indexSinglePath(path string) {
	if d.indexSinglePathNoSave(path) {
		_ = d.saveIndex()
	}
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
	addWatchTree := func(root string, queueFiles bool) {
		_ = filepath.WalkDir(root, func(p string, de os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if de.IsDir() {
				if p != root && (strings.HasPrefix(de.Name(), ".") || skipDirs[de.Name()]) {
					return filepath.SkipDir
				}
				addWatch(p)
				return nil
			}
			if queueFiles && !isIgnoredTempName(de.Name()) {
				select {
				case d.fileEventCh <- p:
				default:
				}
			}
			return nil
		})
	}
	watchDirs := append([]string(nil), d.watchedRoots()...)
	for _, ad := range d.appDirs() {
		if fi, err := os.Stat(ad); err == nil && fi.IsDir() {
			watchDirs = append(watchDirs, ad)
		}
	}
	extDir := filepath.Join(d.home, ".config/omarchy/extensions")
	if fi, err := os.Stat(extDir); err == nil && fi.IsDir() {
		watchDirs = append(watchDirs, extDir)
	}
	for _, root := range watchDirs {
		addWatchTree(root, false)
	}
	log.Printf("ane-spotlightd: watching %d directories via inotify", len(wdToDir))

	buf := make([]byte, 32*1024)
	for {
		n, err := syscall.Read(fd, buf)
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if errors.Is(err, syscall.EBADF) {
				return
			}
			time.Sleep(500 * time.Millisecond)
			continue
		}
		var off int
		for off+syscall.SizeofInotifyEvent <= n {
			ev := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[off]))
			nameLen := int(ev.Len)
			if nameLen < 0 || off+syscall.SizeofInotifyEvent+nameLen > n {
				break
			}
			var name string
			if nameLen > 0 {
				raw := buf[off+syscall.SizeofInotifyEvent : off+syscall.SizeofInotifyEvent+nameLen]
				name = strings.TrimRight(string(raw), "\x00")
			}
			off += syscall.SizeofInotifyEvent + nameLen

			if (ev.Mask & syscall.IN_Q_OVERFLOW) != 0 {
				log.Printf("ane-spotlightd: inotify queue overflow; scheduling reindex")
				select {
				case d.reindexCh <- struct{}{}:
				default:
				}
				continue
			}
			if (ev.Mask & syscall.IN_IGNORED) != 0 {
				delete(wdToDir, ev.Wd)
				continue
			}
			dir, ok := wdToDir[ev.Wd]
			if !ok || name == "" || isIgnoredTempName(name) {
				continue
			}
			full := filepath.Join(dir, name)
			if (ev.Mask&syscall.IN_ISDIR) != 0 && (ev.Mask&(syscall.IN_CREATE|syscall.IN_MOVED_TO)) != 0 {
				if !skipDirs[name] {
					addWatchTree(full, true)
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
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, d.frecencyPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// saveFrecencyAsync coalesces bursts of launch updates into a single background writer.
func (d *Daemon) saveFrecencyAsync() {
	d.frecSchedMu.Lock()
	d.frecDirty = true
	if d.frecSaving {
		d.frecSchedMu.Unlock()
		return
	}
	d.frecSaving = true
	d.frecSchedMu.Unlock()

	go func() {
		for {
			d.frecSchedMu.Lock()
			d.frecDirty = false
			d.frecSchedMu.Unlock()

			if err := d.saveFrecency(); err != nil {
				log.Printf("ane-spotlightd: saveFrecency error: %v", err)
			}

			d.frecSchedMu.Lock()
			if !d.frecDirty {
				d.frecSaving = false
				d.frecSchedMu.Unlock()
				return
			}
			d.frecSchedMu.Unlock()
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
			// Support postfix percent (e.g. "50%", "50% + 25%") when not followed by a value operand.
			nextKind := p.peek().kind
			if nextKind != tokNum && nextKind != tokIdent && nextKind != tokLParen {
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
	// Fast reject plain word queries with no digits or math operators.
	hasMathHint := false
	for i := 0; i < len(expr); i++ {
		c := expr[i]
		if (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '*' || c == '/' || c == '%' || c == '^' || c == '(' {
			hasMathHint = true
			break
		}
	}
	if !hasMathHint {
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
	if strings.IndexByte(expr, ' ') > 0 {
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
	}

	// 2. Percentage expression: "<lhs>% of <rhs>"
	if strings.IndexByte(expr, '%') >= 0 {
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

type webEngineSpec struct {
	id     string
	name   string
	urlFmt string
}

var webEngines = map[string]webEngineSpec{
	"g":    {id: "web:google", name: "Google", urlFmt: "https://www.google.com/search?q=%s"},
	"yt":   {id: "web:youtube", name: "YouTube", urlFmt: "https://www.youtube.com/results?search_query=%s"},
	"gh":   {id: "web:github", name: "GitHub", urlFmt: "https://github.com/search?q=%s"},
	"wiki": {id: "web:wikipedia", name: "Wikipedia", urlFmt: "https://en.wikipedia.org/w/index.php?search=%s"},
}

func evalWebQuery(query string) *SearchResult {
	q := strings.TrimSpace(query)
	if q == "" || !strings.ContainsAny(q, " .:/") {
		return nil
	}

	// 1. Search engine prefixes: g <q>, yt <q>, gh <q>, wiki <q>
	if sp := strings.IndexByte(q, ' '); sp > 0 {
		prefix := strings.ToLower(q[:sp])
		term := strings.TrimSpace(q[sp+1:])
		if term != "" {
			if eng, ok := webEngines[prefix]; ok {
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

type scoredCand struct {
	it          *IndexItem
	score       float64
	semNorm     float64
	lex         float64
	fBoost      float64
	emptyReason string
}

func candBetter(a, b scoredCand) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	if a.it.Mtime != b.it.Mtime {
		return a.it.Mtime > b.it.Mtime
	}
	return a.it.Title < b.it.Title
}

// siftDownWorst maintains a min-heap where h[0] is the worst candidate in the top-K set.
func siftDownWorst(h []scoredCand, i int) {
	n := len(h)
	for {
		l := 2*i + 1
		if l >= n {
			return
		}
		worst := l
		if r := l + 1; r < n && candBetter(h[worst], h[r]) {
			worst = r
		}
		if !candBetter(h[i], h[worst]) {
			return
		}
		h[i], h[worst] = h[worst], h[i]
		i = worst
	}
}

func pushTopCand(top []scoredCand, need int, c scoredCand) []scoredCand {
	if len(top) < need {
		top = append(top, c)
		if len(top) == need {
			for i := need/2 - 1; i >= 0; i-- {
				siftDownWorst(top, i)
			}
		}
		return top
	}
	if candBetter(c, top[0]) {
		top[0] = c
		siftDownWorst(top, 0)
	}
	return top
}

// --- Hybrid Search (Clipstral semantic + lexical boost) ---
func lexicalScore(qLower string, terms []string, it *IndexItem) float64 {
	var titleL, pathL, subL, snipL string
	var isInstallRm bool
	if it.lowerReady {
		titleL = it.titleLow
		pathL = it.pathLow
		subL = it.subLow
		snipL = it.snipLow
		isInstallRm = it.isInstallRm
	} else {
		titleL = strings.ToLower(it.Title)
		pathL = strings.ToLower(it.Path)
		subL = strings.ToLower(it.Subtitle)
		snipL = strings.ToLower(it.Snippet)
		isInstallRm = strings.HasPrefix(it.Path, "install.") || strings.HasPrefix(it.Path, "remove.")
	}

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
		if isInstallRm {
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
	var terms []string
	if strings.ContainsAny(qLower, " \t") {
		terms = strings.Fields(qLower)
	}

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
		} else if utf8.RuneCountInString(q) < 2 || cat == "apps" || cat == "commands" {
			// Short prefixes and app/command tabs: serve instant lexical results without waking Clipstral.
			mode = "fuzzy"
		} else if v, ok := d.embedQuery(q, false); ok {
			// Clipstral is already warm (or query vector was cached): use semantic + fuzzy scoring.
			qVec = v
			mode = "clipstral+fuzzy"
		} else {
			mode = "fuzzy"
		}
	}

	need := limit - len(instantResults)
	var top []scoredCand
	if need > 0 {
		now := time.Now().Unix()
		top = make([]scoredCand, 0, need)
		d.mu.RLock()
		d.frecMu.RLock()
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
				top = pushTopCand(top, need, scoredCand{it: it, score: sc, emptyReason: reason})
				continue
			}

			lex := lexicalScore(qLower, terms, it)
			var semNorm float64
			if qVec != nil && it.HasVec {
				sem := dotProduct(qVec, it.Vec)
				// Clipstral cross-modal (text->image/video) cosine ranges ~0.16..0.48 for strong matches;
				// text->text cosine baseline is ~0.48..0.85. Calibrate both onto a clean 0..1 scale.
				if it.Category == "images" || it.Category == "videos" {
					semNorm = (sem - 0.14) * 2.8
				} else {
					semNorm = (sem - 0.52) * 2.6
				}
				if semNorm < 0 {
					semNorm = 0
				}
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
			top = pushTopCand(top, need, scoredCand{
				it:      it,
				score:   total,
				semNorm: semNorm,
				lex:     lex,
				fBoost:  fBoost,
			})
		}
		d.frecMu.RUnlock()
		d.mu.RUnlock()
	}

	sort.Slice(top, func(i, j int) bool {
		return candBetter(top[i], top[j])
	})

	// Only cold-start Clipstral (lily) after lexical scoring confirms this is a genuine
	// semantic/multimodal query rather than an app launch, command, or short prefix.
	if q != "" && len(instantResults) == 0 && qVec == nil && shouldColdStartSemantic(q, cat, terms, top) {
		d.ensureClipstralAsync()
	}

	cands := make([]SearchResult, 0, len(instantResults)+len(top))
	cands = append(cands, instantResults...)
	for _, sc := range top {
		it := sc.it
		var reason, snip string
		if q == "" {
			reason = sc.emptyReason
			if it.lowerReady {
				snip = it.snipShort
			} else {
				snip = trimSnippet(it.Snippet, 260)
			}
		} else {
			reason = "Filename"
			if it.Category == "commands" {
				reason = "Command"
			} else if it.Category == "apps" {
				reason = "Application"
			}
			if qVec != nil && it.HasVec && sc.semNorm >= 0.14 {
				pct := int(math.Min(99, math.Max(1, math.Round(sc.semNorm*100))))
				if sc.lex > 0.4 {
					reason = fmt.Sprintf("Match · Clipstral %d%%", pct)
				} else {
					reason = fmt.Sprintf("Clipstral ANE %d%%", pct)
				}
			} else if sc.fBoost > 0 {
				reason = "Frequent"
			}
			if it.lowerReady {
				snip = it.snipSearch
			} else {
				snip = trimSnippet(it.Snippet, 320)
			}
		}
		cands = append(cands, SearchResult{
			ID: it.ID, Title: it.Title, Subtitle: it.Subtitle, Path: it.Path,
			Category: it.Category, Mime: it.Mime, Score: sc.score, MatchReason: reason,
			Snippet: snip, Thumb: it.Thumb, Icon: it.Icon,
			Exec: it.Exec, SizeBytes: it.Size, Mtime: it.Mtime,
		})
	}

	if len(instantResults) > 1 {
		sort.Slice(cands, func(i, j int) bool {
			if cands[i].Score == cands[j].Score {
				if cands[i].Mtime == cands[j].Mtime {
					return cands[i].Title < cands[j].Title
				}
				return cands[i].Mtime > cands[j].Mtime
			}
			return cands[i].Score > cands[j].Score
		})
	}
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
	return truncateUTF8(s, maxLen) + "…"
}

func unitActive(unit string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "systemctl", "--user", "is-active", "--quiet", unit).Run() == nil
}

func (d *Daemon) whisperReadyCached() bool {
	d.whisperMu.Lock()
	if !d.whisperCheckedAt.IsZero() && time.Since(d.whisperCheckedAt) < 15*time.Second {
		v := d.whisperReady
		d.whisperMu.Unlock()
		return v
	}
	d.whisperMu.Unlock()

	_, err := exec.LookPath("ane-whisper")
	ready := err == nil
	d.whisperMu.Lock()
	d.whisperReady = ready
	d.whisperCheckedAt = time.Now()
	d.whisperMu.Unlock()
	return ready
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

	gameActive := d.isGameRunningCached()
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
				"active": d.unitActiveCached("ane-voice-isolate.service", 5*time.Second),
				"device": "ANE Voice Isolated Mic",
			},
			"camera_denoise": map[string]any{
				"active": d.unitActiveCached("aurora-camera-denoise.service", 5*time.Second),
				"models": "VGA / 720p / 1080p H16 ANE",
			},
			"whisper": map[string]any{
				"ready":     d.whisperReadyCached(),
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

// sessionEnv returns the live graphical user session environment (cached for 15s)
// so apps, Omarchy actions, systemd-run, xdg-open, and wl-copy always see
// XDG_RUNTIME_DIR, DBUS_SESSION_BUS_ADDRESS, WAYLAND_DISPLAY, DISPLAY,
// HYPRLAND_INSTANCE_SIGNATURE, OMARCHY_PATH, and /usr/share/omarchy/bin even
// if ane-spotlightd booted before the compositor finished importing them.
func (d *Daemon) sessionEnv() []string {
	d.envMu.Lock()
	if len(d.cachedEnv) > 0 && time.Since(d.envCheckedAt) < 15*time.Second {
		cp := append([]string(nil), d.cachedEnv...)
		d.envMu.Unlock()
		return cp
	}
	d.envMu.Unlock()

	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	if !d.disableSystemctl {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		out, err := exec.CommandContext(ctx, "systemctl", "--user", "show-environment").Output()
		cancel()
		if err == nil {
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
	if envMap["DBUS_SESSION_BUS_ADDRESS"] == "" {
		envMap["DBUS_SESSION_BUS_ADDRESS"] = "unix:path=" + filepath.Join(rt, "bus")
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
	d.envMu.Lock()
	d.cachedEnv = out
	d.envCheckedAt = time.Now()
	d.envMu.Unlock()
	return append([]string(nil), out...)
}

func isValidAbsFilePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "-") || !filepath.IsAbs(p) {
		return false
	}
	return !strings.ContainsAny(p, "\x00\r\n")
}

// spotlightServiceArgs builds the systemd-run arguments that start an app as a transient user
// service in app.slice at nice 0, carrying the session environment (the manager's own environment
// can lag behind the graphical session's). Per-unit variables systemd sets itself are not copied.
func spotlightServiceArgs(name string, args, env []string, stamp int64) []string {
	base := filepath.Base(name)
	unitName := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '_'
	}, base)
	if len(unitName) > 40 {
		unitName = unitName[:40]
	}
	out := []string{"--user", "--quiet", "--collect", "--no-block", "--slice=app.slice",
		fmt.Sprintf("--unit=app-spotlight-%s-%d", unitName, stamp),
		"--property=ExitType=cgroup", "--property=Nice=0", "--property=KillMode=process"}
	skip := map[string]bool{"INVOCATION_ID": true, "JOURNAL_STREAM": true, "NOTIFY_SOCKET": true,
		"SYSTEMD_EXEC_PID": true, "MANAGERPID": true, "LISTEN_PID": true, "LISTEN_FDS": true,
		"LISTEN_FDNAMES": true, "WATCHDOG_PID": true, "WATCHDOG_USEC": true, "MEMORY_PRESSURE_WATCH": true,
		"MEMORY_PRESSURE_WRITE": true, "_": true}
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" || skip[k] || strings.ContainsAny(kv, "\n") {
			continue
		}
		out = append(out, "--setenv="+kv)
	}
	out = append(out, "--", name)
	return append(out, args...)
}

func (d *Daemon) startDetached(name string, args ...string) error {
	// Launch user apps and commands in their own transient app.slice scope so
	// restarting ane-spotlightd.service never kills apps launched from Spotlight.
	//
	// A transient *service*, not a scope: a scope runs the app as our own child, so it inherits this
	// daemon's nice value, and an unprivileged process cannot lower it again. With the unit's Nice=10
	// that left Roblox (Cordial) and every other Spotlight-launched app at nice 10 (11 Dec). A
	// service is forked by the systemd --user manager at nice 0 whatever this daemon runs at.
	// ExitType=cgroup keeps the unit alive while the app runs after its launcher exits (flatpak run,
	// gio launch).
	env := d.sessionEnv()
	launchName := name
	launchArgs := args
	if !d.disableSystemctl {
		if sr, err := exec.LookPath("systemd-run"); err == nil {
			launchName = sr
			launchArgs = spotlightServiceArgs(name, args, env, time.Now().UnixNano())
		}
	}
	cmd := exec.Command(launchName, launchArgs...)
	cmd.Env = env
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
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := exec.CommandContext(ctx, "systemctl", "--user", verb, "ane-voice-isolate.service").Run()
		cancel()
		d.invalidateUnitCache("ane-voice-isolate.service")
		if err != nil {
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
		if !isValidAbsFilePath(req.Path) {
			return map[string]any{"ok": false, "message": "invalid file path"}
		}
		ext := filepath.Ext(req.Path)
		outPath := strings.TrimSuffix(req.Path, ext) + "_2x_ane.png"
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		out, err := exec.CommandContext(ctx, "/usr/local/bin/ane-upscale", req.Path, outPath).CombinedOutput()
		cancel()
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
		if !isValidAbsFilePath(req.Path) {
			return map[string]any{"ok": false, "message": "invalid file path"}
		}
		ext := filepath.Ext(req.Path)
		outPath := strings.TrimSuffix(req.Path, ext) + "_blur_ane.png"
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		out, err := exec.CommandContext(ctx, "/usr/local/bin/ane-bg-blur", req.Path, outPath).CombinedOutput()
		cancel()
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
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var cmd *exec.Cmd
		if len(txt) < 32768 {
			cmd = exec.CommandContext(ctx, "wl-copy", "--", txt)
		} else {
			cmd = exec.CommandContext(ctx, "wl-copy")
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
			if !isValidAbsFilePath(req.Path) {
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
		if !isValidAbsFilePath(req.Path) {
			return map[string]any{"ok": false, "message": "invalid file path"}
		}
		if err := d.startDetached("xdg-open", filepath.Dir(req.Path)); err != nil {
			return map[string]any{"ok": false, "message": err.Error()}
		}
		return map[string]any{"ok": true, "message": "Opened folder"}

	default:
		return map[string]any{"ok": false, "message": "unknown action: " + req.Action}
	}
}

var connScannerBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 8*1024)
		return &b
	},
}

func (d *Daemon) handleConn(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(185 * time.Second))
	bufPtr := connScannerBufPool.Get().(*[]byte)
	defer connScannerBufPool.Put(bufPtr)
	scanner := bufio.NewScanner(c)
	scanner.Buffer(*bufPtr, 1024*1024)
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
		d.refreshGameRunning()
		d.scanAll()
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-d.reindexCh:
				d.scanAll()
			case p := <-d.fileEventCh:
				// Coalesce rapid bursts of inotify events so index.bin is written once per burst.
				batch := map[string]bool{p: true}
				debounce := time.NewTimer(150 * time.Millisecond)
			drainLoop:
				for len(batch) < 64 {
					select {
					case nextP := <-d.fileEventCh:
						batch[nextP] = true
					case <-debounce.C:
						break drainLoop
					}
				}
				if !debounce.Stop() {
					select {
					case <-debounce.C:
					default:
					}
				}
				changed := false
				for path := range batch {
					if d.indexSinglePathNoSave(path) {
						changed = true
					}
				}
				if changed {
					_ = d.saveIndex()
				}
			case <-ticker.C:
				if d.refreshGameRunning() {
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
					changed := false
					for i, p := range pending {
						if d.refreshGameRunning() {
							d.pendingMu.Lock()
							for _, rem := range pending[i:] {
								d.pendingPaths[rem] = true
							}
							d.pendingMu.Unlock()
							break
						}
						if d.indexSinglePathNoSave(p) {
							changed = true
						}
					}
					if changed {
						_ = d.saveIndex()
					}
				}

				// Auto-unload Clipstral after 3 minutes idle to free 1.75 GB GPU RAM & 126 ANE programs
				if !busy && !last.IsZero() && time.Since(last) > 3*time.Minute {
					d.stopClipstral("idle timeout (3m)")
				} else if d.unitActiveCached("ane-clipstral.service", 0) {
					d.checkClipstralHealth()
				} else {
					d.stateMu.Lock()
					d.clipstralReady = false
					d.stateMu.Unlock()
				}
			}
		}
	}()

	go d.runInotifyWatcher()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		_ = ln.Close()
		_ = os.Remove(*sockPath)
		os.Exit(0)
	}()

	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		go d.handleConn(c)
	}
}
