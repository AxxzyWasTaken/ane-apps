package main

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
