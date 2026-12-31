package inside

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukaszkli/stackden/internal/config"
)

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// labels are those of a container that Compose has made.
func labels(name, dir string, files, envFiles string) map[string]string {
	return map[string]string{labelProject: name, labelProject + ".working_dir": dir, labelProject + ".config_files": files, labelProject + ".environment_file": envFiles}
}

func TestOpenStacks(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	shop, store := filepath.Join(root, "shop"), filepath.Join(root, "store")
	data := filepath.Join(root, "data")
	host := filepath.Join(data, "containers", "abc", "hostconfig.json")
	write(t, filepath.Join(shop, "compose.yaml"), "services: {}")
	write(t, filepath.Join(store, "compose.yaml"), "services: {}")
	fresh := func() { write(t, host, `{"RestartPolicy":{"Name":"always"}}`) }
	stopped := func() bool {
		raw, _ := os.ReadFile(host)
		return strings.Contains(string(raw), `"Name":"no"`)
	}
	open := func(dir string) *stacks {
		t.Helper()
		s, err := openStacks(data, dir)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	fresh()
	s := open(shop)
	up := labels("shop", shop, filepath.Join(shop, "compose.yaml"), "")
	if !s.note(up, "") || s.note(up, "") {
		t.Error("a stack has to be noted once")
	}
	if err := s.save(data); err != nil {
		t.Fatal(err)
	}
	if s = open(shop); stopped() || len(s.Used) != 1 || len(s.Earlier) != 0 {
		t.Errorf("a normal start changes the data: %+v", s)
	}

	// The project was moved, and there it gets the old name.
	s = open(store)
	if !stopped() || len(s.Used) != 0 || len(s.Earlier) != 1 || s.Earlier[0].Name != "shop" || !s.Earlier[0].Usual {
		t.Errorf("after a move: %+v", s)
	}
	s.note(labels("shop", store, filepath.Join(store, "compose.yaml"), ""), "")
	if err := s.save(data); err != nil {
		t.Fatal(err)
	}
	fresh()
	if s = open(shop); !stopped() || len(s.Earlier) != 1 || s.Earlier[0].Name != "shop" || !s.Earlier[0].Usual {
		t.Errorf("after a second move: %+v", s)
	}

	fresh()
	if err := os.RemoveAll(shop); err != nil {
		t.Fatal(err)
	}
	if open(shop); !stopped() {
		t.Error("containers start although the project directory is gone")
	}
}

func TestEarlierName(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	dir := filepath.Join(root, "login")
	for _, name := range []string{"compose.yaml", "test.yaml", "tools/compose.yaml"} {
		write(t, filepath.Join(dir, name), "services: {}")
	}
	write(t, filepath.Join(dir, "named.yaml"), "name: fixed")
	write(t, filepath.Join(dir, ".env.dev"), "COMPOSE_PROJECT_NAME=eshop")
	write(t, filepath.Join(dir, ".env.mine"), "COMPOSE_PROJECT_NAME=mine")
	usual := stack{Name: "shop", Usual: true, Dir: ".", Files: []string{"compose.yaml"}}
	eshop := stack{Name: "eshop", Dir: ".", Files: []string{"compose.yaml"}, EnvFiles: []string{".env.dev"}}
	custom := stack{Name: "custom", Dir: ".", Files: []string{"compose.yaml"}}
	tools := stack{Name: "tools", Usual: true, Dir: "tools", Files: []string{"tools/compose.yaml"}}
	for _, c := range []struct {
		name, args, given string
		earlier           []stack
		want              string
	}{
		{"nothing is known", "up", "", nil, ""},
		{"only a guess", "up", "shop", nil, "shop"},
		{"a guess for another stack", "-f tools/compose.yaml up", "shop", nil, ""},
		{"a guess against --env-file", "--env-file .env.dev up", "shop", nil, ""},
		{"moved", "up", "", []stack{usual}, "shop"},
		{"another file of the project", "-f test.yaml up", "", []stack{usual}, "shop"},
		{"the data knows better than the guess", "up", "wrong", []stack{usual}, "shop"},
		{"-p was used last", "up", "", []stack{usual, custom}, "shop"},
		{"always with a name of its own", "up", "", []stack{custom}, "custom"},
		{"and now with another file", "-f test.yaml up", "", []stack{custom}, ""},
		{"-p", "-p x up", "shop", []stack{usual}, ""},
		{"a name in the file", "-f named.yaml up", "shop", []stack{usual}, ""},
		{"the same --env-file", "--env-file .env.dev up", "shop", []stack{eshop}, ""},
		{"a new --env-file", "--env-file .env.mine up", "shop", []stack{eshop, usual}, ""},
		{"a stack in a folder", "-f tools/compose.yaml up", "", []stack{usual, tools}, ""},
	} {
		s, ok := config.FindStack(strings.Fields(c.args), dir, func(string) string { return "" })
		if !ok {
			t.Fatalf("%s: no stack", c.name)
		}
		if got := earlierName(s, dir, c.given, c.earlier); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	// This copy has its own idea of the name, but the data was made with another one.
	write(t, filepath.Join(dir, ".env"), "COMPOSE_PROJECT_NAME=mine")
	s, _ := config.FindStack([]string{"up"}, dir, func(string) string { return "" })
	if got := earlierName(s, dir, "", []stack{custom}); got != "custom" {
		t.Errorf("another name in .env: %q", got)
	}
}
