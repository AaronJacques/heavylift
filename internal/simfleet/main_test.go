//go:build !windows

package simfleet

import (
	"os"
	"testing"

	"takt.now/takt/internal/testhome"
)

func TestMain(m *testing.M) {
	if dir := os.Getenv(runnerEnv); dir != "" {
		actAsRunner(dir)
		return
	}
	dir, err := os.MkdirTemp("", "simhome")
	if err != nil {
		panic(err)
	}
	testhome.Use(dir)
	code := Main(m)
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
