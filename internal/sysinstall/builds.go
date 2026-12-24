package sysinstall

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
)

// The builds a coordinator serves its workers come from its release. One
// that runs a build of its own has none, so whoever installs it brings them
// along (Options.Builds, made by script/fleet-build).

// CheckBuilds says why dir can't be installed as the builds this takt's
// coordinator serves. It drops those of any other version when it starts,
// and its workers would be left without.
func CheckBuilds(dir string) error {
	_, err := buildsIn(dir)
	return err
}

// buildsIn are the names of the files to install from dir.
func buildsIn(dir string) ([]string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "VERSION"))
	if err != nil {
		return nil, fmt.Errorf("%s holds no builds for the fleet (script/fleet-build makes such a folder): %w", dir, err)
	}
	if v := strings.TrimSpace(string(raw)); v != model.BuildVersion {
		return nil, fmt.Errorf("the builds in %s are %s and this takt is %s: use the takt in that folder", dir, v, model.BuildVersion)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := []string{"VERSION"}
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasPrefix(e.Name(), "takt-") {
			names = append(names, e.Name())
		}
	}
	if len(names) == 1 {
		return nil, fmt.Errorf("%s holds no builds, only their version", dir)
	}
	return names, nil
}

// replaceBuilds puts the builds in src where sys's coordinator serves them
// from, in place of all it has, owned by uid:gid. They are copied beside it
// first. stop then stops the coordinator, which would serve the new builds
// as the old version; the caller starts it again, on an error too. The old
// builds stay then. note says what couldn't be tidied up.
func replaceBuilds(sys paths.System, src string, uid, gid int, stop func()) (note string, err error) {
	names, err := buildsIn(src)
	if err != nil {
		return "", err
	}
	dst := filepath.Join(sys.Home, "builds")
	staged, old := dst+".new", dst+".old"
	for _, d := range []string{staged, old} { // what an install cut short left
		if err := os.RemoveAll(d); err != nil {
			return "", err
		}
	}
	defer os.RemoveAll(staged)
	if err := os.Mkdir(staged, 0o755); err != nil {
		return "", err
	}
	for _, name := range names {
		mode := os.FileMode(0o755)
		if name == "VERSION" {
			mode = 0o664
		}
		if err := copyFile(filepath.Join(src, name), filepath.Join(staged, name), mode); err != nil {
			return "", err
		}
	}
	if err := chownTree(staged, uid, gid); err != nil {
		return "", err
	}
	if err := os.Chmod(staged, 0o2775); err != nil {
		return "", err
	}
	stop()
	if err := os.Rename(dst, old); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err := os.Rename(staged, dst); err != nil {
		_ = os.Rename(old, dst)
		return "", err
	}
	if err := os.RemoveAll(old); err != nil {
		note = fmt.Sprintf("the builds served before are still in %s: %v", old, err)
	}
	return note, nil
}
