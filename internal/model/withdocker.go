package model

import (
	"slices"
	"time"
)

// DockerGoneAfter is how long a machine is online without its Docker, since
// it last had it, until Takt no longer counts on it there: it is gone, not
// going down with the machine or still starting. Otherwise Takt would wake
// the machine for container jobs again and again, for nothing.
const DockerGoneAfter = 5 * time.Minute

// DockerRetryAfter is how long after a machine was last up without its
// Docker Takt counts on it there once more: a PC's own WSL distro may take
// longer than DockerGoneAfter to come up, and nothing else would wake the
// PC again for the container job that waits for it.
const DockerRetryAfter = time.Hour

// dockerGoneStep is the most that one probe adds to that time: whether the
// machine was up all the while since the last one, nobody knows.
const dockerGoneStep = time.Minute

// WithDocker is what a machine could do with its Docker, its own or its
// Linux VM's, when it last had one. A machine that shuts down often loses
// Docker or WSL 2 a moment before its link, and its last probe then says it
// runs no containers, though it does whenever it is up.
type WithDocker struct {
	Docker    DockerEngine  `json:"docker"`
	Features  []string      `json:"features,omitempty"`   // those that went with it
	GPUs      []GPU         `json:"gpus,omitempty"`       // its cards, when jobs reached them through it
	OnlineFor time.Duration `json:"online_for,omitempty"` // how long it was online without it since (DockerGoneAfter)
}

// KeepWithDocker remembers in m, probed now, what cur, its record so far,
// could do with Docker, while m has none: with every feature that went in
// the same step, since a worker derives more from its Docker than names it.
func (m *Machine) KeepWithDocker(cur Machine, now time.Time) {
	m.WithDocker = nil
	switch {
	case m.Docker != nil:
	case cur.Docker != nil:
		w := &WithDocker{Docker: *cur.Docker}
		for _, f := range cur.Features {
			if m.HasFeature(f) {
				continue
			}
			w.Features = append(w.Features, f)
			if IsGPUCapability(f) {
				w.GPUs = cur.GPUs
			}
		}
		m.WithDocker = w
	case cur.WithDocker != nil:
		w := *cur.WithDocker
		if cur.Online && !cur.Asleep() {
			w.OnlineFor = min(DockerGoneAfter, w.OnlineFor+min(max(0, now.Sub(cur.LastProbeAt)), dockerGoneStep))
		}
		m.WithDocker = &w
	}
}

// DockerGone says whether m had its Docker once and Takt doesn't count on it
// there now, and from when on it does again.
func (m Machine) DockerGone(now time.Time) (gone bool, until time.Time) {
	if m.Docker != nil || m.WithDocker == nil || m.WithDocker.OnlineFor < DockerGoneAfter {
		return false, time.Time{}
	}
	until = m.LastProbeAt.Add(DockerRetryAfter)
	return now.Before(until), until
}

// LastWithDocker is m as it was when it last had Docker, or m itself when it
// has it, never had it, or someone turned its Linux VM off.
func (m Machine) LastWithDocker() Machine {
	w := m.WithDocker
	if w == nil || m.Docker != nil || m.OS != "linux" && !m.LinuxVMOn() {
		return m
	}
	docker := w.Docker
	m.Docker = &docker
	m.Features = slices.Clone(m.Features)
	for _, f := range w.Features {
		if !m.HasFeature(f) { // it may have come back without Docker
			m.Features = append(m.Features, f)
		}
	}
	if w.GPUs != nil {
		m.GPUs = w.GPUs
	}
	return m
}
