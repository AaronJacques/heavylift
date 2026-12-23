package model

import "slices"

// WithDocker is what a machine could do with its Docker, its own or its
// Linux VM's, when it last had one. A machine that shuts down often loses
// Docker or WSL 2 a moment before its link, and its last probe then says it
// runs no containers, though it does whenever it is up.
type WithDocker struct {
	Docker   DockerEngine `json:"docker"`
	Features []string     `json:"features,omitempty"` // those that went with it
	GPUs     []GPU        `json:"gpus,omitempty"`     // its cards, when jobs reached them through it
}

// KeepWithDocker remembers in m, just probed, what cur, its record so far,
// could do with Docker, while m has none.
func (m *Machine) KeepWithDocker(cur Machine) {
	m.WithDocker = nil
	switch {
	case m.Docker != nil:
	case cur.Docker == nil:
		m.WithDocker = cur.WithDocker
	default:
		w := &WithDocker{Docker: *cur.Docker}
		for _, f := range cur.Features {
			gpu := IsGPUCapability(f)
			if m.HasFeature(f) || !gpu && !slices.Contains([]string{"docker", "linux-vm", "linux"}, f) {
				continue
			}
			w.Features = append(w.Features, f)
			if gpu {
				w.GPUs = cur.GPUs
			}
		}
		m.WithDocker = w
	}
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
	m.Features = append(slices.Clone(m.Features), w.Features...)
	if w.GPUs != nil {
		m.GPUs = w.GPUs
	}
	return m
}
