package hook

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"takt.now/takt/internal/config"
)

// The mark covers every key of takt.yml, a new one too, except those that only
// say which commands the hook moves, and the project's other jobs.
func TestTheMarkCoversWhatDecidesARun(t *testing.T) {
	fill := func(v reflect.Value) {
		switch v.Kind() {
		case reflect.String:
			v.SetString("x")
		case reflect.Int:
			v.SetInt(7)
		case reflect.Bool:
			v.SetBool(true)
		case reflect.Slice:
			v.Set(reflect.Append(v, reflect.Zero(v.Type().Elem())))
		case reflect.Map:
			v.Set(reflect.MakeMap(v.Type()))
			v.SetMapIndex(reflect.ValueOf("x"), reflect.Zero(v.Type().Elem()))
		case reflect.Struct: // its first field stands for it
			if v.Field(0).Kind() != reflect.String {
				t.Fatalf("%s: say here how it changes", v.Type())
			}
			v.Field(0).SetString("x")
		default:
			t.Fatalf("%s: say here how it changes", v.Type())
		}
	}
	free := map[string]bool{"Move": true, "Local": true, "Hook": true, "Warnings": true}
	base := func() *config.Config {
		return &config.Config{Jobs: map[string]config.Job{"e2e": {Name: "e2e", Run: "a"}}}
	}
	want := markOf(base(), "e2e")
	if len(want) != 40 {
		t.Fatalf("mark %q", want)
	}
	for i := range reflect.TypeFor[config.Config]().NumField() {
		f := reflect.TypeFor[config.Config]().Field(i)
		cfg := base()
		if f.Name == "Jobs" {
			cfg.Jobs["other"] = config.Job{Name: "other", Run: "b"}
		} else {
			fill(reflect.ValueOf(cfg).Elem().Field(i))
		}
		if same := markOf(cfg, "e2e") == want; same != (free[f.Name] || f.Name == "Jobs") {
			t.Errorf("%s changed, and the mark is the same: %v", f.Name, same)
		}
	}
	for i := range reflect.TypeFor[config.Job]().NumField() {
		f := reflect.TypeFor[config.Job]().Field(i)
		cfg, j := base(), config.Job{Name: "e2e", Run: "a"}
		if f.Name == "Run" || f.Name == "Name" {
			reflect.ValueOf(&j).Elem().Field(i).SetString("b")
		} else {
			fill(reflect.ValueOf(&j).Elem().Field(i))
		}
		cfg.Jobs["e2e"] = j
		if same := markOf(cfg, "e2e") == want; same != free[f.Name] {
			t.Errorf("jobs.e2e's %s changed, and the mark is the same: %v", f.Name, same)
		}
	}
}

// A folder of with that is a link counts as where it leads.
func TestTheMarkFollowsLinks(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"a", "b"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "lib")
	mark := func(with string) string {
		return markOf(&config.Config{With: []string{with}, Jobs: map[string]config.Job{"e2e": {Run: "a"}}}, "e2e")
	}
	if err := os.Symlink("a", link); err != nil {
		t.Skip(err)
	}
	first := mark(link)
	if first != mark(filepath.Join(dir, "a")) {
		t.Error("the same folder by another name")
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("b", link); err != nil {
		t.Fatal(err)
	}
	if mark(link) == first {
		t.Error("another folder under the same name")
	}
}

// The agent names the real folder to the hook, and the shell keeps the link it
// came by, or the letters it was typed in. The mark was another one for each
// name, with image: Dockerfile, so no job ever started.
func TestTheMarkIsTheSameForEveryNameOfAFolder(t *testing.T) {
	top, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	yml := "image: docker/Dockerfile\nwith: ../private\njobs:\n  e2e: { run: npm test, with: ../lib, move: npm test }\n"
	files := map[string]string{}
	for _, at := range []string{"Work/", "Other/"} {
		files[at+"webapp/takt.yml"], files[at+"webapp/docker/Dockerfile"], files[at+"webapp/docker/b"] = yml, "FROM alpine\n", "FROM alpine\n"
		files[at+"private/x"], files[at+"lib/x"] = "", ""
	}
	writeFiles(t, top, files)
	mark := func(dir string) string {
		t.Helper()
		dir = filepath.Join(top, dir)
		cfg, root, err := config.FindAndLoad(dir)
		if err != nil {
			t.Fatal(err)
		}
		_, m, ok := jobAt(cfg, root, dir, "e2e")
		if !ok {
			t.Fatalf("%s: no job", dir)
		}
		return m
	}
	want := mark("Work/webapp")
	if err := os.Symlink("Work", filepath.Join(top, "code")); err != nil {
		t.Skip(err)
	}
	names := []string{"code/webapp"}
	if _, err := os.Stat(filepath.Join(top, "work", "WebApp")); err == nil { // macOS and Windows
		names = append(names, "work/webapp", "Work/WebApp", "WORK/WEBAPP", "Code/WebApp")
	} else {
		t.Log("case counts here")
	}
	for _, name := range names {
		if got := mark(name); got != want {
			t.Errorf("%s: the same folder has another mark", name)
		}
	}
	// The same takt.yml with other folders beside it is no such name.
	if mark("Other/webapp") == want {
		t.Error("another project, another private folder: the same mark")
	}
	// Nor is another Dockerfile, or another folder, behind the same name.
	retarget := func(name, to string) {
		t.Helper()
		p := filepath.Join(top, "Work", name)
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(to, p); err != nil {
			t.Fatal(err)
		}
	}
	retarget("webapp/docker/Dockerfile", "b")
	b := mark("Work/webapp")
	if b == want || b != mark("code/webapp") {
		t.Error("the Dockerfile leads to another one now")
	}
	retarget("private", "../Other/private")
	if other := mark("Work/webapp"); other == b || other != mark("code/webapp") {
		t.Error("the folder leads to another one now")
	}
}
