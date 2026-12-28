//go:build !windows

package worker

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode/utf16"

	"golang.org/x/crypto/ssh"

	"takt.now/takt/internal/paths"
)

var listsFiles = regexp.MustCompile(`^Get-ChildItem -LiteralPath 'C:\\w(.*)' -Recurse -Depth (\d+)( -File)? -Force `)

// winGuest is an SSH client to a stand-in for a Windows guest whose C:\w is
// dir: it answers the listing fetchWindowsArtifacts asks PowerShell for, and
// has this system's tar, bsdtar on a Mac as on Windows, pack from there. With
// cut, the connection breaks after that many bytes of the pack.
func winGuest(t *testing.T, dir string, cut ...int64) *ssh.Client {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	run := func(command string, ch ssh.Channel) error {
		if i := strings.Index(command, "-EncodedCommand "); i >= 0 {
			raw, err := base64.StdEncoding.DecodeString(command[i+len("-EncodedCommand "):])
			if err != nil {
				return err
			}
			u := make([]uint16, len(raw)/2)
			for i := range u {
				u[i] = binary.LittleEndian.Uint16(raw[2*i:])
			}
			for _, line := range strings.Split(string(utf16.Decode(u)), "\n") {
				m := listsFiles.FindStringSubmatch(line)
				if m == nil {
					continue
				}
				from := filepath.Join(dir, strings.ReplaceAll(m[1], `\`, "/"))
				depth, _ := strconv.Atoi(m[2])
				_ = filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
					if err != nil || p == from {
						return nil
					}
					rel, _ := filepath.Rel(from, p)
					if m[3] == "" || !d.IsDir() {
						in, _ := filepath.Rel(dir, p)
						fmt.Fprintf(ch, "C:\\w\\%s\r\n", strings.ReplaceAll(in, "/", `\`))
					}
					if d.IsDir() && strings.Count(rel, "/") >= depth {
						return fs.SkipDir
					}
					return nil
				})
			}
			return nil
		}
		tar, ok := strings.CutPrefix(command, `cd /d C:\w && tar `)
		if !ok {
			return fmt.Errorf("the guest doesn't know %q", command)
		}
		cmd := exec.Command("tar", strings.Fields(tar)...)
		cmd.Env = append(os.Environ(), "COPYFILE_DISABLE=1") // no ._ files from a Mac's
		cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = dir, ch, ch, ch.Stderr()
		if len(cut) > 0 {
			cmd.Stdout = nil
			pack, err := cmd.Output()
			_, _ = ch.Write(pack[:min(cut[0], int64(len(pack)))])
			return errors.Join(err, errors.New("the connection broke"))
		}
		return cmd.Run()
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	near, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	far, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		cfg := &ssh.ServerConfig{NoClientAuth: true}
		cfg.AddHostKey(signer)
		_, chans, reqs, err := ssh.NewServerConn(far, cfg)
		if err != nil {
			return
		}
		go ssh.DiscardRequests(reqs)
		for nc := range chans {
			ch, asks, err := nc.Accept()
			if err != nil {
				return
			}
			go func() {
				for ask := range asks {
					_ = ask.Reply(ask.Type == "exec", nil)
					if ask.Type != "exec" {
						continue
					}
					var p struct{ Command string }
					_ = ssh.Unmarshal(ask.Payload, &p)
					var status uint32
					if err := run(p.Command, ch); err != nil {
						_, _ = io.WriteString(ch.Stderr(), err.Error())
						status = 1
					}
					_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
					ch.Close()
				}
			}()
		}
	}()
	c, chans, reqs, err := ssh.NewClientConn(near, "guest", &ssh.ClientConfig{HostKeyCallback: ssh.InsecureIgnoreHostKey()})
	if err != nil {
		t.Fatal(err)
	}
	cl := ssh.NewClient(c, chans, reqs)
	t.Cleanup(func() { cl.Close() })
	return cl
}

// A job in a Windows VM that its host reaches over SSH brought back only the
// files a pattern named itself, and no folder.
func TestWindowsVMArtifactsTakeFolders(t *testing.T) {
	w := t.TempDir()
	files := map[string]string{"out/m.txt": "m", "out/tb/train/events.1": "e", "out/with space/x.txt": "x", "other/n.txt": "n"}
	writeTree(t, w, files)
	if err := os.MkdirAll(filepath.Join(w, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	cl := winGuest(t, w)
	for patterns, want := range map[string][]string{
		"out/m.txt":           {"out/m.txt"},
		"out/tb/":             {"out/tb/train/events.1"},
		"out/with space":      {"out/with space/x.txt"},
		"out/**":              {"out/m.txt", "out/tb/train/events.1", "out/with space/x.txt"},
		"o*/tb|other/*|empty": {"out/tb/train/events.1", "other/n.txt"},
		"empty|out/none":      nil,
	} {
		checkout := t.TempDir()
		if _, err := fetchWindowsArtifacts(context.Background(), cl, strings.Split(patterns, "|"), checkout); err != nil {
			t.Fatalf("%s: %v", patterns, err)
		}
		got, wanted := map[string]string{}, map[string]string{}
		_ = filepath.WalkDir(checkout, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				rel, _ := filepath.Rel(checkout, p)
				b, _ := os.ReadFile(p)
				got[filepath.ToSlash(rel)] = string(b)
			}
			return nil
		})
		for _, n := range want {
			wanted[n] = files[n]
		}
		if !maps.Equal(got, wanted) {
			t.Errorf("%s brings %q, want %q", patterns, got, wanted)
		}
	}
}

// A connection that broke while the artifacts came out of a Windows VM left the
// file it broke in, which came back as if it were whole, with the repository's
// own files in place of those that never came. Only the log said why.
func TestWindowsVMArtifactsThatBrokeOffAreNone(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	const id = "20991231-000000-0000a1a1"
	guest, checkout := t.TempDir(), filepath.Join(paths.CacheDir(), "worktrees", "r1", id)
	writeTree(t, guest, map[string]string{"out/big.bin": strings.Repeat("x", 100_000)})
	writeTree(t, checkout, map[string]string{"out/old.txt": "the repository's"})
	run := JobRuntimeDir(id, 0)
	if err := os.MkdirAll(run, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(run) })
	var log, out bytes.Buffer
	req := ExecRequest{JobID: id, RepoID: "r1", Artifacts: []string{"out"}}
	bringWindowsArtifacts(context.Background(), winGuest(t, guest, 40_000), req, checkout, &log)
	if st, err := os.Stat(filepath.Join(checkout, "out", "big.bin")); err == nil {
		t.Errorf("%d bytes of the file are left", st.Size())
	}
	if !strings.Contains(log.String(), "couldn't copy the artifacts out of the Windows VM: out/big.bin: ") {
		t.Errorf("the log says %q", log.String())
	}
	if err := collectArtifacts("r1", id, "", req.Artifacts, &out); !errors.Is(err, errNotPacked) || !strings.Contains(err.Error(), "out/big.bin") || out.Len() > 0 {
		t.Errorf("%d bytes came back: %v", out.Len(), err)
	}
}
