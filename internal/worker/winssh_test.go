//go:build !windows

package worker

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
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
)

var listsFiles = regexp.MustCompile(`^Get-ChildItem -LiteralPath 'C:\\w(.*)' -Recurse -Depth (\d+)( -File)? -Force `)

// winGuest is an SSH client to a stand-in for a Windows guest whose C:\w is
// dir: it answers the listing fetchWindowsArtifacts asks PowerShell for, and
// has this system's tar, bsdtar on a Mac as on Windows, pack from there.
func winGuest(t *testing.T, dir string) *ssh.Client {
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
