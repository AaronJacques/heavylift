package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
	"takt.now/takt/internal/gitship"
)

// secretCommandTimeout bounds a `$(...)` in a secret's value, so a locked
// password manager fails the lookup instead of hanging the submit.
var secretCommandTimeout = 60 * time.Second

// ResolveSecrets reads each secret on the submitter machine: from its env
// var, its file (falling back to the main checkout from a linked worktree),
// or its value expanded like a double-quoted shell string.
func ResolveSecrets(repoRoot string, srcs map[string]SecretSource) (map[string]string, error) {
	if len(srcs) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(srcs))
	for name, src := range srcs {
		switch {
		case src.FromFile != "":
			clean := filepath.Clean(src.FromFile)
			if filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") {
				return nil, fmt.Errorf("secret %q from_file must stay inside repo: %s", name, src.FromFile)
			}
			data, err := os.ReadFile(filepath.Join(repoRoot, clean))
			if err != nil && os.IsNotExist(err) {
				if mainRoot := MainWorktreeRoot(repoRoot); mainRoot != "" && mainRoot != repoRoot {
					data, err = os.ReadFile(filepath.Join(mainRoot, clean))
				}
			}
			if err != nil {
				return nil, fmt.Errorf("read secret %q from %s: %w", name, clean, err)
			}
			out[name] = strings.TrimSpace(string(data))
		case src.Value != "":
			val, err := expand(repoRoot, src.Value)
			if err != nil {
				return nil, fmt.Errorf("secret %q: %w", name, err)
			}
			if val == "" {
				return nil, fmt.Errorf("secret %q is empty after expanding its value (is the variable set?)", name)
			}
			out[name] = val
		default:
			envKey := src.FromEnv
			if envKey == "" {
				envKey = name
			}
			val, ok := os.LookupEnv(envKey)
			if !ok {
				return nil, fmt.Errorf("secret %q: environment variable %s is not set", name, envKey)
			}
			out[name] = val
		}
	}
	return out, nil
}

// SecretFile is a file that a takt.yml reads a secret from (from_file).
type SecretFile struct {
	Path  string // slash-separated, from the repository's top
	Name  string // the secret's
	Where string // the takt.yml
}

// SecretFiles are the files that cfg, or the takt.yml of another branch or
// worktree of repoRoot's clone, reads a secret from, whichever job gets it.
func SecretFiles(repoRoot string, cfg *Config) []SecretFile {
	var out []SecretFile
	add := func(name, file, where string) {
		file = filepath.ToSlash(filepath.Clean(filepath.FromSlash(file)))
		if !slices.ContainsFunc(out, func(s SecretFile) bool { return s.Path == file }) {
			out = append(out, SecretFile{file, name, where})
		}
	}
	for _, job := range append([]string{""}, cfg.JobNames()...) {
		secrets := cfg.SecretsFor(job)
		for _, name := range slices.Sorted(maps.Keys(secrets)) {
			if file := secrets[name].FromFile; file != "" {
				add(name, file, "takt.yml")
			}
		}
	}
	states, _, _ := gitship.States(repoRoot, "takt.yml")
	for _, st := range states {
		root, err := (&ymlParser{file: "takt.yml"}).top(st.Data)
		if err != nil {
			continue
		}
		from := func(secrets *yaml.Node) {
			eachPair(secrets, func(name string, src *yaml.Node) {
				eachPair(src, func(key string, file *yaml.Node) {
					if key == "from_file" && file.Kind == yaml.ScalarNode && file.Value != "" {
						add(name, file.Value, "the takt.yml of "+st.Where[0])
					}
				})
			})
		}
		eachPair(root, func(key string, v *yaml.Node) {
			switch key {
			case "secrets":
				from(v)
			case "jobs":
				eachPair(v, func(_ string, job *yaml.Node) {
					eachPair(job, func(key string, v *yaml.Node) {
						if key == "secrets" {
							from(v)
						}
					})
				})
			}
		})
	}
	return out
}

// eachPair calls fn with what the mapping n holds, if it is one.
func eachPair(n *yaml.Node, fn func(key string, v *yaml.Node)) {
	if n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	if n == nil || n.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		fn(n.Content[i].Value, n.Content[i+1])
	}
}

// expand evaluates v the way a .env file's double-quoted value is: $VAR,
// ${VAR} and $(command) expand, in repoRoot. A value with none of them is
// taken as it is. Errors never include the value or its output.
func expand(repoRoot, v string) (string, error) {
	if !strings.ContainsAny(v, "$`\\") {
		return v, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), secretCommandTimeout)
	defer cancel()
	// An assignment's status is its command substitution's, so set -e makes
	// a failing $(...) fail the lookup instead of giving an empty secret.
	cmd := exec.CommandContext(ctx, "sh", "-c", `set -e; takt_secret="`+v+`"; printf '%s' "$takt_secret"`)
	cmd.Dir = repoRoot
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("its value took over %s to expand (is a password manager locked?)", secretCommandTimeout)
		}
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 200 {
			msg = msg[:200]
		}
		if msg != "" {
			return "", fmt.Errorf("expanding its value failed (%v): %s", err, msg)
		}
		return "", fmt.Errorf("expanding its value failed (%v)", err)
	}
	return strings.TrimRight(stdout.String(), "\n"), nil
}

// MainWorktreeRoot returns the main repository root when repoRoot is a linked git worktree,
// so what git ignores there (secret files like config/master.key, data folders) is still found.
func MainWorktreeRoot(repoRoot string) string {
	cmd := exec.Command("git", "-C", repoRoot, "rev-parse", "--git-common-dir")
	cmd.Env = gitship.OwnEnv()
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	common := strings.TrimSpace(string(out))
	if common == "" {
		return ""
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(repoRoot, common)
	}
	common = filepath.Clean(common)
	if filepath.Base(common) == ".git" {
		return filepath.Dir(common)
	}
	return ""
}
