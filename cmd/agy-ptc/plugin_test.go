package main

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aliothmoon/mcplex/pkg/audit"
	"github.com/aliothmoon/mcplex/pkg/events"
	"github.com/aliothmoon/mcplex/pkg/sandbox"
	"github.com/aliothmoon/mcplex/pkg/tui"
)

func TestPTCAgentManifestUsesOnlyRegisteredStaticTools(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "plugin", "agents", "ptc.md"))
	if err != nil {
		t.Fatalf("read ptc.md: %v", err)
	}
	content := strings.ReplaceAll(string(raw), "\r\n", "\n")
	if !strings.HasPrefix(content, "---\n") {
		t.Fatalf("expected YAML frontmatter at top of ptc.md")
	}
	rest := content[4:]
	end := strings.Index(rest, "\n---\n")
	if end < 0 {
		t.Fatalf("unterminated YAML frontmatter in ptc.md")
	}
	front := rest[:end]

	allowedStaticTools := map[string]bool{
		"read_file":        true,
		"write_file":       true,
		"edit_file":        true,
		"run_command":      true,
		"manage_task":      true,
		"search_web":       true,
		"ask_question":     true,
		"define_subagent":  true,
		"invoke_subagent":  true,
		"manage_subagents": true,
		"send_message":     true,
		"run_workflow":     true,
		"schedule":         true,
	}
	forbiddenDynamicTools := map[string]bool{
		"swarm":          true,
		"call_mcp_tool":  true,
		"list_resources": true,
		"read_resource":  true,
	}

	inTools := false
	foundTools := 0
	for _, line := range strings.Split(front, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "tools:" {
			inTools = true
			continue
		}
		if inTools {
			if strings.HasPrefix(trimmed, "- ") {
				toolName := strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))
				foundTools++
				if forbiddenDynamicTools[toolName] {
					t.Errorf("ptc.md lists non-registry dynamic tool %q (breaks invoke_subagent)", toolName)
				}
				if !allowedStaticTools[toolName] {
					t.Errorf("ptc.md lists unknown static tool %q", toolName)
				}
			} else if trimmed != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
				inTools = false
			}
		}
	}
	if foundTools == 0 {
		t.Fatalf("expected non-empty tools list in ptc.md")
	}
	if !strings.Contains(front, "inheritMcp: true") {
		t.Errorf("expected inheritMcp: true in ptc.md")
	}
}

func TestLocateSourcePluginDirRejectsForeignPluginManifest(t *testing.T) {
	tmp := t.TempDir()
	foreignDir := filepath.Join(tmp, "other-repo")
	if err := os.MkdirAll(foreignDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreignDir, "plugin.json"), []byte(`{"name":"some-other-plugin"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWd) }()
	if err := os.Chdir(foreignDir); err != nil {
		t.Fatal(err)
	}

	fakeExe := filepath.Join(tmp, "gobin", "agy-ptc")
	if got := locateSourcePluginDir(fakeExe); got != "" {
		t.Fatalf("expected empty plugin dir when cwd belongs to foreign plugin, got %q", got)
	}

	validPlugin := filepath.Join(foreignDir, "plugin")
	if err := os.MkdirAll(validPlugin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(validPlugin, "plugin.json"), []byte(`{"name":"agy-ptc"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got := locateSourcePluginDir(fakeExe)
	if filepath.Clean(got) != filepath.Clean(validPlugin) {
		t.Fatalf("expected %q, got %q", validPlugin, got)
	}
}

func TestComputeLiveTailStartBounds(t *testing.T) {
	cases := []struct {
		total int
		tail  int
		want  int
	}{
		{total: 10, tail: -1, want: 10},
		{total: 10, tail: 0, want: 10},
		{total: 10, tail: 5, want: 5},
		{total: 10, tail: 15, want: 0},
		{total: 0, tail: -5, want: 0},
	}
	for _, tc := range cases {
		got := computeLiveTailStart(tc.total, tc.tail)
		if got < 0 || got > tc.total {
			t.Fatalf("computeLiveTailStart(%d, %d) = %d (out of slice bounds [0,%d])", tc.total, tc.tail, got, tc.total)
		}
		if got != tc.want {
			t.Fatalf("computeLiveTailStart(%d, %d) = %d, want %d", tc.total, tc.tail, got, tc.want)
		}
	}
}

func TestAuditLogSourceReplaysExecutionsAndLiveEventsIntoTUI(t *testing.T) {
	tmp := t.TempDir()
	logger := audit.NewLogger(tmp)

	// 1. Historical run recorded only in executions.jsonl (simulates pre-existing history).
	logger.Record(audit.Entry{
		ID:            "ptc_20261123_050001_001",
		Timestamp:     "2026-11-23T05:00:01+08:00",
		Cwd:           "F:/Project/Golang/VM02",
		Title:         "Historical edit failure",
		Status:        "runtime_error",
		ErrorCategory: "edit_hunk_mismatch",
		ErrorMessage:  "NoMatch: target not found in a.go",
		DurationMs:    18,
		HostOps:       1,
		FailedOps:     1,
		Traces: []sandbox.OpTrace{
			{Seq: 1, Wave: 1, Capability: "edit.replace", Target: "a.go", DurationMs: 5, Status: "error", Kind: "NoMatch", Error: "target not found"},
		},
		Code:          `await edit.replace("a.go", "old", "new");`,
		ResultPreview: "[ptc runtime error]\nNoMatch: target not found in a.go",
	})

	// 2. Rich run recorded in BOTH events.jsonl and executions.jsonl (must deduplicate to 1 run).
	richID := "ptc_20261123_050002_a1b2_001"
	logger.RecordEvent(events.Event{
		Kind:       events.KindExecStart,
		Timestamp:  "2026-11-23T05:00:02+08:00",
		RunID:      richID,
		Tool:       "exec",
		Cwd:        "F:/Project/Golang/AgyPTC",
		Title:      "Rich live update",
		Status:     "running",
		Detail:     `await fs.write("hello.txt", "hi");`,
		DetailKind: "code",
	})
	logger.RecordEvent(events.Event{
		Kind:      events.KindFileCreate,
		Timestamp: "2026-11-23T05:00:02+08:00",
		RunID:     richID,
		Tool:      "fs.write",
		Cwd:       "F:/Project/Golang/AgyPTC",
		Path:      "hello.txt",
		Status:    "ok",
	})
	logger.RecordEvent(events.Event{
		Kind:       events.KindExecEnd,
		Timestamp:  "2026-11-23T05:00:02+08:00",
		RunID:      richID,
		Tool:       "exec",
		Cwd:        "F:/Project/Golang/AgyPTC",
		Title:      "Rich live update",
		Status:     "ok",
		DurationMs: 12,
		HostOps:    1,
		Detail:     "[ptc ok | 1 host ops | 12ms]",
		DetailKind: "text",
	})
	logger.Record(audit.Entry{
		ID:         richID,
		Timestamp:  "2026-11-23T05:00:02+08:00",
		Cwd:        "F:/Project/Golang/AgyPTC",
		Title:      "Rich live update",
		Status:     "ok",
		DurationMs: 12,
		HostOps:    1,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	src := tui.NewAuditLogSource(ctx, tmp, 50)
	defer src.Close()

	m := tui.NewModel(tui.Config{
		BrandName:     "AgyPTC",
		Endpoint:      tmp,
		Version:       "0.6.0",
		ModeLabel:     "logs",
		ShowErrorsTab: true,
	}, src)

	drainMessages := func(expectSubstr string, deadline time.Duration) string {
		timeout := time.After(deadline)
		for {
			select {
			case msg := <-src.Messages():
				m.Update(msg)
				view := m.View()
				if strings.Contains(view, expectSubstr) {
					return view
				}
			case <-timeout:
				return m.View()
			}
		}
	}

	view := drainMessages("Rich live update", 2*time.Second)
	if !strings.Contains(view, "AgyPTC") {
		t.Fatalf("expected AgyPTC brand in TUI header, got:\n%s", view)
	}
	if !strings.Contains(view, "Historical edit failure") || !strings.Contains(view, "Rich live update") {
		t.Fatalf("expected both historical and rich runs in TUI feed, got:\n%s", view)
	}
	if !strings.Contains(view, "2 runs") {
		t.Fatalf("expected deduplicated '2 runs' counter in header, got:\n%s", view)
	}
	if !strings.Contains(view, "Sess:All(2)") {
		t.Fatalf("expected 2 workspace sessions (VM02 + AgyPTC), got:\n%s", view)
	}

	// 3. Stream a brand-new live event after startup and verify 120ms tail picks it up.
	logger.RecordEvent(events.Event{
		Kind:      events.KindExecStart,
		Timestamp: time.Now().Format(time.RFC3339),
		RunID:     "ptc_live_stream_003",
		Tool:      "exec",
		Cwd:       "F:/Project/Golang/AgyPTC",
		Title:     "Streamed live run",
		Status:    "running",
	})
	liveView := drainMessages("Streamed live run", 2*time.Second)
	if !strings.Contains(liveView, "Streamed live run") {
		t.Fatalf("expected newly appended live event in TUI feed, got:\n%s", liveView)
	}
}

func TestLaunchMjsSupervisorHotReloadAndCrashRecovery(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	tmp := t.TempDir()
	binExt := ""
	if runtime.GOOS == "windows" {
		binExt = ".exe"
	}
	testBin := filepath.Join(tmp, "agy-ptc"+binExt)
	buildCmd := exec.Command("go", "build", "-o", testBin, ".")
	if out, bErr := buildCmd.CombinedOutput(); bErr != nil {
		t.Fatalf("go build test binary failed: %v\n%s", bErr, out)
	}

	launchScript, err := filepath.Abs(filepath.Join("..", "..", "plugin", "scripts", "launch.mjs"))
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(nodeBin, launchScript, "mcp", "--data-dir", filepath.Join(tmp, "data"))
	cmd.Env = append(os.Environ(), "AGY_PTC_BIN="+testBin)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
		// Ensure all hot-reloaded Windows worker processes have released testBin before TempDir cleanup.
		for i := 0; i < 20; i++ {
			if err := os.Remove(testBin); err == nil || os.IsNotExist(err) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()

	reader := bufio.NewReader(stdout)
	sendAndRead := func(payload string) string {
		t.Helper()
		if _, wErr := io.WriteString(stdin, payload+"\n"); wErr != nil {
			t.Fatalf("write stdin: %v", wErr)
		}
		line, rErr := reader.ReadString('\n')
		if rErr != nil {
			t.Fatalf("read stdout: %v", rErr)
		}
		return line
	}

	// 1. Handshake + initial exec call
	initResp := sendAndRead(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	if !strings.Contains(initResp, `"protocolVersion"`) {
		t.Fatalf("unexpected init response: %s", initResp)
	}
	_, _ = io.WriteString(stdin, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")

	wsArg, _ := json.Marshal(tmp)
	tryExtractWorkerPID := func(callID string) (int, bool, string) {
		t.Helper()
		raw := sendAndRead(`{"jsonrpc":"2.0","id":` + callID + `,"method":"tools/call","params":{"name":"exec","arguments":{"cwd":` + string(wsArg) + `,"code":"const r = await sh.run('node', ['-e', 'console.log(process.ppid)']); return r.stdout;"}}}`)
		var rpcResp struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(raw), &rpcResp); err != nil || len(rpcResp.Result.Content) == 0 {
			t.Fatalf("call %s malformed response: %v (raw=%s)", callID, err, raw)
		}
		txt := rpcResp.Result.Content[0].Text
		if rpcResp.Result.IsError {
			return 0, true, txt
		}
		lines := strings.Split(strings.TrimSpace(txt), "\n")
		pid, err := strconv.Atoi(strings.TrimSpace(lines[len(lines)-1]))
		if err != nil || pid <= 0 {
			t.Fatalf("failed parsing worker PID from %q: %v", txt, err)
		}
		return pid, false, txt
	}

	pid1, isErr1, txt1 := tryExtractWorkerPID("2")
	if isErr1 {
		t.Fatalf("call 2 failed: %s", txt1)
	}

	// 2. Simulate `agy-ptc install` updating the binary mtime while idle -> supervisor hot-reloads into a new worker PID!
	future := time.Now().Add(5 * time.Second)
	if err := os.Chtimes(testBin, future, future); err != nil {
		t.Fatal(err)
	}
	pid2, isErr2, txt2 := tryExtractWorkerPID("3")
	if isErr2 || pid2 == pid1 {
		t.Fatalf("expected supervisor to hot-reload into a new worker PID (was %d), got pid=%d err=%v txt=%s", pid1, pid2, isErr2, txt2)
	}

	// 3. Hard-kill worker pid2 -> supervisor keeps stdio pipe alive and respawns a fresh worker PID!
	if p2, findErr := os.FindProcess(pid2); findErr == nil {
		_ = p2.Kill()
	}
	time.Sleep(150 * time.Millisecond)
	pid3, isErr3, txt3 := tryExtractWorkerPID("4")
	if isErr3 {
		// If OS delivered exit slightly after call 4 wrote to stdin, call 4 cleanly reports worker restart and call 5 succeeds!
		if !strings.Contains(txt3, "restarted") {
			t.Fatalf("unexpected error on call 4 after worker kill: %s", txt3)
		}
		var isErr4 bool
		var txt4 string
		pid3, isErr4, txt4 = tryExtractWorkerPID("5")
		if isErr4 {
			t.Fatalf("retry call 5 after worker crash recovery failed: %s", txt4)
		}
	}
	if pid3 == pid2 {
		t.Fatalf("expected supervisor to respawn a new worker PID after hard crash, still got %d", pid3)
	}
}

func TestSidecarTailReadAndOpTraceStats(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	tmp := t.TempDir()
	jsonlPath := filepath.Join(tmp, "executions.jsonl")
	var b strings.Builder
	for i := 0; i < 40; i++ {
		b.WriteString(`{"id":"r_` + string(rune('a'+(i%20))) + `","timestamp":"2026-11-22T10:00:00Z","status":"ok","durationMs":50,"hostOps":6,"traces":[{"seq":1,"capability":"search.rg","status":"ok","durationMs":12}]}` + "\n")
	}
	b.WriteString(`{"id":"r_err","timestamp":"2026-11-22T10:01:00Z","status":"runtime_error","errorCategory":"edit_hunk_mismatch","durationMs":90,"hostOps":4,"failedOps":1,"traces":[{"seq":1,"capability":"t.edit","status":"error","durationMs":8,"error":"target not found"}]}` + "\n")
	if err := os.WriteFile(jsonlPath, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	serverMjs, err := filepath.Abs(filepath.Join("..", "..", "plugin", "sidecars", "ptc_panel", "server.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	script := `
import vm from 'node:vm';
import { pathToFileURL } from 'node:url';
const mod = await import(pathToFileURL(process.argv[1]).href);
const uiMod = await import(pathToFileURL(process.argv[3]).href);
const html = uiMod.buildUiHtml();
const m = /<script>([\s\S]*?)<\/script>/.exec(html);
if (!m) throw new Error('missing inline script in buildUiHtml()');
new vm.Script(m[1]);
const entries = mod.readJsonlEntries(process.argv[2], 1024);
const entriesCached = mod.readJsonlEntries(process.argv[2], 1024);
if (entries !== entriesCached) throw new Error('expected stat-memoized cache hit');
const stats = mod.computeStats(entries);
console.log(JSON.stringify({ count: entries.length, opsPerRun: stats.opsPerRun, failCap: stats.failingCapabilities[0] }));
`
	uiMjs, err := filepath.Abs(filepath.Join("..", "..", "plugin", "sidecars", "ptc_panel", "ui.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script, serverMjs, jsonlPath, uiMjs)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		t.Fatalf("sidecar module check failed: %v\n%s", runErr, out)
	}
	s := string(out)
	if !strings.Contains(s, `"capability":"t.edit"`) || !strings.Contains(s, `"failed":1`) {
		t.Fatalf("expected failingCapabilities to capture t.edit trace error, got: %s", s)
	}
}

func TestSidecarLogListShipsSummariesAndFindsFullEntry(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	serverMjs, err := filepath.Abs(filepath.Join("..", "..", "plugin", "sidecars", "ptc_panel", "server.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	script := `
import { pathToFileURL } from 'node:url';
const mod = await import(pathToFileURL(process.argv[1]).href);
const full = { id: 'r1', title: 't', status: 'partial_op_error', failedOps: 1, durationMs: 5, hostOps: 2, responseBytes: 9,
  code: 'x'.repeat(5000), resultPreview: 'y', traces: [{ capability: 'fs.read', status: 'error' }], errorMessage: 'fs.read: boom' };
const sum = mod.summarizeEntry(full);
const errCopy = { ...full, code: 'z'.repeat(9000) };
console.log(JSON.stringify({
  keys: Object.keys(sum).sort(),
  pick: mod.findEntry([[errCopy], [full]], 'r1').code.length,
  fallback: mod.findEntry([[], [full]], 'r1').code.length,
  miss: mod.findEntry([[full]], 'nope'),
}));
`
	out, err := exec.Command(nodeBin, "--input-type=module", "-e", script, serverMjs).CombinedOutput()
	if err != nil {
		t.Fatalf("sidecar helper check failed: %v\n%s", err, out)
	}
	want := `{"keys":["durationMs","failedOps","hostOps","id","responseBytes","status","title"],"pick":9000,"fallback":5000,"miss":null}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("got %s\nwant %s", out, want)
	}
}

func TestRunLogsJSONRespectsTailAndID(t *testing.T) {
	dataDir := t.TempDir()
	logsDir := filepath.Join(dataDir, "logs")
	if err := os.MkdirAll(logsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for i := 1; i <= 25; i++ {
		sb.WriteString(`{"id":"ptc_test_` + string(rune('a'+(i-1))) + `","timestamp":"2026-11-23T00:00:00Z","status":"runtime_error","errorMessage":"boom"}` + "\n")
	}
	if err := os.WriteFile(filepath.Join(logsDir, "errors.jsonl"), []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	captureLogs := func(args ...string) string {
		t.Helper()
		tmpPath := filepath.Join(t.TempDir(), "stdout.json")
		f, err := os.Create(tmpPath)
		if err != nil {
			t.Fatal(err)
		}
		origStdout := os.Stdout
		os.Stdout = f
		defer func() { os.Stdout = origStdout }()

		runLogs(args, true)
		_ = f.Close()
		out, err := os.ReadFile(tmpPath)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}

	var defaultEntries []map[string]any
	if err := json.Unmarshal([]byte(captureLogs("--data-dir", dataDir, "--json")), &defaultEntries); err != nil {
		t.Fatalf("default --json unmarshal failed: %v", err)
	}
	if len(defaultEntries) != 20 || defaultEntries[0]["id"] != "ptc_test_f" || defaultEntries[19]["id"] != "ptc_test_y" {
		t.Fatalf("expected default --tail 20 to return last 20 entries (f..y), got len=%d", len(defaultEntries))
	}

	var allEntries []map[string]any
	if err := json.Unmarshal([]byte(captureLogs("--data-dir", dataDir, "--json", "--tail", "0")), &allEntries); err != nil {
		t.Fatalf("--tail 0 --json unmarshal failed: %v", err)
	}
	if len(allEntries) != 25 {
		t.Fatalf("expected --tail 0 to return all 25 entries, got %d", len(allEntries))
	}

	var byID []map[string]any
	if err := json.Unmarshal([]byte(captureLogs("--data-dir", dataDir, "--json", "--id", "test_c")), &byID); err != nil {
		t.Fatalf("--id --json unmarshal failed: %v", err)
	}
	if len(byID) != 1 || byID[0]["id"] != "ptc_test_c" {
		t.Fatalf("expected --id test_c to return [ptc_test_c], got %+v", byID)
	}

	// Verify >384KB executions.jsonl auto-compacts under --json --tail 80 so sh.run (512KB cap) never truncates JSON!
	var bigExec strings.Builder
	bigCode := strings.Repeat("const padding = '0123456789abcdef';\n", 400) // ~14KB per entry -> 80 entries > 1.1MB raw
	codeJSON, _ := json.Marshal(bigCode)
	for i := 1; i <= 80; i++ {
		bigExec.WriteString(`{"id":"ptc_big_` + strconv.Itoa(i) + `","timestamp":"2026-11-23T01:00:00Z","status":"ok","code":` + string(codeJSON) + `,"resultPreview":` + string(codeJSON) + `}` + "\n")
	}
	if err := os.WriteFile(filepath.Join(logsDir, "executions.jsonl"), []byte(bigExec.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	origStdout := os.Stdout
	tmpOut := filepath.Join(t.TempDir(), "big.json")
	fOut, err := os.Create(tmpOut)
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = fOut
	runLogs([]string{"--data-dir", dataDir, "--json", "--tail", "80"}, false)
	_ = fOut.Close()
	os.Stdout = origStdout
	rawBig, err := os.ReadFile(tmpOut)
	if err != nil {
		t.Fatal(err)
	}
	if len(rawBig) > 240*1024 {
		t.Fatalf("expected auto-compacted JSON <= 240KB to fit inside sh.run 256KB cap, got %d bytes", len(rawBig))
	}
	var parsedBig []map[string]any
	if err := json.Unmarshal(rawBig, &parsedBig); err != nil || len(parsedBig) != 80 {
		t.Fatalf("expected valid 80-entry JSON after auto-compaction, got len=%d err=%v", len(parsedBig), err)
	}
}

func TestPluginManifestAndReadmeMarketplaceReadiness(t *testing.T) {
	pluginDir := filepath.Join("..", "..", "plugin")
	rawManifest, err := os.ReadFile(filepath.Join(pluginDir, "plugin.json"))
	if err != nil {
		t.Fatalf("read plugin.json: %v", err)
	}
	var m struct {
		Name             string   `json:"name"`
		DisplayName      string   `json:"displayName"`
		Version          string   `json:"version"`
		Description      string   `json:"description"`
		Logo             string   `json:"logo"`
		SuggestedPrompts []string `json:"suggestedPrompts"`
		Homepage         string   `json:"homepage"`
		Repository       string   `json:"repository"`
		License          string   `json:"license"`
	}
	if err := json.Unmarshal(rawManifest, &m); err != nil {
		t.Fatalf("unmarshal plugin.json: %v", err)
	}
	if m.Name != "agy-ptc" {
		t.Fatalf("expected name 'agy-ptc', got %q", m.Name)
	}
	if m.DisplayName != "AgyPTC" {
		t.Fatalf("expected displayName 'AgyPTC', got %q", m.DisplayName)
	}
	if len(m.Description) < 80 || len(m.Description) > 160 {
		t.Fatalf("expected description length in 80..160 chars for Marketplace cards, got %d (%q)", len(m.Description), m.Description)
	}
	if m.Logo == "" {
		t.Fatal("expected bundled logo path in plugin.json")
	}
	if _, err := os.Stat(filepath.Join(pluginDir, filepath.FromSlash(m.Logo))); err != nil {
		t.Fatalf("bundled logo %q missing: %v", m.Logo, err)
	}
	if len(m.SuggestedPrompts) == 0 || len(m.SuggestedPrompts) > 3 {
		t.Fatalf("expected 1..3 suggestedPrompts, got %d", len(m.SuggestedPrompts))
	}

	rawReadme, err := os.ReadFile(filepath.Join(pluginDir, "README.md"))
	if err != nil {
		t.Fatalf("read plugin/README.md: %v", err)
	}
	readme := string(rawReadme)
	if len(readme) < 600 {
		t.Fatalf("expected standalone Marketplace overview in plugin/README.md, got %d bytes", len(readme))
	}
	if strings.Contains(readme, "](../") || strings.Contains(readme, "](./../") {
		t.Fatal("plugin/README.md contains parent-relative links (../) that break in Marketplace bundles")
	}
}

func buildMockReleaseArchive(t *testing.T, binBytes []byte, binName string) (archiveName string, archiveBytes []byte, shaHex string) {
	t.Helper()
	rawManifest, err := os.ReadFile(filepath.Join("..", "..", "plugin", "plugin.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(rawManifest, &m); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if runtime.GOOS == "windows" {
		archiveName = "agy-ptc_" + m.Version + "_" + runtime.GOOS + "_" + runtime.GOARCH + ".zip"
		zw := zip.NewWriter(&buf)
		fw, err := zw.Create(binName)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(binBytes); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
	} else {
		archiveName = "agy-ptc_" + m.Version + "_" + runtime.GOOS + "_" + runtime.GOARCH + ".tar.gz"
		gw := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gw)
		hdr := &tar.Header{
			Name:     "./" + binName,
			Mode:     0o755,
			Size:     int64(len(binBytes)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(binBytes); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gw.Close(); err != nil {
			t.Fatal(err)
		}
	}
	archiveBytes = buf.Bytes()
	sum := sha256.Sum256(archiveBytes)
	shaHex = hex.EncodeToString(sum[:])
	return archiveName, archiveBytes, shaHex
}

func TestLaunchMjsAutoBootstrapWithSHA256Verification(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skipf("unsupported test arch %s", runtime.GOARCH)
	}

	tmp := t.TempDir()
	binName := "agy-ptc"
	if runtime.GOOS == "windows" {
		binName = "agy-ptc.exe"
	}
	builtBin := filepath.Join(tmp, "built-"+binName)
	if out, bErr := exec.Command("go", "build", "-o", builtBin, ".").CombinedOutput(); bErr != nil {
		t.Fatalf("go build failed: %v\n%s", bErr, out)
	}
	binBytes, err := os.ReadFile(builtBin)
	if err != nil {
		t.Fatal(err)
	}
	archiveName, archiveBytes, validSha := buildMockReleaseArchive(t, binBytes, binName)

	launchScript, err := filepath.Abs(filepath.Join("..", "..", "plugin", "scripts", "launch.mjs"))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Tampered SHA-256 in checksums.txt MUST be rejected without installing the binary.
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/checksums.txt":
			_, _ = io.WriteString(w, strings.Repeat("0", 64)+"  "+archiveName+"\n")
		case "/" + archiveName:
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer badSrv.Close()

	badDataDir := filepath.Join(tmp, "bad-data")
	badCmd := exec.Command(nodeBin, launchScript, "mcp", "--data-dir", badDataDir)
	badCmd.Env = append(os.Environ(),
		"AGY_PTC_BIN=",
		"AGY_PTC_SKIP_LOCAL=1",
		"AGY_PTC_SKIP_PATH=1",
		"AGY_PTC_RELEASE_BASE_URL="+badSrv.URL,
	)
	badIn, _ := badCmd.StdinPipe()
	badOut, _ := badCmd.StdoutPipe()
	if err := badCmd.Start(); err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(badIn, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`+"\n")
	badLine, err := bufio.NewReader(badOut).ReadString('\n')
	_ = badIn.Close()
	_ = badCmd.Wait()
	if err != nil || !strings.Contains(badLine, "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 mismatch error response, got err=%v line=%s", err, badLine)
	}
	if _, stErr := os.Stat(filepath.Join(badDataDir, "bin", binName)); !os.IsNotExist(stErr) {
		t.Fatalf("tampered binary must not be written to dataDir/bin, stat err=%v", stErr)
	}

	// 2. Valid SHA-256 auto-downloads, extracts to ${PLUGIN_DATA}/bin, and completes MCP initialize + exec round-trip!
	goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/checksums.txt":
			_, _ = io.WriteString(w, validSha+"  "+archiveName+"\n")
		case "/" + archiveName:
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer goodSrv.Close()

	goodDataDir := filepath.Join(tmp, "good-data")
	goodCmd := exec.Command(nodeBin, launchScript, "mcp", "--data-dir", goodDataDir)
	goodCmd.Env = append(os.Environ(),
		"AGY_PTC_BIN=",
		"AGY_PTC_SKIP_LOCAL=1",
		"AGY_PTC_SKIP_PATH=1",
		"AGY_PTC_RELEASE_BASE_URL="+goodSrv.URL,
	)
	goodIn, _ := goodCmd.StdinPipe()
	goodOut, _ := goodCmd.StdoutPipe()
	if err := goodCmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = goodIn.Close()
		_ = goodCmd.Wait()
		for i := 0; i < 20; i++ {
			if err := os.Remove(filepath.Join(goodDataDir, "bin", binName)); err == nil || os.IsNotExist(err) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()

	goodReader := bufio.NewReader(goodOut)
	_, _ = io.WriteString(goodIn, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`+"\n")
	initLine, err := goodReader.ReadString('\n')
	if err != nil || !strings.Contains(initLine, `"protocolVersion"`) {
		t.Fatalf("expected valid initialize response after auto-bootstrap, got err=%v line=%s", err, initLine)
	}
	_, _ = io.WriteString(goodIn, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")

	wsJSON, _ := json.Marshal(tmp)
	_, _ = io.WriteString(goodIn, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"exec","arguments":{"cwd":`+string(wsJSON)+`,"code":"return 40 + 2;"}}}`+"\n")
	execLine, err := goodReader.ReadString('\n')
	if err != nil || !strings.Contains(execLine, "42") {
		t.Fatalf("expected exec result 42 from auto-bootstrapped binary, got err=%v line=%s", err, execLine)
	}
	if _, stErr := os.Stat(filepath.Join(goodDataDir, "bin", binName)); stErr != nil {
		t.Fatalf("expected bootstrapped binary in %s/bin: %v", goodDataDir, stErr)
	}
}

func TestSidecarIssue3StatsSeparationCancelFilterAndWindowNotice(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	tmp := t.TempDir()
	jsonlPath := filepath.Join(tmp, "executions.jsonl")
	var b strings.Builder
	// 1. Caught defensive probes (partial_op_error) must NOT pollute categories or failingCapabilities.
	b.WriteString(`{"id":"r_caught","timestamp":"2026-12-07T10:00:00Z","status":"partial_op_error","errorCategory":"not_found","durationMs":30,"hostOps":2,"failedOps":1,"traces":[{"seq":1,"capability":"fs.list","status":"error","kind":"NotFound","error":"docs/adr not found"},{"seq":2,"capability":"fs.read","status":"ok"}]}` + "\n")
	// 2. Uncaught error with cascading canceled sibling traces (both new status:'canceled' and legacy status:'error' + 'context canceled').
	b.WriteString(`{"id":"r_cancel","timestamp":"2026-12-07T10:01:00Z","status":"runtime_error","errorCategory":"not_found","durationMs":40,"hostOps":3,"failedOps":1,"traces":[{"seq":1,"capability":"fs.read","status":"error","kind":"NotFound","error":"missing.go not found"},{"seq":2,"capability":"search.rg","status":"canceled","kind":"Canceled","error":"context canceled"},{"seq":3,"capability":"git.status","status":"error","kind":"Error","error":"git status canceled: context canceled"}]}` + "\n")
	// 3. Three edit.apply failures: 1x early rare error, 2x frequent error -> sample must pick the frequent one.
	b.WriteString(`{"id":"r_e1","timestamp":"2026-12-07T10:02:00Z","status":"runtime_error","errorCategory":"edit_hunk_mismatch","durationMs":20,"hostOps":1,"failedOps":1,"traces":[{"seq":1,"capability":"edit.apply","status":"error","kind":"BadArgs","error":"early rare overlap"}]}` + "\n")
	b.WriteString(`{"id":"r_e2","timestamp":"2026-12-07T10:03:00Z","status":"runtime_error","errorCategory":"edit_hunk_mismatch","durationMs":20,"hostOps":1,"failedOps":1,"traces":[{"seq":1,"capability":"edit.apply","status":"error","kind":"NoMatch","error":"dominant target mismatch"}]}` + "\n")
	b.WriteString(`{"id":"r_e3","timestamp":"2026-12-07T10:04:00Z","status":"runtime_error","errorCategory":"edit_hunk_mismatch","durationMs":20,"hostOps":1,"failedOps":1,"traces":[{"seq":1,"capability":"edit.apply","status":"error","kind":"NoMatch","error":"dominant target mismatch"}]}` + "\n")
	if err := os.WriteFile(jsonlPath, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	serverMjs, err := filepath.Abs(filepath.Join("..", "..", "plugin", "sidecars", "ptc_panel", "server.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	script := `
import { pathToFileURL } from 'node:url';
const [serverPath, jsonlPath] = process.argv.slice(1);
const mod = await import(pathToFileURL(serverPath).href);
const full = mod.readJsonlWindow(jsonlPath, 4 * 1024 * 1024);
const small = mod.readJsonlWindow(jsonlPath, 256);
const stats = mod.computeStats(full.entries);
console.log(JSON.stringify({ fullTrunc: full.truncated, smallTrunc: small.truncated, smallSize: small.fileSizeBytes, stats }));
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script, serverMjs, jsonlPath)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		t.Fatalf("sidecar issue3 check failed: %v\n%s", runErr, out)
	}
	var res struct {
		FullTrunc  bool `json:"fullTrunc"`
		SmallTrunc bool `json:"smallTrunc"`
		SmallSize  int  `json:"smallSize"`
		Stats      struct {
			Categories          map[string]int `json:"categories"`
			CaughtCategories    map[string]int `json:"caughtCategories"`
			FailingCapabilities []struct {
				Capability string `json:"capability"`
				Failed     int    `json:"failed"`
				Sample     string `json:"sample"`
			} `json:"failingCapabilities"`
		} `json:"stats"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("unmarshal sidecar JSON failed: %v\nraw: %s", err, out)
	}
	if res.FullTrunc || !res.SmallTrunc || res.SmallSize <= 256 {
		t.Fatalf("unexpected tail window metadata: %+v", res)
	}
	if res.Stats.Categories["not_found"] != 1 || res.Stats.CaughtCategories["not_found"] != 1 {
		t.Fatalf("expected uncaught not_found=1 and caught not_found=1, got cats=%+v caught=%+v", res.Stats.Categories, res.Stats.CaughtCategories)
	}
	for _, fc := range res.Stats.FailingCapabilities {
		if fc.Capability == "fs.list" || fc.Capability == "search.rg" || fc.Capability == "git.status" {
			t.Fatalf("caught or canceled capability leaked into failingCapabilities: %+v", res.Stats.FailingCapabilities)
		}
		if fc.Capability == "edit.apply" && fc.Sample != "dominant target mismatch" {
			t.Fatalf("expected most-frequent sample for edit.apply, got %q", fc.Sample)
		}
	}
}

func TestSidecarReadJsonlWindowBackfillsRotatedBackup(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	tmp := t.TempDir()
	bakPath := filepath.Join(tmp, "executions.jsonl.1")
	curPath := filepath.Join(tmp, "executions.jsonl")

	bakLines := strings.Join([]string{
		`{"id":"b1","timestamp":"2026-12-10T10:00:00Z","status":"ok"}`,
		`{"id":"b2","timestamp":"2026-12-11T10:00:00Z","status":"ok"}`,
		`{"id":"b3","timestamp":"2026-12-12T10:00:00Z","status":"ok"}`,
	}, "\n") + "\n"
	// Overlap b3 to verify dedupe across rotation boundary.
	curLines := strings.Join([]string{
		`{"id":"b3","timestamp":"2026-12-12T10:00:00Z","status":"ok"}`,
		`{"id":"c1","timestamp":"2026-12-13T01:00:00Z","status":"ok"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(bakPath, []byte(bakLines), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(curPath, []byte(curLines), 0o600); err != nil {
		t.Fatal(err)
	}

	serverPath := filepath.Join("..", "..", "plugin", "sidecars", "ptc_panel", "server.mjs")
	absServer, err := filepath.Abs(serverPath)
	if err != nil {
		t.Fatal(err)
	}
	script := `
import { pathToFileURL } from 'node:url';
const [serverPath, curPath] = process.argv.slice(1);
const mod = await import(pathToFileURL(serverPath).href);
const full = mod.readJsonlWindow(curPath, 4096);
const capped = mod.readJsonlWindow(curPath, 190);
console.log(JSON.stringify({
  fullIds: full.entries.map(e => e.id),
  fullTrunc: full.truncated,
  fullSize: full.fileSizeBytes,
  cappedIds: capped.entries.map(e => e.id),
  cappedTrunc: capped.truncated,
  cappedSize: capped.fileSizeBytes,
}));
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script, absServer, curPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node rotated window test failed: %v\n%s", err, out)
	}
	var res struct {
		FullIDs     []string `json:"fullIds"`
		FullTrunc   bool     `json:"fullTrunc"`
		FullSize    int      `json:"fullSize"`
		CappedIDs   []string `json:"cappedIds"`
		CappedTrunc bool     `json:"cappedTrunc"`
		CappedSize  int      `json:"cappedSize"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &res); err != nil {
		t.Fatalf("unmarshal failed: %v\nraw: %s", err, out)
	}
	if res.FullTrunc || res.FullSize != len(bakLines)+len(curLines) {
		t.Fatalf("unexpected full window meta: %+v", res)
	}
	if strings.Join(res.FullIDs, ",") != "b1,b2,b3,c1" {
		t.Fatalf("expected deduplicated b1,b2,b3,c1, got %v", res.FullIDs)
	}
	if !res.CappedTrunc || res.CappedSize != len(bakLines)+len(curLines) || len(res.CappedIDs) < 2 || res.CappedIDs[len(res.CappedIDs)-1] != "c1" {
		t.Fatalf("expected truncated backfill ending at c1, got %+v", res)
	}
}

// lineChan streams newline-terminated stdout lines so tests can bound each read with a deadline.
func lineChan(r io.Reader) <-chan string {
	ch := make(chan string, 16)
	go func() {
		defer close(ch)
		br := bufio.NewReader(r)
		for {
			line, err := br.ReadString('\n')
			if line != "" {
				ch <- line
			}
			if err != nil {
				return
			}
		}
	}()
	return ch
}

func readLineWithin(t *testing.T, ch <-chan string, d time.Duration) string {
	t.Helper()
	select {
	case line, ok := <-ch:
		if !ok {
			t.Fatal("supervisor stdout closed")
		}
		return line
	case <-time.After(d):
		t.Fatalf("no supervisor response within %s", d)
	}
	return ""
}

func TestLaunchMjsSupervisorAnswersRequestsWhileCrashLooping(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	tmp := t.TempDir()
	crashSrc := filepath.Join(tmp, "crash.go")
	if err := os.WriteFile(crashSrc, []byte("package main\n\nimport \"os\"\n\nfunc main() { os.Exit(3) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	crashBin := filepath.Join(tmp, "crash")
	if runtime.GOOS == "windows" {
		crashBin += ".exe"
	}
	build := exec.Command("go", "build", "-o", crashBin, crashSrc)
	build.Dir = tmp
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build crash worker failed: %v\n%s", err, out)
	}
	launchScript, err := filepath.Abs(filepath.Join("..", "..", "plugin", "scripts", "launch.mjs"))
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(nodeBin, launchScript, "mcp", "--data-dir", filepath.Join(tmp, "data"))
	cmd.Env = append(os.Environ(), "AGY_PTC_BIN="+crashBin)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	lines := lineChan(stdout)
	send := func(s string) {
		t.Helper()
		if _, err := io.WriteString(stdin, s+"\n"); err != nil {
			t.Fatalf("write stdin: %v", err)
		}
	}

	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	if got := readLineWithin(t, lines, 10*time.Second); !strings.Contains(got, `"id":1`) {
		t.Fatalf("expected error response for id 1, got %s", got)
	}
	// id 2 is queued while the worker restarts and crashes until the loop limit; id 3 arrives during the loop.
	// Both must be answered instead of hanging until the host's tool timeout.
	for _, id := range []string{"2", "3"} {
		send(`{"jsonrpc":"2.0","id":` + id + `,"method":"tools/call","params":{"name":"exec","arguments":{"code":"return 1"}}}`)
		got := readLineWithin(t, lines, 10*time.Second)
		if !strings.Contains(got, `"id":`+id) || !strings.Contains(got, "crashed repeatedly") {
			t.Fatalf("expected crash-loop error for id %s, got %s", id, got)
		}
	}
}

func TestLaunchMjsServesStaleBinaryAndUpdatesInBackground(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skipf("unsupported test arch %s", runtime.GOARCH)
	}
	tmp := t.TempDir()
	binName := "agy-ptc"
	if runtime.GOOS == "windows" {
		binName = "agy-ptc.exe"
	}
	dataDir := filepath.Join(tmp, "data")
	dataBinDir := filepath.Join(dataDir, "bin")
	if err := os.MkdirAll(dataBinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dataBin := filepath.Join(dataBinDir, binName)
	if out, err := exec.Command("go", "build", "-o", dataBin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}
	verPath := filepath.Join(dataBinDir, ".version")
	if err := os.WriteFile(verPath, []byte("0.0.0-stale\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	binBytes, err := os.ReadFile(dataBin)
	if err != nil {
		t.Fatal(err)
	}
	archiveName, archiveBytes, validSha := buildMockReleaseArchive(t, binBytes, binName)
	var manifest struct {
		Version string `json:"version"`
	}
	rawManifest, _ := os.ReadFile(filepath.Join("..", "..", "plugin", "plugin.json"))
	_ = json.Unmarshal(rawManifest, &manifest)

	release := make(chan struct{})
	archiveHits := make(chan struct{}, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/checksums.txt":
			_, _ = io.WriteString(w, validSha+"  "+archiveName+"\n")
		case "/" + archiveName:
			archiveHits <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	released := false
	defer func() {
		if !released {
			close(release)
		}
		srv.Close()
	}()

	launchScript, err := filepath.Abs(filepath.Join("..", "..", "plugin", "scripts", "launch.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(),
		"AGY_PTC_BIN=",
		"AGY_PTC_SKIP_LOCAL=1",
		"AGY_PTC_SKIP_PATH=1",
		"AGY_PTC_RELEASE_BASE_URL="+srv.URL,
		"PLUGIN_DATA="+dataDir,
	)

	// 1. SessionStart hook runs the stale binary instead of emitting an empty `{}`, without downloading.
	ws := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module example.com/ws\n"), 0o644)
	wsJSON, _ := json.Marshal(ws)
	hook := exec.Command(nodeBin, launchScript, "hook", "session-start")
	hook.Env = append(env, "AGY_PTC_DRY_RUN_HOOK=1")
	hook.Stdin = strings.NewReader(`{"cwd":` + string(wsJSON) + `}`)
	hookOut, err := hook.Output()
	if err != nil || !strings.Contains(string(hookOut), "workspace snapshot") {
		t.Fatalf("expected snapshot from stale binary, got err=%v out=%s", err, hookOut)
	}
	if len(archiveHits) != 0 {
		t.Fatal("hook must not download the release archive")
	}

	// 2. MCP is served by the stale binary while the background download is still blocked.
	cmd := exec.Command(nodeBin, launchScript, "mcp", "--data-dir", dataDir)
	cmd.Env = env
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
		for i := 0; i < 40; i++ {
			if err := os.RemoveAll(dataBinDir); err == nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	lines := lineChan(stdout)
	send := func(s string) {
		t.Helper()
		if _, err := io.WriteString(stdin, s+"\n"); err != nil {
			t.Fatalf("write stdin: %v", err)
		}
	}
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	if got := readLineWithin(t, lines, 10*time.Second); !strings.Contains(got, `"protocolVersion"`) {
		t.Fatalf("expected initialize served by stale binary, got %s", got)
	}
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	execCall := func(id string) {
		t.Helper()
		send(`{"jsonrpc":"2.0","id":` + id + `,"method":"tools/call","params":{"name":"exec","arguments":{"cwd":` + string(wsJSON) + `,"code":"return 40 + 2;"}}}`)
		if got := readLineWithin(t, lines, 15*time.Second); !strings.Contains(got, "42") {
			t.Fatalf("expected exec result 42 for id %s, got %s", id, got)
		}
	}
	execCall("2")
	select {
	case <-archiveHits:
	case <-time.After(10 * time.Second):
		t.Fatal("expected a background download of the plugin.json version")
	}

	// 3. Once the download lands, the version stamp is updated and the next call still succeeds (hot reload).
	close(release)
	released = true
	deadline := time.Now().Add(15 * time.Second)
	for {
		raw, _ := os.ReadFile(verPath)
		if strings.TrimSpace(string(raw)) == manifest.Version {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected .version to become %q, got %q", manifest.Version, raw)
		}
		time.Sleep(50 * time.Millisecond)
	}
	execCall("3")
}

func TestLaunchScriptSkipsDirectoryCollision(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	tmp := t.TempDir()
	binName := "agy-ptc"
	if runtime.GOOS == "windows" {
		binName = "agy-ptc.exe"
	}

	// Simulate `~/.gemini/config/plugins/agy-ptc/scripts/launch.mjs` where `path.resolve(__dirname, "..", "..", binName)`
	// resolves to the plugin root directory itself.
	pluginDir := filepath.Join(tmp, "plugins", binName)
	scriptsDir := filepath.Join(pluginDir, "scripts")
	if err := os.MkdirAll(scriptsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	launchSrc, err := os.ReadFile(filepath.Join("..", "..", "plugin", "scripts", "launch.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	copiedLaunch := filepath.Join(scriptsDir, "launch.mjs")
	if err := os.WriteFile(copiedLaunch, launchSrc, 0o644); err != nil {
		t.Fatal(err)
	}
	manifestSrc, err := os.ReadFile(filepath.Join("..", "..", "plugin", "plugin.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.json"), manifestSrc, 0o644); err != nil {
		t.Fatal(err)
	}

	// On POSIX, also place a non-executable file at scripts/agy-ptc to verify X_OK filtering.
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(filepath.Join(scriptsDir, binName), []byte("not executable\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Place a decoy directory named <binName> on PATH to ensure findOnPath skips directories too.
	fakePathDir := filepath.Join(tmp, "fake-path")
	if err := os.MkdirAll(filepath.Join(fakePathDir, binName), 0o755); err != nil {
		t.Fatal(err)
	}

	// Build real agy-ptc binary into ${PLUGIN_DATA}/bin/<binName> with matching .version stamp.
	dataDir := filepath.Join(tmp, "data")
	dataBinDir := filepath.Join(dataDir, "bin")
	if err := os.MkdirAll(dataBinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dataBin := filepath.Join(dataBinDir, binName)
	build := exec.Command("go", "build", "-o", dataBin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}
	var manifest struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(manifestSrc, &manifest); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataBinDir, ".version"), []byte(manifest.Version+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Run without AGY_PTC_SKIP_LOCAL and without AGY_PTC_BIN: must skip pluginDir and fake-path dir,
	// falling through to ${PLUGIN_DATA}/bin/<binName>.
	cmd := exec.Command(nodeBin, copiedLaunch, "--version", "--data-dir", dataDir)
	env := make([]string, 0, len(os.Environ())+3)
	for _, kv := range os.Environ() {
		k := strings.ToUpper(strings.SplitN(kv, "=", 2)[0])
		if k == "AGY_PTC_BIN" || k == "AGY_PTC_SKIP_LOCAL" || k == "AGY_PTC_SKIP_PATH" || k == "PLUGIN_DATA" || k == "PATH" {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"PATH="+fakePathDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"PLUGIN_DATA="+dataDir,
	)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("launch.mjs failed to skip directory collision: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "agy-ptc") {
		t.Fatalf("expected version output from dataDir binary, got: %s", out)
	}
}
