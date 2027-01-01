package protocol

import (
	"fmt"
	"strings"
	"testing"
)

func TestValidateSocketPath(t *testing.T) {
	tests := []struct {
		name      string
		goos      string
		path      string
		wantLimit int
		wantErr   bool
	}{
		{name: "linux fits", goos: "linux", path: strings.Repeat("a", 107)},
		{name: "linux needs room for NUL", goos: "linux", path: strings.Repeat("a", 108), wantLimit: linuxUnixSocketPathLimit, wantErr: true},
		{name: "linux over limit", goos: "linux", path: strings.Repeat("a", 109), wantLimit: linuxUnixSocketPathLimit, wantErr: true},
		{name: "darwin fits", goos: "darwin", path: strings.Repeat("a", 103)},
		{name: "darwin needs room for NUL", goos: "darwin", path: strings.Repeat("a", 104), wantLimit: darwinUnixSocketPathLimit, wantErr: true},
		{name: "length is bytes not runes", goos: "linux", path: strings.Repeat("é", 54), wantLimit: linuxUnixSocketPathLimit, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateSocketPath(tt.path, tt.goos)
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("validateSocketPath() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("validateSocketPath() = nil, want an error")
			}
			for _, want := range []string{
				fmt.Sprintf("%d bytes", len(tt.path)),
				fmt.Sprintf("%d bytes", tt.wantLimit),
				"--socket",
				"HARNESS_SOCKET",
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}
