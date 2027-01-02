package buildinfo

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// pinnedGitleaks is the version the shared secret-scan gate pins (GITLEAKS_VERSION
// in stump.wtf/ci's versions.env). A local `make scan` running a different
// gitleaks scans with different rules: 8.30's generic-api-key rule flags test
// fixtures older releases let through, which is how the local gate failed on a
// clean main while CI stayed green (issue #1057). Bumping it here mirrors the
// fleet pin; the test fails until both move together.
const pinnedGitleaks = "8.30.1"

func runMake(t *testing.T, root string, env []string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("make", append([]string{"-C", root}, args...)...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// envWithout returns the current environment without the named keys, so a
// caller's own GITLEAKS_* or RUNNER_OS cannot make a case pass by accident.
func envWithout(keys ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		dropped := false
		for _, k := range keys {
			if strings.HasPrefix(kv, k+"=") {
				dropped = true
				break
			}
		}
		if !dropped {
			env = append(env, kv)
		}
	}
	return env
}

// fakeGitleaks writes a stand-in binary that reports FAKE_VERSION for `version`
// and records the arguments of anything else in FAKE_LOG.
func fakeGitleaks(t *testing.T) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	bin = filepath.Join(dir, "gitleaks")
	log = filepath.Join(dir, "args")
	script := `#!/bin/sh
if [ "$1" = version ]; then printf '%s\n' "$FAKE_VERSION"; exit 0; fi
printf '%s\n' "$*" >> "$FAKE_LOG"
exit 0
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

func TestScanPinsTheSharedGitleaksVersion(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make not available")
	}
	root := filepath.Join("..", "..")
	out, err := runMake(t, root, envWithout("GITLEAKS_VERSION", "GITLEAKS_BIN", "RUNNER_OS"), "-n", "scan")
	if err != nil {
		t.Fatalf("make -n scan: %v\n%s", err, out)
	}
	m := regexp.MustCompile(`want="([^"]+)"`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("make -n scan does not carry the pinned version:\n%s", out)
	}
	if m[1] != pinnedGitleaks {
		t.Errorf("make scan pins gitleaks %q, want %q (stump.wtf/ci versions.env GITLEAKS_VERSION)", m[1], pinnedGitleaks)
	}
}

func TestScanRefusesAnUnpinnedGitleaks(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make not available")
	}
	root := filepath.Join("..", "..")
	bin, log := fakeGitleaks(t)

	t.Run("matching version scans history with the repo ignore file", func(t *testing.T) {
		env := append(envWithout("RUNNER_OS"),
			"GITLEAKS_BIN="+bin,
			"FAKE_VERSION="+pinnedGitleaks,
			"FAKE_LOG="+log,
		)
		out, err := runMake(t, root, env, "scan")
		if err != nil {
			t.Fatalf("make scan with the pinned version failed: %v\n%s", err, out)
		}
		args, err := os.ReadFile(log)
		if err != nil {
			t.Fatalf("gitleaks was not invoked: %v", err)
		}
		for _, want := range []string{
			"git . --no-banner --verbose --redact",
			"--gitleaks-ignore-path .gitleaksignore",
		} {
			if !strings.Contains(string(args), want) {
				t.Errorf("gitleaks args %q do not contain %q", args, want)
			}
		}
	})

	t.Run("a leading v in the pin is accepted", func(t *testing.T) {
		env := append(envWithout("RUNNER_OS"),
			"GITLEAKS_BIN="+bin,
			"FAKE_VERSION=v"+pinnedGitleaks,
			"FAKE_LOG="+log,
		)
		if out, err := runMake(t, root, env, "scan"); err != nil {
			t.Fatalf("make scan rejected the pinned version with a leading v: %v\n%s", err, out)
		}
	})

	t.Run("a different version fails naming both", func(t *testing.T) {
		env := append(envWithout("RUNNER_OS"),
			"GITLEAKS_BIN="+bin,
			"FAKE_VERSION=8.29.0",
			"FAKE_LOG="+log,
		)
		out, err := runMake(t, root, env, "scan")
		if err == nil {
			t.Fatalf("make scan passed with an unpinned gitleaks:\n%s", out)
		}
		for _, want := range []string{"8.29.0", "pins " + pinnedGitleaks} {
			if !strings.Contains(out, want) {
				t.Errorf("mismatch message does not name %q:\n%s", want, out)
			}
		}
	})

	t.Run("a missing binary fails locally", func(t *testing.T) {
		env := append(envWithout("RUNNER_OS", "GITLEAKS_BIN"),
			"GITLEAKS_BIN="+filepath.Join(t.TempDir(), "nope"),
		)
		out, err := runMake(t, root, env, "scan")
		if err == nil {
			t.Fatalf("make scan passed without gitleaks locally:\n%s", out)
		}
		if !strings.Contains(out, "Install gitleaks v"+pinnedGitleaks) {
			t.Errorf("install hint does not name the pinned version:\n%s", out)
		}
	})
}
