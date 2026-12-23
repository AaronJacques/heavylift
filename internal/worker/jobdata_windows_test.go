package worker

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"takt.now/takt/internal/gitship"
)

// A native Windows job works on files of its own, each read and checked as it
// was copied, and they are gone when it ends.
func TestWindowsNativeDataIsVerifiedCopy(t *testing.T) {
	req, root := dataJob(t)
	req.With, req.RepoPath, req.Features = nil, "", []string{"windows"}
	req.Command = `type data\images\a.jpg && type data\images\sub\b.jpg && echo changed> data\images\a.jpg && attrib +r data\images\sub\b.jpg && echo result> data\result.txt`
	for range 2 {
		var out bytes.Buffer
		res := RunExec(context.Background(), req, &out)
		if res.ExitCode != 0 || res.InfraError != "" || !strings.Contains(out.String(), "one") || !strings.Contains(out.String(), "two") {
			t.Fatalf("%+v\n%s", res, &out)
		}
		if !strings.Contains(out.String(), "takt: data/images: copied for this job, every file verified (2 files") {
			t.Errorf("the log says\n%s", &out)
		}
	}
	checkout := gitship.JobRoot("", req.RepoID, req.JobID)
	left, err := os.ReadDir(filepath.Join(checkout, "data"))
	if err != nil || len(left) != 1 || left[0].Name() != "result.txt" {
		t.Errorf("in data there is %v (%v)", left, err)
	}
	use, err := dataStore(root).Use(req.Data[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	defer use.Release()
	if found, err := dataStore(root).Verify(context.Background(), use.Manifest); err != nil || found.Damaged != 0 {
		t.Errorf("the stored files: %+v %v", found, err)
	}
}
