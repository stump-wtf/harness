package redact

import (
	"strings"
	"testing"
)

func TestURL(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"empty", "", ""},
		{"user and token", "https://user:token@gitea.stump.rocks/stump.wtf/harness.git", "https://gitea.stump.rocks/stump.wtf/harness.git"},
		{"token alone", "https://ghp_x@github.com/org/repo.git", "https://github.com/org/repo.git"},
		{"two @ in userinfo", "https://a@b@host/x", "https://host/x"},
		{"bad escape in userinfo", "https://u:a%zb@host/x", "https://host/x"},
		{"ssh scheme", "ssh://git@github.com/org/repo.git", "ssh://github.com/org/repo.git"},
		{"scp-like", "git@github.com:org/repo.git", "github.com:org/repo.git"},
		{"scp-like with token", "user:token@github.com:org/repo.git", "github.com:org/repo.git"},
		{"query keeps its @", "https://host/x?redirect=a@b", "https://host/x?redirect=a@b"},
		{"fragment keeps its @", "https://host/x#a@b", "https://host/x#a@b"},
		{"no credentials", "https://gitea.stump.rocks/stump.wtf/harness.git", "https://gitea.stump.rocks/stump.wtf/harness.git"},
		{"local path", "/srv/repos/foo", "/srv/repos/foo"},
		{"local path with @ after a slash", "/srv/foo@2/repo", "/srv/foo@2/repo"},
		{"relative path", "../repos/foo@2", "../repos/foo@2"},
		{"file URL", "file:///srv/foo@bar", "file:///srv/foo@bar"},
		{"file URL with host", "file://host/srv/x", "file://host/srv/x"},
		{"whitespace", "  https://u:t@h/x\n", "https://h/x"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := URL(c.in); got != c.want {
				t.Fatalf("URL(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

// The property the requirement states, over shapes the table does not
// enumerate: whatever stands before the "@" of the authority is gone.
func TestURLDropsEveryUserinfo(t *testing.T) {
	secrets := []string{"user", "token", "ghp_x", "a@b", "u:a%zb", "x:y:z", `quo"te`}
	shapes := []struct{ head, tail string }{
		{"https://", "@host/x"},
		{"ssh://", "@host/x"},
		{"http://", "@host"},
		{"", "@host:path/repo.git"},
		{"", "@host/path/repo.git"},
	}
	for _, sh := range shapes {
		for _, s := range secrets {
			in := sh.head + s + sh.tail
			if got := URL(in); strings.Contains(got, s) {
				t.Errorf("URL(%q) = %q, which still carries %q", in, got, s)
			}
		}
	}
}
