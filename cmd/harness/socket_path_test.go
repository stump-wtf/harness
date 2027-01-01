package main

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestOverlongSocketPathErrorsNameLimitAndRemedy(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a binary; skipped under -short")
	}
	bin := buildHarnessBinary(t)
	env, _ := isolatedEnv(t)
	socket := filepath.Join(shortSockDir(t), strings.Repeat("a", 100))
	limit := 104
	if runtime.GOOS == "linux" {
		limit = 108
	}

	for _, tt := range []struct {
		name string
		args []string
	}{
		{name: "daemon", args: []string{"daemon", "run"}},
		{name: "doctor", args: []string{"doctor", "--json"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, code := runCLI(t, bin, append(env, "HARNESS_SOCKET="+socket), tt.args...)
			if code == 0 {
				t.Fatalf("command succeeded with an overlong socket path:\n%s", out)
			}
			for _, want := range []string{
				fmt.Sprintf("%d bytes", len(socket)),
				fmt.Sprintf("%d bytes", limit),
				"--socket",
				"HARNESS_SOCKET",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("output does not contain %q:\n%s", want, out)
				}
			}
			if strings.Contains(out, "bind: invalid argument") {
				t.Errorf("output still contains the opaque bind error:\n%s", out)
			}
		})
	}
}
