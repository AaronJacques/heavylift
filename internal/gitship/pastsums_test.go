package gitship

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"os/exec"
	"strings"
	"testing"
)

// Contents of commits come by their sum, only those of a size asked for, and
// whatever ref or reflog has the commit.
func TestPastSums(t *testing.T) {
	dir, git, put := excludeRepo(t, map[string]string{"a.txt": "first"})
	sum := func(s string) string {
		h := sha256.Sum256([]byte(s))
		return hex.EncodeToString(h[:])
	}
	big := strings.Repeat("0123456789", 20_000) // more than a read's buffer
	put("a.txt", "tagged")
	put("big", big)
	put("none.json", "{}\n\n\n\n")
	git("add", "-A")
	git("commit", "-qm", "tagged")
	git("tag", "kept")
	git("reset", "-q", "--hard", "HEAD~1")
	git("reflog", "expire", "--expire=now", "--all")
	put("a.txt", "undone")
	git("commit", "-qam", "undone")
	git("reset", "-q", "--hard", "HEAD~1")

	past, err := EveryContent(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := PastSums(dir, past, func(n int64) bool { return n == 6 || n == int64(len(big)) })
	want := map[string]string{sum("tagged"): "a.txt", sum("undone"): "a.txt", sum(big): "big"}
	if err != nil || !maps.Equal(got, want) {
		t.Errorf("got %v %v\nwant %v", got, err, want)
	}

	empty := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", empty).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if past, err := EveryContent(empty); err != nil || len(past) > 0 {
		t.Errorf("without a commit: %v %v", past, err)
	}
}
