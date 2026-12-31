package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLaunchMjsConcurrentColdStartDownloadsOnceAndLeavesNoLeftovers(t *testing.T) {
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

	var archiveHits atomic.Int64
	var checksumHits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/checksums.txt":
			checksumHits.Add(1)
			_, _ = io.WriteString(w, validSha+"  "+archiveName+"\n")
		case "/" + archiveName:
			archiveHits.Add(1)
			// Hold the download slightly so all 4 processes genuinely contend on .bootstrap.lock.
			time.Sleep(200 * time.Millisecond)
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	launchScript, err := filepath.Abs(filepath.Join("..", "..", "plugin", "scripts", "launch.mjs"))
	if err != nil {
		t.Fatal(err)
	}

	dataDir := filepath.Join(tmp, "shared-data")
	binDir := filepath.Join(dataDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-seed a stale lock belonging to a dead PID to verify automatic stale-lock reclamation too.
	staleLock := filepath.Join(binDir, ".bootstrap.lock")
	if err := os.WriteFile(staleLock, []byte(`{"pid":99999999,"ts":1,"token":"stale-test"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	wsDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wsJSON, _ := json.Marshal(wsDir)

	const workers = 4
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	startGate := make(chan struct{})

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate

			cmd := exec.Command(nodeBin, launchScript, "mcp", "--data-dir", dataDir)
			cmd.Env = append(os.Environ(),
				"AGY_PTC_BIN=",
				"AGY_PTC_SKIP_LOCAL=1",
				"AGY_PTC_SKIP_PATH=1",
				"AGY_PTC_RELEASE_BASE_URL="+srv.URL,
				"PLUGIN_DATA="+dataDir,
			)
			var stderrBuf bytes.Buffer
			cmd.Stderr = &stderrBuf
			stdin, err := cmd.StdinPipe()
			if err != nil {
				errCh <- err
				return
			}
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				errCh <- err
				return
			}
			if err := cmd.Start(); err != nil {
				errCh <- err
				return
			}

			lines := lineChan(stdout)
			cleanup := func() {
				_ = stdin.Close()
				_ = cmd.Wait()
			}

			_, _ = io.WriteString(stdin, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`+"\n")
			select {
			case line, ok := <-lines:
				if !ok || !strings.Contains(line, `"protocolVersion"`) {
					cleanup()
					errCh <- &testWorkerErr{idx: idx, msg: "bad init response: " + line + " stderr=" + stderrBuf.String()}
					return
				}
			case <-time.After(25 * time.Second):
				_ = cmd.Process.Kill()
				cleanup()
				errCh <- &testWorkerErr{idx: idx, msg: "timed out waiting for initialize; stderr=" + stderrBuf.String()}
				return
			}

			_, _ = io.WriteString(stdin, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
			_, _ = io.WriteString(stdin, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"exec","arguments":{"cwd":`+string(wsJSON)+`,"code":"return 40 + 2;"}}}`+"\n")
			select {
			case line, ok := <-lines:
				if !ok || !strings.Contains(line, "42") {
					cleanup()
					errCh <- &testWorkerErr{idx: idx, msg: "bad exec response: " + line + " stderr=" + stderrBuf.String()}
					return
				}
			case <-time.After(25 * time.Second):
				_ = cmd.Process.Kill()
				cleanup()
				errCh <- &testWorkerErr{idx: idx, msg: "timed out waiting for exec; stderr=" + stderrBuf.String()}
				return
			}

			cleanup()
		}(i)
	}

	close(startGate)
	wg.Wait()
	close(errCh)

	for wErr := range errCh {
		t.Errorf("concurrent cold-start worker failed: %v", wErr)
	}

	if got := archiveHits.Load(); got != 1 {
		t.Fatalf("expected exactly 1 archive download across %d concurrent cold starts, got %d (checksums=%d)", workers, got, checksumHits.Load())
	}

	// Ensure Windows releases executable handles before TempDir cleanup.
	defer func() {
		for i := 0; i < 40; i++ {
			if err := os.RemoveAll(binDir); err == nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()

	entries, err := os.ReadDir(binDir)
	if err != nil {
		t.Fatalf("readdir %s: %v", binDir, err)
	}
	var names []string
	for _, e := range entries {
		name := e.Name()
		names = append(names, name)
		if strings.HasSuffix(name, ".old") || strings.Contains(name, ".tmp-") || strings.HasPrefix(name, ".bootstrap.lock") {
			t.Fatalf("unexpected bootstrap leftover file in %s: %q (all=%v)", binDir, name, names)
		}
	}
}

type testWorkerErr struct {
	idx int
	msg string
}

func (e *testWorkerErr) Error() string {
	return "worker#" + string(rune('0'+e.idx)) + ": " + e.msg
}

func TestLaunchMjsSwapRollbackAndTransientRetry(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	launchScript, err := filepath.Abs(filepath.Join("..", "..", "plugin", "scripts", "launch.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()

	script := `
import assert from 'node:assert/strict';
import { existsSync, readdirSync, readFileSync, renameSync, unlinkSync, writeFileSync } from 'node:fs';
import path from 'node:path';
import { pathToFileURL } from 'node:url';

const [launchPath, workDir] = process.argv.slice(1);
const mod = await import(pathToFileURL(launchPath).href);

// Case 1: rename(tmpFile, dstBin) fails permanently after retries -> oldBackup MUST roll back to dstBin.
{
  const dir = path.join(workDir, 'rollback');
  const { mkdirSync } = await import('node:fs');
  mkdirSync(dir, { recursive: true });
  const dst = path.join(dir, 'agy-ptc');
  const tmpFile = path.join(dir, '.agy-ptc.tmp-1');
  writeFileSync(dst, 'working-v1');
  writeFileSync(tmpFile, 'new-v2');

  let tmpRenameAttempts = 0;
  let unlinkedBackup = false;
  await assert.rejects(
    mod.swapBinarySafely(tmpFile, dst, {
      attempts: 3,
      baseDelayMs: 5,
      rename(from, to) {
        if (from === tmpFile && to === dst) {
          tmpRenameAttempts++;
          const e = new Error('simulated EPERM on new binary');
          e.code = 'EPERM';
          throw e;
        }
        return renameSync(from, to);
      },
      unlink(p) {
        if (p.endsWith('.old')) unlinkedBackup = true;
        return unlinkSync(p);
      },
    }),
    /simulated EPERM/,
  );

  assert.equal(tmpRenameAttempts, 3, 'should retry transient EPERM before rolling back');
  assert.equal(unlinkedBackup, false, 'must never unlink oldBackup before new binary rename succeeds');
  assert.equal(readFileSync(dst, 'utf8'), 'working-v1', 'working binary must be rolled back intact');
  const leftovers = readdirSync(dir).filter(n => n.endsWith('.old'));
  assert.deepEqual(leftovers, [], 'rollback must leave no .old backup behind');
}

// Case 2: transient EPERM on first 2 attempts then success -> unlinks oldBackup ONLY AFTER swap succeeds.
{
  const dir = path.join(workDir, 'retry-ok');
  const { mkdirSync } = await import('node:fs');
  mkdirSync(dir, { recursive: true });
  const dst = path.join(dir, 'agy-ptc');
  const tmpFile = path.join(dir, '.agy-ptc.tmp-2');
  writeFileSync(dst, 'working-v1');
  writeFileSync(tmpFile, 'new-v2');

  const events = [];
  let failCount = 0;
  await mod.swapBinarySafely(tmpFile, dst, {
    attempts: 4,
    baseDelayMs: 5,
    rename(from, to) {
      if (from === tmpFile && to === dst && failCount < 2) {
        failCount++;
        const e = new Error('transient EBUSY');
        e.code = 'EBUSY';
        throw e;
      }
      if (from === tmpFile && to === dst) events.push('swap-ok');
      return renameSync(from, to);
    },
    unlink(p) {
      if (p.endsWith('.old')) events.push('unlink-old');
      return unlinkSync(p);
    },
  });

  assert.equal(readFileSync(dst, 'utf8'), 'new-v2');
  assert.equal(existsSync(tmpFile), false);
  assert.deepEqual(events, ['swap-ok', 'unlink-old']);
  assert.deepEqual(readdirSync(dir).filter(n => n.endsWith('.old')), []);
}

console.log('SWAP_OK');
`
	out, runErr := exec.Command(nodeBin, "--input-type=module", "-e", script, launchScript, tmp).CombinedOutput()
	if runErr != nil || !strings.Contains(string(out), "SWAP_OK") {
		t.Fatalf("swap rollback/retry check failed: err=%v\n%s", runErr, out)
	}
}

func TestLaunchMjsProcErrorFailsPendingFrames(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	tmp := t.TempDir()
	binName := "agy-ptc"
	if runtime.GOOS == "windows" {
		binName = "agy-ptc.exe"
	}
	testBin := filepath.Join(tmp, binName)
	if out, bErr := exec.Command("go", "build", "-o", testBin, ".").CombinedOutput(); bErr != nil {
		t.Fatalf("go build failed: %v\n%s", bErr, out)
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
		for i := 0; i < 30; i++ {
			if err := os.RemoveAll(tmp); err == nil {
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

	// 1. Initialize + round-trip tools/list so notifications/initialized is guaranteed processed
	// and worker is idle before we swap testBin out from under it.
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	if got := readLineWithin(t, lines, 10*time.Second); !strings.Contains(got, `"protocolVersion"`) {
		t.Fatalf("expected initialize response, got %s", got)
	}
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	if got := readLineWithin(t, lines, 10*time.Second); !strings.Contains(got, `"id":2`) {
		t.Fatalf("expected tools/list response before hot-reload error test, got %s", got)
	}

	// 2. Replace testBin with an unspawnable file that still satisfies isExecutableFile(),
	// forcing maybeHotReloadIdleWorker() -> startWorker(true) -> pendingFrames.push(...) -> proc.on("error").
	prevBin := filepath.Join(tmp, binName+".prev")
	if err := os.Rename(testBin, prevBin); err != nil {
		t.Fatalf("rename running bin aside: %v", err)
	}
	var badContent []byte
	if runtime.GOOS == "windows" {
		// Invalid PE header triggers CreateProcessW ERROR_BAD_EXE_FORMAT -> Node spawn 'error' event (no GUI dialog).
		badContent = []byte("not-a-valid-pe-executable")
	} else {
		// Missing shebang interpreter passes X_OK check and causes execve ENOENT -> Node spawn 'error' event.
		badContent = []byte("#!/nonexistent/agy-ptc-test-interpreter\n")
	}
	if err := os.WriteFile(testBin, badContent, 0o755); err != nil {
		t.Fatalf("write unspawnable bin: %v", err)
	}
	future := time.Now().Add(5 * time.Second)
	_ = os.Chtimes(testBin, future, future)

	// 3. Send a tools/call; it must NOT be dropped silently when spawn errors out.
	wsJSON, _ := json.Marshal(tmp)
	send(`{"jsonrpc":"2.0","id":99,"method":"tools/call","params":{"name":"exec","arguments":{"cwd":` + string(wsJSON) + `,"code":"return 1;"}}}`)

	got := readLineWithin(t, lines, 10*time.Second)
	if !strings.Contains(got, `"id":99`) || !strings.Contains(got, "PTC worker spawn error") || !strings.Contains(got, `"isError":true`) {
		t.Fatalf("expected queued pendingFrame id=99 to receive spawn error response, got: %s", got)
	}
}

func TestLaunchMjsResolveDataDirFallbackAcrossPluginDataDirs(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	launchScript, err := filepath.Abs(filepath.Join("..", "..", "plugin", "scripts", "launch.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	fakeHome := t.TempDir()
	binName := "agy-ptc"
	if runtime.GOOS == "windows" {
		binName = "agy-ptc.exe"
	}
	desktopDataDir := filepath.Join(fakeHome, ".gemini", "antigravity", "plugin_data", "agy-ptc")
	desktopBin := filepath.Join(desktopDataDir, "bin", binName)
	if err := os.MkdirAll(filepath.Dir(desktopBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(desktopBin, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Also create empty antigravity-cli dir to ensure a dir with an actual binary wins over an empty dir.
	cliDataDir := filepath.Join(fakeHome, ".gemini", "antigravity-cli", "plugin_data", "agy-ptc")
	if err := os.MkdirAll(cliDataDir, 0o755); err != nil {
		t.Fatal(err)
	}

	script := `
import { pathToFileURL } from 'node:url';
const mod = await import(pathToFileURL(process.argv[1]).href);
console.log(mod.resolveDataDir([]));
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script, launchScript)
	env := make([]string, 0, len(os.Environ())+3)
	for _, kv := range os.Environ() {
		k := strings.ToUpper(strings.SplitN(kv, "=", 2)[0])
		if k == "PLUGIN_DATA" || k == "HOME" || k == "USERPROFILE" {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "HOME="+fakeHome, "USERPROFILE="+fakeHome)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("resolveDataDir test failed: %v\n%s", err, out)
	}
	got := filepath.Clean(strings.TrimSpace(string(out)))
	if got != filepath.Clean(desktopDataDir) {
		t.Fatalf("expected resolveDataDir to pick desktop dir with binary %q, got %q", desktopDataDir, got)
	}
}

func TestSidecarPanelDynamicBinaryResolutionLogsClearAndLimitGuard(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	serverMjs, err := filepath.Abs(filepath.Join("..", "..", "plugin", "sidecars", "ptc_panel", "server.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	uiMjs, err := filepath.Abs(filepath.Join("..", "..", "plugin", "sidecars", "ptc_panel", "ui.mjs"))
	if err != nil {
		t.Fatal(err)
	}

	tmp := t.TempDir()
	pluginRoot := filepath.Join(tmp, "plugin-root")
	dataDir := filepath.Join(tmp, "plugin-data")
	binName := "agy-ptc"
	if runtime.GOOS == "windows" {
		binName = "agy-ptc.exe"
	}
	// Create a decoy directory collision at <pluginRoot>/scripts/<binName> to verify isExecutableFile ignores dirs.
	if err := os.MkdirAll(filepath.Join(pluginRoot, "scripts", binName), 0o755); err != nil {
		t.Fatal(err)
	}
	logsDir := filepath.Join(dataDir, "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var execLog strings.Builder
	for i := 1; i <= 75; i++ {
		execLog.WriteString(`{"id":"run_` + string(rune('a'+(i%26))) + `_` + string(rune('0'+(i/10))) + string(rune('0'+(i%10))) + `","timestamp":"2026-12-28T10:00:00Z","status":"ok","durationMs":10,"hostOps":2}` + "\n")
	}
	for _, f := range []string{"executions.jsonl", "errors.jsonl", "events.jsonl", "executions.jsonl.1", "errors.jsonl.1", "events.jsonl.1"} {
		content := `{"id":"e1","timestamp":"2026-12-28T10:00:00Z"}` + "\n"
		if f == "executions.jsonl" {
			content = execLog.String()
		}
		if err := os.WriteFile(filepath.Join(logsDir, f), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	script := `
import assert from 'node:assert/strict';
import { existsSync, mkdirSync, readdirSync, readFileSync, statSync, writeFileSync } from 'node:fs';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import vm from 'node:vm';

const [serverPath, uiPath, dataDir, binName] = process.argv.slice(1);
const mod = await import(pathToFileURL(serverPath).href);
const uiMod = await import(pathToFileURL(uiPath).href);

// Verify ui.mjs inline script compiles cleanly and guards refreshLogs() with try/catch.
const html = uiMod.buildUiHtml();
const scriptMatch = /<script>([\s\S]*?)<\/script>/.exec(html);
assert.ok(scriptMatch, 'missing inline script in ui.mjs');
new vm.Script(scriptMatch[1]);
assert.match(scriptMatch[1], /async function refreshLogs\(\)\s*\{\s*try\s*\{/, 'refreshLogs must wrap body in try/catch');

const routes = new Map();
const fakeApp = {
  page() {},
  api(routePath, handler, method = 'GET') {
    routes.set(method.toUpperCase() + ' ' + routePath, handler);
  },
};
mod.registerSidecarRoutes(fakeApp);

// 1. Before bootstrap: directory collision ignored, binExists is false.
const ovBefore = routes.get('GET /api/overview')();
assert.equal(ovBefore.env.binExists, false, 'binExists should be false before binary is bootstrapped');
assert.equal(ovBefore.env.binPath, binName, 'binPath should fall back to bare binName before bootstrap');

// 2. Create ${PLUGIN_DATA}/bin/<binName> dynamically WITHOUT restarting sidecar -> binExists transitions to true!
const dataBin = path.join(dataDir, 'bin', binName);
mkdirSync(path.dirname(dataBin), { recursive: true });
writeFileSync(dataBin, '#!/bin/sh\necho ok\n', { mode: 0o755 });

const ovAfter = routes.get('GET /api/overview')();
assert.equal(ovAfter.env.binExists, true, 'binExists must transition to true dynamically without sidecar restart');
assert.equal(ovAfter.env.binPath, dataBin, 'binPath must resolve newly bootstrapped binary dynamically');

// 2b. Verify PATH binary resolution reports binExists: true accurately when dataDir/bin is absent.
{
  const pathDir = path.join(dataDir, 'fake-path');
  mkdirSync(pathDir, { recursive: true });
  const pathBin = path.join(pathDir, binName);
  writeFileSync(pathBin, '#!/bin/sh\necho ok\n', { mode: 0o755 });
  const prevPath = process.env.PATH || process.env.Path || '';
  const prevSkipPath = process.env.AGY_PTC_SKIP_PATH;
  const prevPluginData = process.env.PLUGIN_DATA;
  const emptyData = path.join(dataDir, 'empty-data');
  mkdirSync(emptyData, { recursive: true });
  try {
    process.env.PLUGIN_DATA = emptyData;
    process.env.AGY_PTC_SKIP_PATH = '0';
    process.env.PATH = pathDir + path.delimiter + prevPath;
    const ovPath = routes.get('GET /api/overview')();
    assert.equal(ovPath.env.binExists, true, 'binExists must be true when binary is found on PATH');
    assert.equal(ovPath.env.binPath, pathBin, 'binPath must resolve full executable path from PATH');
  } finally {
    process.env.PLUGIN_DATA = prevPluginData;
    process.env.AGY_PTC_SKIP_PATH = prevSkipPath;
    process.env.PATH = prevPath;
  }
}

// 3. ?limit=abc and ?limit=Infinity must NOT return uncapped entries (must default to 50).
// Total is 76 (75 in executions.jsonl + 1 backfilled from executions.jsonl.1).
const logsAbc = routes.get('GET /api/logs')(null, { url: '/api/logs?limit=abc' });
assert.equal(logsAbc.total, 76);
assert.equal(logsAbc.entries.length, 50, '?limit=abc must stay capped at default 50');

const logsInf = routes.get('GET /api/logs')(null, { url: '/api/logs?limit=Infinity' });
assert.equal(logsInf.entries.length, 50, '?limit=Infinity must stay capped at default 50');

const logs5 = routes.get('GET /api/logs')(null, { url: '/api/logs?limit=5' });
assert.equal(logs5.entries.length, 5);

// 4. POST /api/policy writes atomically without leaving temp files behind.
const polRes = routes.get('POST /api/policy')({
  allowNonWorkspaceAccess: false,
  permissions: { deny: ['write_file(secrets/)'], ask: [], allow: ['command(git)'] },
});
assert.equal(polRes.ok, true);
assert.equal(JSON.parse(readFileSync(polRes.policyFile, 'utf8')).allowNonWorkspaceAccess, false);
assert.deepEqual(readdirSync(dataDir).filter(n => n.includes('.tmp-')), []);

// 5. POST /api/logs/clear clears executions.jsonl, errors.jsonl, AND events.jsonl, and unlinks .1 rotated files.
const clearRes = routes.get('POST /api/logs/clear')();
assert.equal(clearRes.ok, true);
const logsDir = path.join(dataDir, 'logs');
for (const active of ['executions.jsonl', 'errors.jsonl', 'events.jsonl']) {
  assert.equal(statSync(path.join(logsDir, active)).size, 0, active + ' must be truncated to 0 bytes');
}
for (const rotated of ['executions.jsonl.1', 'errors.jsonl.1', 'events.jsonl.1']) {
  assert.equal(existsSync(path.join(logsDir, rotated)), false, rotated + ' must be unlinked');
}

// 6. POST /api/logs/clear must not crash when a log entry fails to truncate (e.g. locked file or directory collision).
{
  const blockedDir = path.join(dataDir, 'blocked-data');
  const blockedLogs = path.join(blockedDir, 'logs');
  mkdirSync(path.join(blockedLogs, 'events.jsonl'), { recursive: true });
  writeFileSync(path.join(blockedLogs, 'executions.jsonl'), '{"id":"x"}\n', 'utf8');
  const prevPluginData = process.env.PLUGIN_DATA;
  try {
    process.env.PLUGIN_DATA = blockedDir;
    const res = routes.get('POST /api/logs/clear')();
    assert.equal(res.ok, true, 'clear must survive per-file errors without throwing');
    assert.equal(statSync(path.join(blockedLogs, 'executions.jsonl')).size, 0, 'other log files must still be cleared');
    assert.ok(Array.isArray(res.warnings) && res.warnings.length >= 1, 'failed file should be reported in warnings');
  } finally {
    process.env.PLUGIN_DATA = prevPluginData;
  }
}

console.log('PANEL_OK');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script, serverMjs, uiMjs, dataDir, binName)
	env := make([]string, 0, len(os.Environ())+5)
	for _, kv := range os.Environ() {
		k := strings.ToUpper(strings.SplitN(kv, "=", 2)[0])
		if k == "AGY_PTC_BIN" || k == "PLUGIN_DATA" || k == "PLUGIN_ROOT" || k == "AGY_PTC_SKIP_PATH" || k == "AGY_PTC_SKIP_LOCAL" {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"PLUGIN_ROOT="+pluginRoot,
		"PLUGIN_DATA="+dataDir,
		"AGY_PTC_SKIP_PATH=1",
	)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "PANEL_OK") {
		t.Fatalf("sidecar panel hardening check failed: err=%v\n%s", err, out)
	}
}

func TestLaunchMjsBootstrapLockUnunlinkableStaleTimesOut(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	launchScript, err := filepath.Abs(filepath.Join("..", "..", "plugin", "scripts", "launch.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	// A directory at .bootstrap.lock cannot be unlinked via unlinkSync: acquireBootstrapLock must hit waitMs
	// cleanly rather than spinning forever on reclaim failure.
	lockDir := filepath.Join(binDir, ".bootstrap.lock")
	if err := os.Mkdir(lockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(lockDir, past, past)

	script := `
import { pathToFileURL } from 'node:url';
const [launchPath, binDir] = process.argv.slice(1);
const mod = await import(pathToFileURL(launchPath).href);
const started = Date.now();
try {
  await mod.acquireBootstrapLock(binDir, { staleMs: 1000, waitMs: 250 });
  console.error('unexpectedly acquired lock');
  process.exit(2);
} catch (err) {
  console.log(JSON.stringify({ msg: err.message, code: err.code || '', elapsedMs: Date.now() - started }));
}
`
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, nodeBin, "--input-type=module", "-e", script, launchScript, binDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("acquireBootstrapLock did not return cleanly (possible spin loop): err=%v\n%s", err, out)
	}
	var res struct {
		Msg       string `json:"msg"`
		Code      string `json:"code"`
		ElapsedMs int    `json:"elapsedMs"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &res); err != nil {
		t.Fatalf("unmarshal failed: %v\nraw: %s", err, out)
	}
	if res.ElapsedMs > 3000 {
		t.Fatalf("expected quick timeout/error, took %dms: %+v", res.ElapsedMs, res)
	}
}
