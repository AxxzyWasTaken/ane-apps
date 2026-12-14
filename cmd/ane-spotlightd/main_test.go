package main

import (
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func TestStripJSONCAndOmarchyMenu(t *testing.T) {
	defaultJSONC := `{
  // Root comment with trailing comma and URL inside string
  "system": {"icon":"q","label":"System","aliases":["power-menu"],},
  /* Multi-line
     block comment with // and "quotes" */
  "system.lock": {"icon":"l","label":"Lock","action":"omarchy-system-lock",},
  "system.reboot": {"icon":"r","label":"Reboot","action":"omarchy-system reboot"},
  "system.shutdown": {"icon":"p","label":"Shutdown","action":"omarchy-system shutdown"},
  "system.suspend": {"icon":"s","label":"Suspend","action":"systemctl suspend"},
  "appearance": {"icon":"a","label":"Appearance","aliases":["style"]},
  "appearance.theme": {"icon":"t","label":"Theme","aliases":["theme","themes"],"action":"omarchy-theme"},
  "appearance.background": {"icon":"b","label":"Background","aliases":["background","wallpaper"],"action":"omarchy-bg"},
  "trigger.capture": {"icon":"c","label":"Capture","aliases":["screenshot"]},
  "trigger.capture.screenshot": {"icon":"c","label":"Screenshot","action":"omarchy-capture-screenshot"},
  "learn.hyprland": {"icon":"h","label":"Hyprland","action":"omarchy-launch-webapp 'https://wiki.hypr.land/'"},
  "learn.keybindings": {"icon":"k","label":"Keybindings","action":"omarchy-keybindings \"foo // bar\" \\\\"},
  "update.omarchy": {"icon":"u","label":"Omarchy","action":"omarchy-update"},
  "update.hardware.wifi": {"icon":"w","label":"Wi-Fi","action":"omarchy-restart-wifi"},
  "update.hardware.bluetooth": {"icon":"b","label":"Bluetooth","action":"omarchy-restart-bluetooth"},
  "update.hardware.audio": {"icon":"a","label":"Audio","action":"omarchy-restart-audio"},
  "submenu.only": {"icon":"x","label":"No Action Here"},
}`

	extJSONC := `{
  // User override + custom command
  "system.lock": {"action":"custom-lock-cmd",},
  "personal.notes": {"label":"My Notes","aliases":["scratchpad",],"action":"omarchy-notes",},
}`

	dir := t.TempDir()
	defPath := filepath.Join(dir, "default.jsonc")
	extPath := filepath.Join(dir, "ext.jsonc")
	if err := os.WriteFile(defPath, []byte(defaultJSONC), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extPath, []byte(extJSONC), 0o644); err != nil {
		t.Fatal(err)
	}

	// Verify stripped output is valid JSON
	var rawMap map[string]any
	if err := json.Unmarshal(stripJSONC([]byte(defaultJSONC)), &rawMap); err != nil {
		t.Fatalf("stripJSONC produced invalid JSON: %v", err)
	}

	items := loadOmarchyCommands(defPath, extPath)
	byID := make(map[string]*IndexItem, len(items))
	for _, it := range items {
		byID[it.ID] = it
	}

	// Submenu-only entries without action must be omitted
	if _, ok := byID["cmd:submenu.only"]; ok {
		t.Fatalf("submenu-only entry without action should not be indexed")
	}

	// Extension override keeps existing label and replaces action
	lockItem, ok := byID["cmd:system.lock"]
	if !ok {
		t.Fatalf("missing cmd:system.lock")
	}
	if lockItem.Title != "Lock" || lockItem.Exec != "custom-lock-cmd" {
		t.Fatalf("override failed: got title=%q exec=%q", lockItem.Title, lockItem.Exec)
	}
	if lockItem.Subtitle != "System · Lock" {
		t.Fatalf("unexpected breadcrumb for system.lock: %q", lockItem.Subtitle)
	}
	if lockItem.Icon != "system-lock-screen-symbolic" {
		t.Fatalf("unexpected icon for system.lock: %q", lockItem.Icon)
	}
	if lockItem.Category != "commands" || lockItem.Mime != "application/x-omarchy-action" {
		t.Fatalf("unexpected category/mime: %q / %q", lockItem.Category, lockItem.Mime)
	}

	// Check URL and escaped strings survived JSONC stripping untouched
	if hypr, ok := byID["cmd:learn.hyprland"]; !ok || !strings.Contains(hypr.Exec, "https://wiki.hypr.land/") {
		t.Fatalf("URL inside string literal corrupted: %+v", hypr)
	}
	if kb, ok := byID["cmd:learn.keybindings"]; !ok || !strings.Contains(kb.Exec, "foo // bar") {
		t.Fatalf("// inside string literal corrupted: %+v", kb)
	}

	// Check breadcrumb rules
	if got := byID["cmd:appearance.theme"].Subtitle; got != "Appearance · Theme" {
		t.Fatalf("appearance.theme breadcrumb = %q, want %q", got, "Appearance · Theme")
	}
	if got := byID["cmd:trigger.capture.screenshot"].Subtitle; got != "Trigger · Capture" {
		t.Fatalf("trigger.capture.screenshot breadcrumb = %q, want %q", got, "Trigger · Capture")
	}

	// Check synthetic Omarchy Classic Menu entry
	classic, ok := byID["cmd:omarchy.classic-menu"]
	if !ok {
		t.Fatalf("missing synthetic cmd:omarchy.classic-menu")
	}
	if classic.Title != "Omarchy Classic Menu" || classic.Subtitle != "Open the original Omarchy root menu" ||
		classic.Exec != "omarchy-menu toggle root" || classic.Icon != "view-app-grid-symbolic" {
		t.Fatalf("unexpected classic menu entry: %+v", classic)
	}

	// Check custom extension entry
	if notes, ok := byID["cmd:personal.notes"]; !ok || notes.Title != "My Notes" || notes.Exec != "omarchy-notes" {
		t.Fatalf("missing/invalid custom extension entry: %+v", notes)
	}

	// Verify lexical matching on all common Omarchy search keywords
	d := newDaemon(dir, "http://127.0.0.1:1", filepath.Join(dir, "s.sock"), dir, dir)
	d.disableSystemctl = true
	for _, it := range items {
		d.items[it.ID] = it
	}
	keywords := []string{
		"wallpaper", "theme", "lock", "reboot", "shutdown", "sleep",
		"wifi", "bluetooth", "audio", "screenshot", "keybindings", "update", "omarchy",
	}
	for _, kw := range keywords {
		resp := d.handleSearch(Request{Op: "search", Query: kw, Category: "commands"})
		results := resp["results"].([]SearchResult)
		if len(results) == 0 {
			t.Errorf("command search for %q returned 0 results", kw)
		}
	}

	// If a real omarchy-menu.jsonc is available, make sure it parses cleanly with 0 errors
	realMenu := os.Getenv("OMARCHY_MENU_JSONC")
	if realMenu == "" {
		realMenu = "/usr/share/omarchy/default/omarchy/omarchy-menu.jsonc"
	}
	if _, err := os.Stat(realMenu); err == nil {
		realEntries, _, err := parseOmarchyJSONCFile(realMenu)
		if err != nil {
			t.Fatalf("failed to parse real omarchy-menu.jsonc: %v", err)
		}
		if len(realEntries) < 50 {
			t.Fatalf("expected many entries from real omarchy-menu.jsonc, got %d", len(realEntries))
		}
	}
}

func TestCalculatorAndConversions(t *testing.T) {
	cases := []struct {
		query     string
		wantTitle string
		wantRaw   string
	}{
		{"24 * 365", "8,760", "8760"},
		{"2 + 3 * 4", "14", "14"},
		{"(2 + 3) * 4", "20", "20"},
		{"-2^2", "-4", "-4"},
		{"(-2)^2", "4", "4"},
		{"2^-3", "0.125", "0.125"},
		{"2^3^2", "512", "512"},
		{"2 ** 10", "1,024", "1024"},
		{"10 % 3", "1", "1"},
		{"0.1 + 0.2", "0.3", "0.3"},
		{"0xff", "255", "255"},
		{"0x10 + 0b101", "21", "21"},
		{"sqrt(144)", "12", "12"},
		{"sin(pi/2)", "1", "1"},
		{"cos(0)", "1", "1"},
		{"tan(0)", "0", "0"},
		{"abs(-42)", "42", "42"},
		{"log(1000)", "3", "3"},
		{"ln(e)", "1", "1"},
		{"round(3.6)", "4", "4"},
		{"floor(3.9)", "3", "3"},
		{"ceil(3.1)", "4", "4"},
		{"15% of 240", "36", "36"},
		{"50%", "0.5", "0.5"},
		{"180 cm to ft", "5.9055 ft", "5.9055"},
		{"72 f in c", "22.2222 °C", "22.2222"},
		{"32 f to c", "0 °C", "0"},
		{"0 c to k", "273.15 K", "273.15"},
		{"100c to f", "212 °F", "212"},
		{"512 mb to gb", "0.5 GB", "0.5"},
		{"100 in to cm", "254 cm", "254"},
		{"2 h to s", "7,200 s", "7200"},
		{"1 kg to g", "1,000 g", "1000"},
		{"0xff to dec", "255", "255"},
		{"255 to hex", "0xff", "0xff"},
		{"42 to bin", "0b101010", "0b101010"},
		{"255 in oct", "0o377", "0o377"},
	}

	for _, tc := range cases {
		t0 := time.Now()
		res := evalCalculator(tc.query)
		elapsed := time.Since(t0)
		if res == nil {
			t.Errorf("evalCalculator(%q) = nil, want title=%q raw=%q", tc.query, tc.wantTitle, tc.wantRaw)
			continue
		}
		if res.ID != "calc:result" || res.Category != "calc" || res.Score != 10.0 || res.MatchReason != "Calculator" {
			t.Errorf("evalCalculator(%q) metadata mismatch: %+v", tc.query, res)
		}
		if res.Title != tc.wantTitle || res.CopyText != tc.wantRaw || res.Snippet != tc.wantRaw {
			t.Errorf("evalCalculator(%q) = (title=%q, copy=%q, snip=%q), want (title=%q, raw=%q)",
				tc.query, res.Title, res.CopyText, res.Snippet, tc.wantTitle, tc.wantRaw)
		}
		if elapsed > 5*time.Millisecond {
			t.Errorf("evalCalculator(%q) took %v (expected sub-ms)", tc.query, elapsed)
		}
	}

	// Single numbers and non-math queries MUST be rejected
	rejects := []string{
		"", "2026", "42", "-5", "3.14", "(42)", "e", "pi",
		"1 / 0", "10 % 0", "sqrt(-1)", "log(0)", "ln(-1)",
		"firefox", "wallpaper", "hello world", "180 cm to kg", "0x", "0b",
	}
	for _, q := range rejects {
		if res := evalCalculator(q); res != nil {
			t.Errorf("evalCalculator(%q) = %+v, want nil", q, res)
		}
	}
}

func TestWebSearchAndSafety(t *testing.T) {
	// Direct URLs
	urlCases := []struct {
		query   string
		wantURL string
	}{
		{"https://github.com/aurora-silicon/vane", "https://github.com/aurora-silicon/vane"},
		{"http://localhost:8080/health", "http://localhost:8080/health"},
		{"github.com/aurora-silicon/vane", "https://github.com/aurora-silicon/vane"},
		{"aurorasilicon.org", "https://aurorasilicon.org"},
	}
	for _, tc := range urlCases {
		res := evalWebQuery(tc.query)
		if res == nil {
			t.Fatalf("evalWebQuery(%q) = nil, want %q", tc.query, tc.wantURL)
		}
		if res.Category != "web" || res.Path != tc.wantURL {
			t.Errorf("evalWebQuery(%q): got cat=%q path=%q", tc.query, res.Category, res.Path)
		}
		if res.Exec != "" {
			t.Errorf("evalWebQuery(%q) must not populate Exec (shell injection risk): %q", tc.query, res.Exec)
		}
	}

	// Search prefixes + shell-injection payload escaping
	prefixCases := []struct {
		query        string
		wantPrefix   string
		wantContains string
	}{
		{"g rust async", "https://www.google.com/search?q=", "rust+async"},
		{"yt apple m4 max", "https://www.youtube.com/results?search_query=", "apple+m4+max"},
		{"gh aurora-silicon/vane", "https://github.com/search?q=", "aurora-silicon%2Fvane"},
		{"wiki Apple Silicon", "https://en.wikipedia.org/w/index.php?search=", "Apple+Silicon"},
		{"g hello; rm -rf / && $(id)", "https://www.google.com/search?q=", "hello%3B+rm+-rf+%2F+%26%26+%24%28id%29"},
	}
	for _, tc := range prefixCases {
		res := evalWebQuery(tc.query)
		if res == nil {
			t.Fatalf("evalWebQuery(%q) = nil", tc.query)
		}
		if res.Category != "web" || !strings.HasPrefix(res.Path, tc.wantPrefix) || !strings.Contains(res.Path, tc.wantContains) {
			t.Errorf("evalWebQuery(%q): unexpected URL %q", tc.query, res.Path)
		}
		if res.Exec != "" {
			t.Errorf("evalWebQuery(%q) must leave Exec empty so it never runs through sh -c: %q", tc.query, res.Exec)
		}
	}

	// Filenames & unsafe schemes must NOT match as URLs
	nonURLs := []string{
		"main.go", "README.md", "photo.png", "omarchy-menu.jsonc",
		"javascript:alert(1)", "file:///etc/passwd", "data:text/html,hi",
		"g ", "yt", "hello world",
	}
	for _, q := range nonURLs {
		if res := evalWebQuery(q); res != nil {
			t.Errorf("evalWebQuery(%q) = %+v, want nil", q, res)
		}
	}

	// Security: handleAction must reject untrusted exec commands and non-http(s) open_url
	dir := t.TempDir()
	d := newDaemon(dir, "http://127.0.0.1:1", filepath.Join(dir, "s.sock"), dir, dir)
	d.disableSystemctl = true
	d.items["app:trusted.desktop"] = &IndexItem{
		ID: "app:trusted.desktop", Title: "Trusted", Category: "apps", Exec: "true",
	}
	d.items["cmd:appearance.theme"] = &IndexItem{
		ID: "cmd:appearance.theme", Title: "Theme", Category: "commands", Exec: "true",
	}
	if resp := d.handleAction(Request{Op: "action", Action: "open", Exec: "touch /tmp/should-not-run"}); resp["ok"] != false {
		t.Errorf("expected untrusted exec to be rejected, got %+v", resp)
	}
	if resp := d.handleAction(Request{Op: "action", Action: "open_url", Path: "javascript:alert(1)"}); resp["ok"] != false {
		t.Errorf("expected javascript: URL to be rejected, got %+v", resp)
	}
	if resp := d.handleAction(Request{Op: "action", Action: "open_url", Path: "https://example.com\nrm -rf /"}); resp["ok"] != false {
		t.Errorf("expected URL with newline to be rejected, got %+v", resp)
	}
	if resp := d.handleAction(Request{Op: "action", Action: "open", Path: "javascript:alert(1)"}); resp["ok"] != false {
		t.Errorf("expected open javascript: URI to be rejected, got %+v", resp)
	}
	if resp := d.handleAction(Request{Op: "action", Action: "open", Path: "--help"}); resp["ok"] != false {
		t.Errorf("expected flag-like path to be rejected, got %+v", resp)
	}
	if resp := d.handleAction(Request{Op: "action", Action: "open", Path: "relative/path.txt"}); resp["ok"] != false {
		t.Errorf("expected relative path to be rejected, got %+v", resp)
	}
	// Quick Action pill open by canonical ID must succeed using indexed exec and record frecency under canonical ID
	if resp := d.handleAction(Request{
		Op: "action", Action: "open", ID: "cmd:appearance.theme", Exec: "stale-client-fallback",
	}); resp["ok"] != true {
		t.Errorf("expected canonical ID quick action open to succeed, got %+v", resp)
	}
	d.frecMu.RLock()
	themeCount := d.frecency["cmd:appearance.theme"].Count
	d.frecMu.RUnlock()
	if themeCount != 1 {
		t.Errorf("expected frecency count=1 for cmd:appearance.theme, got %d", themeCount)
	}
	// Unknown ID must not pollute frecency; resolveItemID falls back to matching Exec
	if gotID := d.resolveItemID(Request{ID: "nonexistent.id", Exec: "true"}); gotID == "nonexistent.id" {
		t.Errorf("resolveItemID returned unknown ID %q", gotID)
	}
}

func TestFrecencyBoostAndOrdering(t *testing.T) {
	now := time.Now().Unix()
	if got := frecencyBoost(FrecencyEntry{Count: 0, LastUsed: now}, now); got != 0 {
		t.Fatalf("count=0 boost = %v, want 0", got)
	}
	b1 := frecencyBoost(FrecencyEntry{Count: 1, LastUsed: now}, now)
	if math.Abs(b1-0.12) > 1e-6 {
		t.Fatalf("count=1 fresh boost = %v, want 0.12", b1)
	}
	bMax := frecencyBoost(FrecencyEntry{Count: 10000, LastUsed: now}, now)
	if math.Abs(bMax-0.65) > 1e-6 {
		t.Fatalf("high count boost = %v, want capped 0.65", bMax)
	}
	bOld := frecencyBoost(FrecencyEntry{Count: 10, LastUsed: now - 60*86400}, now)
	bFresh := frecencyBoost(FrecencyEntry{Count: 10, LastUsed: now}, now)
	if !(bOld > 0 && bOld < bFresh) {
		t.Fatalf("expected decayed boost 0 < %v < %v", bOld, bFresh)
	}

	dir := t.TempDir()
	d := newDaemon(dir, "http://127.0.0.1:1", filepath.Join(dir, "s.sock"), dir, dir)
	d.disableSystemctl = true
	d.items["app:firefox.desktop"] = &IndexItem{
		ID: "app:firefox.desktop", Title: "Firefox", Subtitle: "Web Browser",
		Path: "/usr/share/applications/firefox.desktop", Category: "apps", Exec: "firefox", Mtime: 200,
	}
	d.items["app:files.desktop"] = &IndexItem{
		ID: "app:files.desktop", Title: "Files", Subtitle: "File Manager",
		Path: "/usr/share/applications/files.desktop", Category: "apps", Exec: "nautilus", Mtime: 100,
	}
	d.items["cmd:appearance.theme"] = &IndexItem{
		ID: "cmd:appearance.theme", Title: "Theme", Subtitle: "Appearance · Theme",
		Path: "appearance.theme", Category: "commands", Exec: "omarchy-theme", Mtime: 50,
	}

	// Before frecency, Firefox beats Files on "f" due to newer Mtime (tie on lexical score)
	respBefore := d.handleSearch(Request{Op: "search", Query: "f", Category: "apps"})
	resBefore := respBefore["results"].([]SearchResult)
	if len(resBefore) != 2 || resBefore[0].ID != "app:firefox.desktop" {
		t.Fatalf("before frecency expected Firefox first, got %+v", resBefore)
	}

	// Record launches for Files and persist to frecency.json
	for i := 0; i < 5; i++ {
		d.recordLaunch(Request{Action: "open", Exec: "nautilus"})
	}
	if err := d.saveFrecency(); err != nil {
		t.Fatalf("saveFrecency failed: %v", err)
	}

	// Reload into a fresh Daemon to verify persistence
	d2 := newDaemon(dir, "http://127.0.0.1:1", filepath.Join(dir, "s.sock"), dir, dir)
	d2.disableSystemctl = true
	d2.items = d.items
	d2.loadFrecency()

	respAfter := d2.handleSearch(Request{Op: "search", Query: "f", Category: "apps"})
	resAfter := respAfter["results"].([]SearchResult)
	if len(resAfter) != 2 || resAfter[0].ID != "app:files.desktop" {
		t.Fatalf("after frecency expected Files first, got %+v", resAfter)
	}

	// Empty query returns frequent item first, then curated quick actions
	respEmpty := d2.handleSearch(Request{Op: "search", Query: "", Category: "all"})
	resEmpty := respEmpty["results"].([]SearchResult)
	if len(resEmpty) < 2 || resEmpty[0].ID != "app:files.desktop" || resEmpty[1].ID != "cmd:appearance.theme" {
		t.Fatalf("empty query order mismatch: %+v", resEmpty)
	}
}

func TestStatusCountsAndParseANEMs(t *testing.T) {
	dir := t.TempDir()
	d := newDaemon(dir, "http://127.0.0.1:1", filepath.Join(dir, "s.sock"), dir, dir)
	d.disableSystemctl = true
	d.items["app:a.desktop"] = &IndexItem{ID: "app:a.desktop", Category: "apps", HasVec: true}
	d.items["cmd:system.lock"] = &IndexItem{ID: "cmd:system.lock", Category: "commands", HasVec: true}
	d.items["cmd:appearance.theme"] = &IndexItem{ID: "cmd:appearance.theme", Category: "commands"}
	d.items["/img.png"] = &IndexItem{ID: "/img.png", Category: "images"}

	st := d.handleStatus()
	idx := st["index"].(map[string]any)
	if idx["total"] != 4 || idx["embedded"] != 2 || idx["apps"] != 1 || idx["commands"] != 2 || idx["images"] != 1 {
		t.Fatalf("unexpected status index counts: %+v", idx)
	}

	msCases := []struct {
		line string
		want float64
		ok   bool
	}{
		{"ane-upscale: 512x512 -> 1024x1024 | tiles=4 ane=18.42 ms total=45.10 ms", 18.42, true},
		{"ane-bg-blur: 1080p | fg_coverage=42.1% ane=6.125 ms -> out.png", 6.125, true},
		{"ane-whisper: chip=H16 ane=9.50ms total=12.00ms", 9.50, true},
		{"no timing here", 0, false},
	}
	for _, tc := range msCases {
		got, ok := parseANEMs(tc.line)
		if ok != tc.ok || math.Abs(got-tc.want) > 1e-6 {
			t.Errorf("parseANEMs(%q) = (%v, %v), want (%v, %v)", tc.line, got, ok, tc.want, tc.ok)
		}
	}
}

func newMockClipstralServer(t *testing.T, hits *atomic.Int64) *httptest.Server {
	t.Helper()
	vec := make([]float32, embedDim)
	for i := range vec {
		vec[i] = float32((i%13)-6) * 0.01
	}
	vec = normalizeVec(vec)

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		if r.URL.Path == "/v1/embeddings" {
			var body struct {
				Input []any `json:"input"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			type item struct {
				Index     int       `json:"index"`
				Embedding []float32 `json:"embedding"`
			}
			data := make([]item, len(body.Input))
			for i := range body.Input {
				data[i] = item{Index: i, Embedding: vec}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			return
		}
		http.NotFound(w, r)
	}))
}

func TestColdStartRestartZeroReembeds(t *testing.T) {
	home := t.TempDir()
	dataDir := filepath.Join(home, ".local/share/ane-spotlight")
	thumbDir := filepath.Join(home, ".cache/ane-spotlight/thumbs")
	sockPath := filepath.Join(home, "s.sock")

	// Create overlapping desktop files across ~/.local/share/applications, ~/Desktop, and ~/Projects
	// plus temp files and symlinked roots to reproduce the cold-start duplicate-ID re-embed bug.
	appDir := filepath.Join(home, ".local/share/applications")
	desktopDir := filepath.Join(home, "Desktop")
	projDir := filepath.Join(home, "Projects/sample-repo/desktop")
	docDir := filepath.Join(home, "Documents")
	picDir := filepath.Join(home, "Pictures")
	for _, dir := range []string{appDir, desktopDir, projDir, docDir, picDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Symlink ~/Wallpapers -> ~/Pictures to test root deduplication.
	if err := os.Symlink(picDir, filepath.Join(home, "Wallpapers")); err != nil {
		t.Fatal(err)
	}

	desktopA := "[Desktop Entry]\nType=Application\nName=Sample App\nExec=sample-app\n"
	desktopB := "[Desktop Entry]\nType=Application\nName=Sample App Copy\nExec=sample-app-copy\nComment=longer comment\n"
	desktopC := "[Desktop Entry]\nType=Application\nName=Repo Desktop\nExec=/usr/local/bin/sample-app\n"
	if err := os.WriteFile(filepath.Join(appDir, "sample.desktop"), []byte(desktopA), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(desktopDir, "sample.desktop"), []byte(desktopB), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "sample.desktop"), []byte(desktopC), 0o644); err != nil {
		t.Fatal(err)
	}
	// Give them distinct mtimes to guarantee mismatch if deduplication is broken.
	t1 := time.Now().Add(-3 * time.Hour)
	t2 := time.Now().Add(-2 * time.Hour)
	t3 := time.Now().Add(-1 * time.Hour)
	_ = os.Chtimes(filepath.Join(appDir, "sample.desktop"), t1, t1)
	_ = os.Chtimes(filepath.Join(desktopDir, "sample.desktop"), t2, t2)
	_ = os.Chtimes(filepath.Join(projDir, "sample.desktop"), t3, t3)

	// Normal doc with multi-byte UTF-8 and temp/backup files that must be ignored.
	utf8Doc := strings.Repeat("Résumé café naïve 日本語 — ", 90)
	docPath := filepath.Join(docDir, "notes.md")
	if err := os.WriteFile(docPath, []byte(utf8Doc), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tmp := range []string{"draft.tmp", "notes.md~", ".notes.md.swp", "#autosave#", "dl.crdownload"} {
		if err := os.WriteFile(filepath.Join(docDir, tmp), []byte("temp"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var hits atomic.Int64
	srv := newMockClipstralServer(t, &hits)
	defer srv.Close()

	// Run 1: initial scan embeds everything and saves index.bin.
	d1 := newDaemon(home, srv.URL, sockPath, dataDir, thumbDir)
	d1.disableSystemctl = true
	d1.scanAll()
	if hits.Load() == 0 {
		t.Fatalf("expected initial scanAll to call mock Clipstral")
	}
	d1.mu.RLock()
	n1 := len(d1.items)
	appItem := d1.items["app:sample.desktop"]
	docItem := d1.items[docPath]
	projDesktopItem := d1.items[filepath.Join(projDir, "sample.desktop")]
	d1.mu.RUnlock()

	if appItem == nil || appItem.Path != filepath.Join(appDir, "sample.desktop") {
		t.Fatalf("expected appDirs sample.desktop to win, got %+v", appItem)
	}
	if projDesktopItem == nil || projDesktopItem.Category == "apps" {
		t.Fatalf("expected source-repo .desktop to be indexed as regular file, got %+v", projDesktopItem)
	}
	if docItem == nil || !utf8.ValidString(docItem.Snippet) {
		t.Fatalf("expected valid UTF-8 snippet for docItem, got %+v", docItem)
	}
	for _, tmp := range []string{"draft.tmp", "notes.md~", ".notes.md.swp", "#autosave#", "dl.crdownload"} {
		if _, exists := d1.items[filepath.Join(docDir, tmp)]; exists {
			t.Fatalf("temp file %q should not be indexed", tmp)
		}
	}

	// Run 2: cold restart from index.bin -> MUST make 0 Clipstral HTTP calls!
	hits.Store(0)
	d2 := newDaemon(home, srv.URL, sockPath, dataDir, thumbDir)
	d2.disableSystemctl = true
	d2.loadIndex()
	if len(d2.items) != n1 {
		t.Fatalf("loaded %d items from index.bin, want %d", len(d2.items), n1)
	}
	d2.scanAll()
	if got := hits.Load(); got != 0 {
		t.Fatalf("cold restart triggered %d Clipstral HTTP calls, want 0", got)
	}

	// Unchanged inotify event must also NOT wake Clipstral.
	d2.indexSinglePath(docPath)
	if got := hits.Load(); got != 0 {
		t.Fatalf("unchanged indexSinglePath triggered %d Clipstral calls, want 0", got)
	}

	// Deleting ~/Projects/.../sample.desktop must NOT delete installed app:sample.desktop.
	if err := os.Remove(filepath.Join(projDir, "sample.desktop")); err != nil {
		t.Fatal(err)
	}
	d2.indexSinglePath(filepath.Join(projDir, "sample.desktop"))
	d2.mu.RLock()
	stillHasApp := d2.items["app:sample.desktop"] != nil
	d2.mu.RUnlock()
	if !stillHasApp {
		t.Fatalf("deleting source-repo sample.desktop removed installed app:sample.desktop")
	}
}

func TestSearchFastPathsCachingAndConcurrency(t *testing.T) {
	dir := t.TempDir()
	var hits atomic.Int64
	srv := newMockClipstralServer(t, &hits)
	defer srv.Close()

	d := newDaemon(dir, srv.URL, filepath.Join(dir, "s.sock"), dir, dir)
	d.disableSystemctl = true
	d.stateMu.Lock()
	d.clipstralReady = true
	d.stateMu.Unlock()

	it := &IndexItem{
		ID: "app:yapfast.desktop", Title: "Yapfast", Subtitle: "Fast Launcher",
		Path: "/usr/share/applications/yapfast.desktop", Category: "apps", Exec: "yapfast", Mtime: 100,
		HasVec: true, Vec: make([]float32, embedDim),
	}
	it.Vec[0] = 1.0
	it.prepareSearchFields()
	d.items[it.ID] = it

	// Empty, 1-char, and instant calc queries MUST NOT call Clipstral HTTP.
	_ = d.handleSearch(Request{Op: "search", Query: "", Category: "all"})
	_ = d.handleSearch(Request{Op: "search", Query: "y", Category: "all"})
	_ = d.handleSearch(Request{Op: "search", Query: "24 * 365", Category: "all"})
	if got := hits.Load(); got != 0 {
		t.Fatalf("empty/1-char/calc queries called Clipstral %d times, want 0", got)
	}

	// 2+ char semantic query calls Clipstral once, then serves from queryCache.
	resp1 := d.handleSearch(Request{Op: "search", Query: "yapfast", Category: "all"})
	resp2 := d.handleSearch(Request{Op: "search", Query: "YAPFAST", Category: "all"})
	if resp1["mode"] != "clipstral+fuzzy" || resp2["mode"] != "clipstral+fuzzy" {
		t.Fatalf("expected clipstral+fuzzy mode, got %v / %v", resp1["mode"], resp2["mode"])
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected exactly 1 Clipstral embedQuery call with cache hit on 2nd, got %d", got)
	}

	// Concurrent searches, status, frecency launches, and index saves under -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				_ = d.handleSearch(Request{Op: "search", Query: "yapfast", Category: "all"})
				_ = d.handleSearch(Request{Op: "search", Query: "", Category: "all"})
				_ = d.handleStatus()
				if i%5 == 0 {
					d.recordLaunch(Request{ID: "app:yapfast.desktop"})
				}
				if id == 0 && i%10 == 0 {
					_ = d.saveIndex()
				}
			}
		}(g)
	}
	wg.Wait()
	// Wait briefly for coalesced async frecency save to finish before TempDir cleanup.
	for i := 0; i < 50; i++ {
		d.frecSchedMu.Lock()
		saving := d.frecSaving
		d.frecSchedMu.Unlock()
		if !saving {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSessionEnvSecurityCalcAndCorruptIndex(t *testing.T) {
	dir := t.TempDir()
	d := newDaemon(dir, "http://127.0.0.1:1", filepath.Join(dir, "s.sock"), dir, dir)
	d.disableSystemctl = true

	// sessionEnv must always provide XDG_RUNTIME_DIR and DBUS_SESSION_BUS_ADDRESS.
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	env := d.sessionEnv()
	hasRT, hasDBus := false, false
	for _, kv := range env {
		if strings.HasPrefix(kv, "XDG_RUNTIME_DIR=") && len(kv) > len("XDG_RUNTIME_DIR=") {
			hasRT = true
		}
		if strings.HasPrefix(kv, "DBUS_SESSION_BUS_ADDRESS=unix:path=") {
			hasDBus = true
		}
	}
	if !hasRT || !hasDBus {
		t.Fatalf("sessionEnv missing required vars: hasRT=%v hasDBus=%v", hasRT, hasDBus)
	}

	// Security: reject invalid/flag/relative paths on reveal, upscale, bg_blur.
	for _, act := range []string{"reveal", "upscale", "bg_blur"} {
		for _, bad := range []string{"", "relative/file.png", "--flag", "/tmp/bad\npath"} {
			if resp := d.handleAction(Request{Op: "action", Action: act, Path: bad}); resp["ok"] != false {
				t.Errorf("action %q with bad path %q should fail, got %+v", act, bad, resp)
			}
		}
	}

	// Postfix percent edge cases in calculator.
	calcCases := []struct {
		q    string
		want string
	}{
		{"50% + 25%", "0.75"},
		{"100 - 20%", "99.8"},
		{"10 % (-3)", "1"},
	}
	for _, tc := range calcCases {
		res := evalCalculator(tc.q)
		if res == nil || res.CopyText != tc.want {
			t.Errorf("evalCalculator(%q) = %+v, want %q", tc.q, res, tc.want)
		}
	}

	// UTF-8 safe truncation never splits multi-byte runes.
	s := "hello 世界 café"
	for maxB := 0; maxB <= len(s); maxB++ {
		tr := truncateUTF8(s, maxB)
		if len(tr) > maxB || !utf8.ValidString(tr) {
			t.Fatalf("truncateUTF8(%q, %d) = %q invalid", s, maxB, tr)
		}
	}

	// Corrupt index.bin with absurd item count must be safely rejected without OOM.
	var badHdr []byte
	badHdr = append(badHdr, []byte(indexMagic)...)
	var cnt [4]byte
	binary.LittleEndian.PutUint32(cnt[:], 0xFFFFFFFF)
	badHdr = append(badHdr, cnt[:]...)
	if err := os.WriteFile(d.indexPath, badHdr, 0o600); err != nil {
		t.Fatal(err)
	}
	d.loadIndex()
	if len(d.items) != 0 {
		t.Fatalf("expected 0 items loaded from corrupt index, got %d", len(d.items))
	}
}

func makeBenchDaemon(b *testing.B, withVecs bool) *Daemon {
	b.Helper()
	dir := b.TempDir()
	d := newDaemon(dir, "http://127.0.0.1:1", filepath.Join(dir, "s.sock"), dir, dir)
	d.disableSystemctl = true

	sampleDocSnip := strings.Repeat("Apple Silicon M4 Max neural engine Vulkan shader pipeline benchmark notes and kernel debugging documentation. ", 12)
	var sampleVec []float32
	if withVecs {
		sampleVec = make([]float32, embedDim)
		for i := range sampleVec {
			sampleVec[i] = float32((i%17)-8) * 0.01
		}
		sampleVec = normalizeVec(sampleVec)
	}

	now := time.Now().Unix()
	add := func(it *IndexItem) {
		if withVecs {
			it.HasVec = true
			it.Vec = sampleVec
		}
		it.prepareSearchFields()
		d.items[it.ID] = it
	}

	// 80 apps (including yapfast and omasnap)
	for i := 0; i < 80; i++ {
		name := "AppTool " + string(rune('A'+(i%26))) + " " + string(rune('0'+(i%10)))
		id := "app:apptool-" + string(rune('a'+(i%26))) + "-" + string(rune('0'+(i%10))) + ".desktop"
		if i == 0 {
			name = "Yapfast"
			id = "app:yapfast.desktop"
		} else if i == 1 {
			name = "Omasnap"
			id = "app:omasnap.desktop"
		}
		add(&IndexItem{
			ID: id, Title: name, Subtitle: "Desktop Application Utility",
			Path: "/usr/share/applications/" + strings.TrimPrefix(id, "app:"),
			Category: "apps", Mime: "application/x-desktop",
			Snippet: name + " · Utility · fast native launcher tool",
			Exec:    strings.ToLower(name), Mtime: now - int64(i*60),
		})
	}
	// 90 Omarchy commands
	for i := 0; i < 90; i++ {
		id := "cmd:system.action" + string(rune('a'+(i%26))) + string(rune('0'+(i%10)))
		if i == 0 {
			id = "cmd:appearance.theme"
		} else if i == 1 {
			id = "cmd:appearance.background"
		} else if i == 2 {
			id = "cmd:system.lock"
		}
		add(&IndexItem{
			ID: id, Title: "System Action " + string(rune('A'+(i%26))),
			Subtitle: "System · Action", Path: strings.TrimPrefix(id, "cmd:"),
			Category: "commands", Mime: "application/x-omarchy-action",
			Snippet: "System Action · wallpaper theme screenshot lock wifi bluetooth",
			Exec:    "omarchy-action", Mtime: now - int64(i*120),
		})
	}
	// 350 images
	for i := 0; i < 350; i++ {
		title := "IMG_" + string(rune('0'+(i/100)%10)) + string(rune('0'+(i/10)%10)) + string(rune('0'+i%10)) + ".png"
		if i == 42 {
			title = "sunset_photo_beach.jpg"
		}
		p := "/home/user/Pictures/" + title
		add(&IndexItem{
			ID: p, Title: title, Subtitle: "~/Pictures · 2.4 MB", Path: p,
			Category: "images", Mime: "image/png", Size: 2400000, Mtime: now - int64(i*300),
		})
	}
	// 40 videos
	for i := 0; i < 40; i++ {
		title := "clip_" + string(rune('0'+(i/10)%10)) + string(rune('0'+i%10)) + ".mp4"
		p := "/home/user/Videos/" + title
		add(&IndexItem{
			ID: p, Title: title, Subtitle: "~/Videos · 48.0 MB", Path: p,
			Category: "videos", Mime: "video/mp4", Size: 48000000, Mtime: now - int64(i*600),
		})
	}
	// 400 docs with realistic snippets (~1.3 KB each)
	for i := 0; i < 400; i++ {
		title := "notes_doc_" + string(rune('0'+(i/100)%10)) + string(rune('0'+(i/10)%10)) + string(rune('0'+i%10)) + ".md"
		p := "/home/user/Documents/" + title
		add(&IndexItem{
			ID: p, Title: title, Subtitle: "~/Documents · 14 KB", Path: p,
			Category: "docs", Mime: "text/markdown", Snippet: sampleDocSnip,
			Size: 14000, Mtime: now - int64(i*180),
		})
	}
	// 249 general files (total = 1,209)
	for i := 0; i < 249; i++ {
		title := "archive_" + string(rune('0'+(i/100)%10)) + string(rune('0'+(i/10)%10)) + string(rune('0'+i%10)) + ".tar.zst"
		p := "/home/user/Downloads/" + title
		add(&IndexItem{
			ID: p, Title: title, Subtitle: "~/Downloads · 12.5 MB", Path: p,
			Category: "files", Mime: "application/octet-stream",
			Size: 12500000, Mtime: now - int64(i*240),
		})
	}

	d.frecency["app:yapfast.desktop"] = FrecencyEntry{Count: 15, LastUsed: now - 3600}
	d.frecency["cmd:appearance.theme"] = FrecencyEntry{Count: 8, LastUsed: now - 7200}
	d.refreshGameRunning()
	return d
}

func BenchmarkSearchLexical(b *testing.B) {
	d := makeBenchDaemon(b, false)
	reqs := []Request{
		{Op: "search", Query: "yapfast", Category: "all", Limit: 24},
		{Op: "search", Query: "sunset photo", Category: "images", Limit: 24},
		{Op: "search", Query: "omasnap", Category: "apps", Limit: 24},
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = d.handleSearch(reqs[i%len(reqs)])
	}
}

func BenchmarkSearchCalc(b *testing.B) {
	d := makeBenchDaemon(b, false)
	req := Request{Op: "search", Query: "24 * 365", Category: "all", Limit: 24}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = d.handleSearch(req)
	}
}

func BenchmarkSearchEmpty(b *testing.B) {
	d := makeBenchDaemon(b, false)
	req := Request{Op: "search", Query: "", Category: "all", Limit: 24}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = d.handleSearch(req)
	}
}

func BenchmarkSearchSemanticCached(b *testing.B) {
	d := makeBenchDaemon(b, true)
	qVec := make([]float32, embedDim)
	for i := range qVec {
		qVec[i] = float32((i%11)-5) * 0.01
	}
	d.queryCache["neural engine shader"] = normalizeVec(qVec)
	req := Request{Op: "search", Query: "neural engine shader", Category: "all", Limit: 24}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = d.handleSearch(req)
	}
}

func BenchmarkStatus(b *testing.B) {
	d := makeBenchDaemon(b, true)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = d.handleStatus()
	}
}

func TestIsGameProcessCordialAndGames(t *testing.T) {
	if !isGameProcess("Main", "/app/bin/cordial-run\x00--profile\x00default") {
		t.Fatalf("expected Roblox/Cordial Main process to be detected as game")
	}
	if !isGameProcess("cordial-run", "") {
		t.Fatalf("expected cordial-run to be detected as game")
	}
	if !isGameProcess("cordial-shell", "") {
		t.Fatalf("expected cordial-shell to be detected as game")
	}
	if isGameProcess("Main", "/usr/bin/python3\x00script.py") {
		t.Fatalf("did not expect non-game Main process to be detected as game")
	}
	if isGameProcess("helium", "/usr/bin/helium") {
		t.Fatalf("did not expect browser to be detected as game")
	}
}

func TestShouldColdStartSemantic(t *testing.T) {
	appHit := []scoredCand{{
		it:  &IndexItem{Title: "Cordial", Category: "apps"},
		lex: 1.0,
	}}
	cmdHit := []scoredCand{{
		it:  &IndexItem{Title: "Theme", Category: "commands"},
		lex: 0.95,
	}}
	weakHit := []scoredCand{{
		it:  &IndexItem{Title: "notes.txt", Category: "docs"},
		lex: 0.22,
	}}

	if shouldColdStartSemantic("co", "all", nil, nil) {
		t.Fatalf("2-char prefix must not cold-start Clipstral")
	}
	if shouldColdStartSemantic("cordial", "all", nil, appHit) {
		t.Fatalf("strong app prefix match must not cold-start Clipstral")
	}
	if shouldColdStartSemantic("theme", "all", nil, cmdHit) {
		t.Fatalf("strong command prefix match must not cold-start Clipstral")
	}
	if shouldColdStartSemantic("sunset beach", "apps", []string{"sunset", "beach"}, nil) {
		t.Fatalf("apps tab must never cold-start Clipstral")
	}
	if shouldColdStartSemantic("sunset beach", "commands", []string{"sunset", "beach"}, nil) {
		t.Fatalf("commands tab must never cold-start Clipstral")
	}
	if !shouldColdStartSemantic("sunset", "images", nil, nil) {
		t.Fatalf("explicit images tab >=3 runes should cold-start Clipstral")
	}
	if !shouldColdStartSemantic("cat on couch", "all", []string{"cat", "on", "couch"}, weakHit) {
		t.Fatalf("multi-word semantic query without app/cmd hit should cold-start Clipstral")
	}
	if !shouldColdStartSemantic("cathedral", "all", nil, weakHit) {
		t.Fatalf("unmatched single-word semantic query >=3 runes should cold-start Clipstral")
	}
}

func TestSpotlightServiceArgsStartAtNiceZeroWithSessionEnv(t *testing.T) {
	env := []string{"WAYLAND_DISPLAY=wayland-1", "INVOCATION_ID=abc", "JOURNAL_STREAM=8:9", "FOO=bar baz"}
	got := spotlightServiceArgs("/usr/bin/flatpak", []string{"run", "io.example.App"}, env, 42)
	joined := strings.Join(got, "\x00")
	for _, want := range []string{"--user", "--slice=app.slice", "--property=Nice=0", "--property=ExitType=cgroup",
		"--unit=app-spotlight-flatpak-42", "--setenv=WAYLAND_DISPLAY=wayland-1", "--setenv=FOO=bar baz"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %v", want, got)
		}
	}
	for _, bad := range []string{"--scope", "INVOCATION_ID", "JOURNAL_STREAM"} {
		if strings.Contains(joined, bad) {
			t.Errorf("unexpected %q in %v", bad, got)
		}
	}
	n := len(got)
	if got[n-3] != "/usr/bin/flatpak" || got[n-2] != "run" || got[n-1] != "io.example.App" || got[n-4] != "--" {
		t.Errorf("command tail wrong: %v", got[n-4:])
	}
}

func TestAppDirsIncludesFlatpakAndXdgDataDirs(t *testing.T) {
	home := t.TempDir()
	custom := filepath.Join(home, "custom-share")
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "xdg-home"))
	t.Setenv("XDG_DATA_DIRS", custom+":/var/lib/flatpak/exports/share:/usr/share")

	d := &Daemon{home: home}
	dirs := d.appDirs()
	want := []string{
		filepath.Join(home, ".local/share/applications"),
		filepath.Join(home, "xdg-home/applications"),
		filepath.Join(home, ".local/share/flatpak/exports/share/applications"),
		filepath.Join(custom, "applications"),
		"/var/lib/flatpak/exports/share/applications",
		"/usr/share/applications",
		"/usr/local/share/applications",
	}
	for _, w := range want {
		found := false
		for _, got := range dirs {
			if got == w {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("appDirs() missing %q; got %v", w, dirs)
		}
	}
	seen := make(map[string]bool)
	for _, got := range dirs {
		if seen[got] {
			t.Errorf("appDirs() returned duplicate %q in %v", got, dirs)
		}
		seen[got] = true
	}
}

