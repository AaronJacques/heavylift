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
