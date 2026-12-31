package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// launchEnv is the current environment without proxy, plugin and PATH settings, plus extra.
func launchEnv(extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		k := strings.ToUpper(strings.SplitN(kv, "=", 2)[0])
		switch k {
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "NODE_USE_ENV_PROXY", "NODE_OPTIONS",
			"PLUGIN_DATA", "PLUGIN_ROOT", "PATH":
			continue
		}
		if strings.HasPrefix(k, "AGY_PTC_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, extra...)
}

func TestLaunchMjsDownloadsThroughProxyWithDirectFallback(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not installed")
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "proxied "+r.URL.Host)
	}))
	defer proxy.Close()
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "direct")
	}))
	defer direct.Close()

	launchScript, err := filepath.Abs(filepath.Join("..", "..", "plugin", "scripts", "launch.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	script := `
import assert from 'node:assert/strict';
import { pathToFileURL } from 'node:url';
const { fetchBufferWithTimeout, isOlderVersion, proxyConfigured } = await import(pathToFileURL(process.argv[1]).href);
for (const [a, b, want] of [
  ['0.8.0', '0.9.7', true], ['0.9.7', '0.9.7', false], ['0.10.0', '0.9.7', false], ['v0.9.6', '0.9.7', true],
  ['0.9.7-rc1', '0.9.7', true], ['', '0.9.7', true], ['0.9.7', '', false],
]) assert.equal(isOlderVersion(a, b), want, a + ' < ' + b);
assert.equal(proxyConfigured('https://x/', {}), false);
assert.equal(proxyConfigured('https://x/', { HTTP_PROXY: 'p' }), false);
assert.equal(proxyConfigured('https://x/', { HTTPS_PROXY: 'p' }), true);
assert.equal(proxyConfigured('https://x/', { all_proxy: 'p' }), true);
console.log((await fetchBufferWithTimeout(process.argv[2], 15000)).toString());
`
	path := "PATH=" + os.Getenv("PATH")
	for name, tc := range map[string]struct{ proxy, url, want string }{
		"proxy":               {proxy.URL, "http://probe.invalid/f", "proxied probe.invalid"},
		"dead proxy":          {"http://127.0.0.1:1", direct.URL, "direct"},
		"no proxy configured": {"", direct.URL, "direct"},
	} {
		cmd := exec.Command(nodeBin, "--input-type=module", "-e", script, launchScript, tc.url)
		cmd.Env = launchEnv(path, "http_proxy="+tc.proxy)
		out, err := cmd.CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != tc.want {
			t.Errorf("%s: err=%v out=%s", name, err, out)
		}
	}
}

// An older binary on PATH must keep serving while the plugin.json version is fetched, then give way to it.
func TestLaunchMjsOlderPathBinaryIsReplacedInBackground(t *testing.T) {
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
	pathDir := filepath.Join(tmp, "path")
	pathBin := filepath.Join(pathDir, binName)
	if out, err := exec.Command("go", "build", "-o", pathBin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}
	binBytes, err := os.ReadFile(pathBin)
	if err != nil {
		t.Fatal(err)
	}
	archiveName, archiveBytes, sha := buildMockReleaseArchive(t, binBytes, binName)
	launchSrc, err := os.ReadFile(filepath.Join("..", "..", "plugin", "scripts", "launch.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	current := strings.Split(strings.TrimPrefix(archiveName, "agy-ptc_"), "_")[0]

	for _, tc := range []struct {
		name, manifest string
		wantDownload   bool
	}{
		{"older", "99.0.0", true},
		{"same", current, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(tmp, tc.name)
			launch := filepath.Join(root, "plugin", "scripts", "launch.mjs")
			if err := os.MkdirAll(filepath.Dir(launch), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(launch, launchSrc, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "plugin", "plugin.json"), []byte(`{"version":"`+tc.manifest+`"}`), 0o644); err != nil {
				t.Fatal(err)
			}
			asset := strings.Replace(archiveName, current, tc.manifest, 1)
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				switch r.URL.Path {
				case "/checksums.txt":
					_, _ = io.WriteString(w, sha+"  "+asset+"\n")
				case "/" + asset:
					_, _ = w.Write(archiveBytes)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			dataDir := filepath.Join(root, "data")
			cmd := exec.Command(nodeBin, launch, "mcp", "--data-dir", dataDir)
			cmd.Env = launchEnv("PATH="+pathDir+string(os.PathListSeparator)+os.Getenv("PATH"), "AGY_PTC_RELEASE_BASE_URL="+srv.URL)
			stdin, _ := cmd.StdinPipe()
			stdout, _ := cmd.StdoutPipe()
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = stdin.Close()
				_ = cmd.Wait()
				time.Sleep(200 * time.Millisecond) // let Windows release the worker image before TempDir cleanup
			}()
			lines := lineChan(stdout)
			call := func(msg, want string) {
				t.Helper()
				if _, err := io.WriteString(stdin, msg+"\n"); err != nil {
					t.Fatal(err)
				}
				if got := readLineWithin(t, lines, 15*time.Second); !strings.Contains(got, want) {
					t.Fatalf("want %q, got %s", want, got)
				}
			}
			call(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`, `"protocolVersion"`)
			_, _ = io.WriteString(stdin, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
			ping := func(id string) {
				t.Helper()
				call(`{"jsonrpc":"2.0","id":`+id+`,"method":"ping"}`, `"id":`+id)
			}
			ping("2")

			stamp := filepath.Join(dataDir, "bin", ".version")
			if !tc.wantDownload {
				time.Sleep(500 * time.Millisecond)
				ping("3")
				if n := hits.Load(); n != 0 {
					t.Fatalf("same version must not download, got %d requests", n)
				}
				return
			}
			deadline := time.Now().Add(20 * time.Second)
			for {
				raw, _ := os.ReadFile(stamp)
				if strings.TrimSpace(string(raw)) == tc.manifest {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("PLUGIN_DATA was not updated to %s (stamp %q)", tc.manifest, raw)
				}
				time.Sleep(50 * time.Millisecond)
			}
			if _, err := os.Stat(filepath.Join(dataDir, "bin", binName)); err != nil {
				t.Fatal(err)
			}
			ping("3") // served after the hot swap to the PLUGIN_DATA binary
		})
	}
}
