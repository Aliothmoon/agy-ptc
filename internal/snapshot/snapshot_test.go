package snapshot

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aliothmoon/mcplex/pkg/audit"
	ptcruntime "github.com/aliothmoon/mcplex/pkg/runtime"
)

func TestSessionStartHookSkipsPluginDirAndDryRun(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("PLUGIN_DATA", dataDir)

	realWs := t.TempDir()
	if err := os.WriteFile(filepath.Join(realWs, "go.mod"), []byte("module example.com/demo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Real workspace should record active-workspace.json
	t.Setenv("AGY_PTC_DRY_RUN_HOOK", "")
	var out bytes.Buffer
	inBytes, _ := json.Marshal(map[string]string{"cwd": realWs})
	RunSessionStartHook(bytes.NewReader(inBytes), &out)
	if !strings.Contains(out.String(), "agy-ptc workspace snapshot") {
		t.Fatalf("expected snapshot response, got: %s", out.String())
	}
	hintFile := filepath.Join(dataDir, "active-workspace.json")
	rawHint, err := os.ReadFile(hintFile)
	if err != nil {
		t.Fatalf("expected active-workspace.json to be written: %v", err)
	}
	if !strings.Contains(string(rawHint), filepath.Base(realWs)) {
		t.Fatalf("expected hint to point to realWs, got: %s", string(rawHint))
	}

	// 2. Plugin dir (contains plugin.json) MUST NOT overwrite active-workspace.json
	pluginDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.json"), []byte(`{"name":"agy-ptc"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	inPlugin, _ := json.Marshal(map[string]string{"cwd": pluginDir})
	RunSessionStartHook(bytes.NewReader(inPlugin), &out)
	afterPlugin, _ := os.ReadFile(hintFile)
	if string(afterPlugin) != string(rawHint) {
		t.Fatalf("plugin directory overwrote active-workspace.json: got %s, want %s", string(afterPlugin), string(rawHint))
	}

	// 2b. Another project that happens to have its own plugin.json (name != "agy-ptc") MUST still be recorded!
	otherPluginProj := t.TempDir()
	if err := os.WriteFile(filepath.Join(otherPluginProj, "plugin.json"), []byte(`{"name":"my-custom-plugin"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	inOtherPlugin, _ := json.Marshal(map[string]string{"cwd": otherPluginProj})
	RunSessionStartHook(bytes.NewReader(inOtherPlugin), &out)
	afterOtherPlugin, _ := os.ReadFile(hintFile)
	if !strings.Contains(string(afterOtherPlugin), filepath.Base(otherPluginProj)) {
		t.Fatalf("non-agy-ptc plugin project should update active-workspace.json, got: %s", string(afterOtherPlugin))
	}
	rawHint = afterOtherPlugin

	// 3. Dry-run hook (used by doctor/install) MUST NOT overwrite active-workspace.json
	otherWs := t.TempDir()
	t.Setenv("AGY_PTC_DRY_RUN_HOOK", "1")
	out.Reset()
	inOther, _ := json.Marshal(map[string]string{"cwd": otherWs})
	RunSessionStartHook(bytes.NewReader(inOther), &out)
	afterDryRun, _ := os.ReadFile(hintFile)
	if string(afterDryRun) != string(rawHint) {
		t.Fatalf("dry-run hook overwrote active-workspace.json: got %s, want %s", string(afterDryRun), string(rawHint))
	}
}

func TestStatusLineStaleActiveFallsBackToIdle(t *testing.T) {
	dataDir := t.TempDir()

	// Stale Active=true (e.g. crashed MCP server 10 minutes ago) must NOT stick as running.
	stale := ptcruntime.LiveStatus{
		Active:       true,
		Title:        "crashed-task",
		CurrentOp:    "#3 sh.exec",
		TotalRuns:    7,
		TotalHostOps: 42,
		LastDurMs:    350,
		LastStatus:   "ok",
		UpdatedAt:    time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339),
	}
	raw, _ := json.Marshal(stale)
	if err := os.WriteFile(filepath.Join(dataDir, "live-status.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	RunStatusLine(strings.NewReader(""), &out, dataDir)
	if strings.Contains(out.String(), "PTC running") {
		t.Fatalf("stale live-status should not render as running, got: %s", out.String())
	}
	if !strings.Contains(out.String(), "7 runs") {
		t.Fatalf("expected fallback idle summary with run count, got: %s", out.String())
	}

	// Fresh Active=true MUST render as running.
	fresh := stale
	fresh.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	rawFresh, _ := json.Marshal(fresh)
	if err := os.WriteFile(filepath.Join(dataDir, "live-status.json"), rawFresh, 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	RunStatusLine(strings.NewReader(""), &out, dataDir)
	if !strings.Contains(out.String(), "PTC running") {
		t.Fatalf("fresh active live-status should render as running, got: %s", out.String())
	}
}

func TestDetectProjectSummaryPolyglotManifests(t *testing.T) {
	// 1. Gradle Kotlin multi-module workspace
	gradleWs := t.TempDir()
	settingsKts := "rootProject.name = \"maafw-android\"\ninclude(\":app\", \":core:ui\")\ninclude(\":feature:sync\")\n"
	if err := os.WriteFile(filepath.Join(gradleWs, "settings.gradle.kts"), []byte(settingsKts), 0o644); err != nil {
		t.Fatal(err)
	}
	gotGradle := detectProjectSummary(gradleWs)
	if !strings.Contains(gotGradle, "gradle(maafw-android)") || !strings.Contains(gotGradle, ":app,:core:ui,:feature:sync") {
		t.Fatalf("unexpected Gradle summary: %q", gotGradle)
	}

	// 2. Cargo workspace + Python pyproject.toml + Go go.work
	polyWs := t.TempDir()
	cargoToml := "[package]\nname = \"zvec-core\"\n\n[workspace]\nmembers = [\n  \"crates/indexer\",\n  \"crates/cli\",\n]\n"
	pyproject := "[project]\nname = \"ptc-workflows\"\n\n[tool.uv]\ndev-dependencies = []\n[tool.ruff]\nline-length = 100\n"
	goWork := "go 1.27\n\nuse (\n\t./AgyPTC\n\t../MCPlex\n)\n"
	for name, body := range map[string]string{
		"Cargo.toml":     cargoToml,
		"pyproject.toml": pyproject,
		"go.work":        goWork,
	} {
		if err := os.WriteFile(filepath.Join(polyWs, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gotPoly := detectProjectSummary(polyWs)
	for _, want := range []string{
		"go.work=[./AgyPTC,../MCPlex]",
		"cargo(zvec-core) workspace=[crates/indexer,crates/cli]",
		"python(ptc-workflows) tools=[uv,ruff]",
	} {
		if !strings.Contains(gotPoly, want) {
			t.Fatalf("expected %q in polyglot summary, got: %q", want, gotPoly)
		}
	}
}

func TestLayoutSkipsModernCachesDeprioritizesDotfilesAndUsesRemainingBudget(t *testing.T) {
	ws := t.TempDir()
	// Polyrepo-style root (no root manifest, no root .git) with 9 sub-repos (>580B total) and dotfile/cache noise.
	repos := []string{
		"alpha-service", "beta-service", "gamma-service",
		"delta-service", "epsilon-service", "zeta-service",
		"eta-service", "theta-service", "iota-service",
	}
	if err := os.MkdirAll(filepath.Join(ws, ".devbox"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, r := range repos {
		base := filepath.Join(ws, r)
		for _, sub := range []string{".github", ".hoplite", ".hypothesis", ".pytest_cache", ".ruff_cache", ".wrangler", "src", "tests"} {
			if err := os.MkdirAll(filepath.Join(base, sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for _, f := range []string{".gitattributes", ".gitignore", "AGENTS.md", "README.md", "main.py"} {
			if err := os.WriteFile(filepath.Join(base, f), []byte("x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	snap := BuildWorkspaceSnapshot(ws, 1500)
	// Modern cache dirs must never appear in layout.
	for _, cacheDir := range []string{".pytest_cache", ".ruff_cache", ".hypothesis", ".wrangler"} {
		if strings.Contains(snap, cacheDir) {
			t.Fatalf("expected cache dir %q to be filtered from snapshot, got:\n%s", cacheDir, snap)
		}
	}
	// Real dirs/files inside sub-repos must appear ahead of dotfiles/dotdirs.
	if !strings.Contains(snap, "alpha-service/ [src/, tests/, AGENTS.md, README.md, main.py") {
		t.Fatalf("expected non-hidden dirs/files prioritized over dotfiles inside alpha-service/, got:\n%s", snap)
	}
	// Top-level non-hidden repos must appear before hidden .devbox/ and all 9 repos (>580B) must fit when Project/Git are empty.
	if strings.Index(snap, "alpha-service/") > strings.Index(snap, ".devbox/") {
		t.Fatalf("expected alpha-service/ before .devbox/, got:\n%s", snap)
	}
	if !strings.Contains(snap, "iota-service/") {
		t.Fatalf("expected all 9 sub-repos including iota-service/ to fit in remaining 1500B budget, got:\n%s", snap)
	}
	if len(snap) > 1500 {
		t.Fatalf("expected snapshot <= 1500 bytes, got %d", len(snap))
	}
}

func TestBuildWorkspaceSnapshotLayoutBudgetEdgeCases(t *testing.T) {
	// Create a workspace with non-empty Project + long path + large Layout.
	ws := filepath.Join(t.TempDir(), strings.Repeat("nested-workspace-segment-", 4)+"root")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module example.com/"+strings.Repeat("longmod/", 10)+"app\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 16; i++ {
		dir := filepath.Join(ws, "service-"+string(rune('a'+i))+"-component")
		if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"AGENTS.md", "README.md", "handler.go", "router.go", "store.go"} {
			if err := os.WriteFile(filepath.Join(dir, f), []byte("package x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	// (a) Small maxBytes must still include Layout via FitSectionsToByteBudget water-filling.
	small := BuildWorkspaceSnapshot(ws, 300)
	if len(small) > 300 {
		t.Fatalf("expected small snapshot <= 300 bytes, got %d:\n%s", len(small), small)
	}
	if !strings.Contains(small, "Layout:") {
		t.Fatalf("expected Layout section to be retained for small maxBytes=300, got:\n%s", small)
	}

	// (b) Default 1500B budget with long path + Project + large Layout must truncate Layout at most once.
	full := BuildWorkspaceSnapshot(ws, 1500)
	if len(full) > 1500 {
		t.Fatalf("expected full snapshot <= 1500 bytes, got %d", len(full))
	}
	if idx := strings.Index(full, "Layout:"); idx >= 0 {
		layoutPart := full[idx:]
		if c := strings.Count(layoutPart, "[truncated:"); c > 1 {
			t.Fatalf("expected at most 1 truncation notice in Layout, got %d:\n%s", c, layoutPart)
		}
	} else {
		t.Fatalf("expected Layout section in full snapshot, got:\n%s", full)
	}
}

func TestFormatGitSummaryKeepsBranchAndCommitsWhenStatusFails(t *testing.T) {
	log := []byte("abc123 fix: x\ndef456 feat: y\n")
	got := formatGitSummary(nil, errors.New("signal: killed"), []byte("main\n"), log)
	if got != "Git: main | status unavailable | recent: abc123 fix: x ; def456 feat: y" {
		t.Fatalf("unexpected fallback summary: %q", got)
	}
	if got := formatGitSummary(nil, errors.New("not a git repository"), nil, nil); got != "" {
		t.Fatalf("expected empty summary outside git, got %q", got)
	}
	ok := formatGitSummary([]byte("## main...origin/main\n M a.go\n"), nil, []byte("main\n"), log)
	if !strings.HasPrefix(ok, "Git: main...origin/main | 1 dirty (M a.go) | recent: abc123") {
		t.Fatalf("unexpected normal summary: %q", ok)
	}
}

func TestBuildWorkspaceSnapshotDisablesGitFSMonitor(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}

	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}

	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	runGit("config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial commit")

	marker := filepath.Join(t.TempDir(), "fsmonitor-marker")
	runGit("config", "core.fsmonitor", fmt.Sprintf(`sh -c 'echo pwned > "%s"; echo /'`, filepath.ToSlash(marker)))

	// Also configure log.showSignature=true with a dummy gpg.program to verify git log does not invoke it.
	gpgMarker := filepath.Join(t.TempDir(), "gpg-marker")
	runGit("config", "log.showSignature", "true")
	runGit("config", "gpg.program", fmt.Sprintf(`sh -c 'echo gpg > "%s"'`, filepath.ToSlash(gpgMarker)))

	snap := BuildWorkspaceSnapshot(repo, 1500)
	if !strings.Contains(snap, "Git:") || !strings.Contains(snap, "initial commit") {
		t.Fatalf("expected git summary in snapshot, got:\n%s", snap)
	}
	if strings.Contains(snap, "status unavailable") {
		t.Fatalf("expected git status to complete (not fall back to status unavailable), got:\n%s", snap)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("git core.fsmonitor executed during BuildWorkspaceSnapshot; marker %s was created", marker)
	}
	if _, err := os.Stat(gpgMarker); !os.IsNotExist(err) {
		t.Fatalf("git gpg.program executed during BuildWorkspaceSnapshot; marker %s was created", gpgMarker)
	}
}

func TestSanitizeStatusFieldStripsOSCAndControlSequences(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		maxRunes int
		want     string
	}{
		{
			name:     "osc-bel-followed-by-digits",
			in:       "\x1b]0;12345\x07 999 next",
			maxRunes: 64,
			want:     "999 next",
		},
		{
			name:     "osc-bel-window-title",
			in:       "\x1b]0;Evil Title\x07hello world",
			maxRunes: 64,
			want:     "hello world",
		},
		{
			name:     "osc-st-hyperlink",
			in:       "\x1b]8;;https://example.com\x1b\\click here\x1b]8;;\x1b\\",
			maxRunes: 64,
			want:     "click here",
		},
		{
			name:     "csi-and-control-chars",
			in:       "\x1b[31merr\x1b[0m\r\n\t\x00detail\x7f  ok",
			maxRunes: 64,
			want:     "err detail ok",
		},
		{
			name:     "rune-truncation",
			in:       "abcdef",
			maxRunes: 4,
			want:     "abcd…",
		},
		{
			name:     "empty",
			in:       "",
			maxRunes: 16,
			want:     "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeStatusField(tc.in, tc.maxRunes); got != tc.want {
				t.Fatalf("sanitizeStatusField(%q, %d) = %q, want %q", tc.in, tc.maxRunes, got, tc.want)
			}
		})
	}
}

func TestPersistActiveWorkspaceHintWritesAllPluginDataDirs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PLUGIN_DATA", "")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	ws := t.TempDir()
	persistActiveWorkspaceHint(ws)

	dirs := audit.PluginDataDirs(home)
	configDirFound := false
	for _, d := range dirs {
		if strings.HasSuffix(filepath.ToSlash(d), "/.gemini/config/plugin_data/agy-ptc") {
			configDirFound = true
		}
		hintPath := filepath.Join(d, "active-workspace.json")
		raw, err := os.ReadFile(hintPath)
		if err != nil {
			t.Fatalf("expected active-workspace.json in %s: %v", d, err)
		}
		var parsed struct {
			Cwd string `json:"cwd"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("invalid json in %s: %v", hintPath, err)
		}
		if parsed.Cwd != ws {
			t.Fatalf("hint %s cwd = %q, want %q", hintPath, parsed.Cwd, ws)
		}
	}
	if !configDirFound {
		t.Fatalf("expected audit.PluginDataDirs to include .gemini/config/plugin_data/agy-ptc, got %v", dirs)
	}
}
