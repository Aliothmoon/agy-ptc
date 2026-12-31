package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func buildTestCLI(t *testing.T, dst string) string {
	t.Helper()
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(dst), ".exe") {
		dst += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", dst, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}
	return dst
}

func TestSmokeTestMCPSucceedsWithStrictWorkspace(t *testing.T) {
	builtBin := buildTestCLI(t, filepath.Join(t.TempDir(), "agy-ptc"))

	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWd) })

	pluginDir, err := filepath.Abs(filepath.Join("..", "..", "plugin"))
	if err != nil {
		t.Fatal(err)
	}

	// Run from an unrelated directory to ensure strict mode never anchors to caller CWD.
	callerWd := t.TempDir()
	if err := os.Chdir(callerWd); err != nil {
		t.Fatal(err)
	}

	t.Run("AGY_PTC_STRICT_WORKSPACE", func(t *testing.T) {
		t.Setenv("AGY_PTC_STRICT_WORKSPACE", "1")
		t.Setenv("MCPLEX_STRICT_WORKSPACE", "")
		if err := smokeTestMCP(builtBin); err != nil {
			t.Fatalf("smokeTestMCP failed with AGY_PTC_STRICT_WORKSPACE=1: %v", err)
		}
	})

	t.Run("MCPLEX_STRICT_WORKSPACE", func(t *testing.T) {
		t.Setenv("AGY_PTC_STRICT_WORKSPACE", "")
		t.Setenv("MCPLEX_STRICT_WORKSPACE", "1")
		if err := smokeTestMCP(builtBin); err != nil {
			t.Fatalf("smokeTestMCP failed with MCPLEX_STRICT_WORKSPACE=1: %v", err)
		}
	})

	t.Run("doctor-cli-strict-workspace", func(t *testing.T) {
		cmd := exec.Command(builtBin, "doctor", "--plugin-dir", pluginDir)
		cmd.Dir = callerWd
		cmd.Env = append(os.Environ(),
			"AGY_PTC_STRICT_WORKSPACE=1",
			"MCPLEX_STRICT_WORKSPACE=1",
			"PATH=",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("agy-ptc doctor failed under strict workspace: %v\n%s", err, out)
		}
		text := string(out)
		if !strings.Contains(text, "MCP + PTC VM: OK") || !strings.Contains(text, "SessionStart: OK") {
			t.Fatalf("unexpected doctor output:\n%s", text)
		}
	})
}

func TestRemoveUserCLIBinaryHandling(t *testing.T) {
	t.Run("missing-file-silent", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		removeUserCLIBinary(filepath.Join(t.TempDir(), "agy-ptc"), &stdout, &stderr)
		if stdout.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("expected silent no-op, got stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
	})

	t.Run("removable-file", func(t *testing.T) {
		pathBin := filepath.Join(t.TempDir(), "agy-ptc")
		if err := os.WriteFile(pathBin, []byte("bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		removeUserCLIBinary(pathBin, &stdout, &stderr)
		if _, err := os.Stat(pathBin); !os.IsNotExist(err) {
			t.Fatalf("expected binary to be deleted, stat err=%v", err)
		}
		if !strings.Contains(stdout.String(), "Removed CLI binary "+pathBin) {
			t.Fatalf("unexpected stdout: %q", stdout.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("unexpected stderr: %q", stderr.String())
		}
	})

	t.Run("non-removable-warns-stderr", func(t *testing.T) {
		// Non-empty directory triggers a non-ErrNotExist error from os.Remove across all platforms.
		pathBin := filepath.Join(t.TempDir(), "agy-ptc")
		if err := os.MkdirAll(filepath.Join(pathBin, "nested"), 0o755); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		removeUserCLIBinary(pathBin, &stdout, &stderr)
		if !strings.Contains(stderr.String(), "warning:") || !strings.Contains(stderr.String(), pathBin) || !strings.Contains(stderr.String(), "manually") {
			t.Fatalf("expected manual removal warning on stderr, got stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
	})

	t.Run("windows-self-uninstall-purge", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("Windows running executable lock behavior")
		}
		fakeGobin := t.TempDir()
		selfBin := buildTestCLI(t, filepath.Join(fakeGobin, "agy-ptc.exe"))
		home := t.TempDir()

		cmd := exec.Command(selfBin, "uninstall", "--purge")
		cmd.Env = []string{
			"HOME=" + home,
			"USERPROFILE=" + home,
			"GOBIN=" + fakeGobin,
			"PATH=",
			"SYSTEMROOT=" + os.Getenv("SYSTEMROOT"),
			"WINDIR=" + os.Getenv("WINDIR"),
			"TEMP=" + os.Getenv("TEMP"),
			"TMP=" + os.Getenv("TMP"),
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("self uninstall --purge failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
		}
		if _, err := os.Stat(selfBin); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be moved aside after self uninstall --purge, stat err=%v", selfBin, err)
		}
		entries, err := os.ReadDir(fakeGobin)
		if err != nil {
			t.Fatal(err)
		}
		movedName := ""
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "agy-ptc.exe.") && strings.HasSuffix(e.Name(), ".old") {
				movedName = e.Name()
				break
			}
		}
		if movedName == "" {
			t.Fatalf("expected moved-aside .old binary in %s, entries=%v", fakeGobin, entries)
		}
		if !strings.Contains(stderr.String(), "warning:") || !strings.Contains(stderr.String(), movedName) {
			t.Fatalf("expected stderr warning referencing %s, got stderr=%q", movedName, stderr.String())
		}
	})
}

func TestSameCleanPath(t *testing.T) {
	base := t.TempDir()
	if !sameCleanPath(filepath.Join(base, "a", "..", "plugin"), filepath.Join(base, "plugin")) {
		t.Fatal("expected equivalent clean paths to match")
	}
	if !sameCleanPath("", "") {
		t.Fatal("expected empty paths to match")
	}
	if sameCleanPath("", base) {
		t.Fatal("expected empty and non-empty paths not to match")
	}

	upper := filepath.Join(base, "PluginDir")
	lower := filepath.Join(base, "plugindir")
	got := sameCleanPath(upper, lower)
	if runtime.GOOS == "windows" {
		if !got {
			t.Fatalf("expected case-insensitive match on Windows for %q vs %q", upper, lower)
		}
		if vol := filepath.VolumeName(base); len(vol) == 2 {
			altDrive := strings.ToLower(vol) + base[len(vol):]
			upperDrive := strings.ToUpper(vol) + base[len(vol):]
			if !sameCleanPath(altDrive, upperDrive) {
				t.Fatalf("expected drive-letter case-insensitive match on Windows for %q vs %q", altDrive, upperDrive)
			}
		}
	} else if got {
		t.Fatalf("expected case-sensitive mismatch on %s for %q vs %q", runtime.GOOS, upper, lower)
	}
}

func TestValidatePluginStrictTimeout(t *testing.T) {
	srcDir := t.TempDir()
	srcFile := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(srcFile, []byte("package main\nimport \"time\"\nfunc main() { time.Sleep(30 * time.Second) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeAgy := filepath.Join(srcDir, "fake-agy")
	if runtime.GOOS == "windows" {
		fakeAgy += ".exe"
	}
	buildCmd := exec.Command("go", "build", "-o", fakeAgy, srcFile)
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake-agy failed: %v\n%s", err, out)
	}

	start := time.Now()
	err := validatePluginStrict(fakeAgy, t.TempDir(), 200*time.Millisecond)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error from validatePluginStrict")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timed out error, got: %v", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("validatePluginStrict took too long to cancel: %s", elapsed)
	}
}
