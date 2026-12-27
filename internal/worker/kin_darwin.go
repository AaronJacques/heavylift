package worker

import "takt.now/takt/internal/darwinproc"

func systemBirths() ([]darwinproc.Birth, error) { return darwinproc.Births() }

// procEnv is the environment pid started with, nil when macOS won't say.
func procEnv(pid int) [][]byte { return darwinproc.Env(pid) }

// procPath is the program pid runs.
func procPath(pid int) string { return darwinproc.Path(pid) }
