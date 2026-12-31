package den

import (
	"encoding/csv"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lukaszkli/stackden/internal/api"
)

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{
		"shop": "shop", "My Shop": "my-shop", "żółw": "w", "---": "den", "dash": "den",
		strings.Repeat("a", 50): strings.Repeat("a", 32),
	} {
		got := Slug(in)
		if got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
		if err := CheckName(got); err != nil {
			t.Errorf("Slug(%q): %v", in, err)
		}
	}
	for _, bad := range []string{"", "Dash", "dash", "-a", "a b", "a/b", strings.Repeat("a", 60)} {
		if CheckName(bad) == nil {
			t.Errorf("CheckName(%q) should fail", bad)
		}
	}
}

func checkout(t *testing.T) (main, linked string) {
	t.Helper()
	root, _ := filepath.EvalSymlinks(t.TempDir())
	main, linked = filepath.Join(root, "shop"), filepath.Join(root, "trees", "login")
	for _, args := range [][]string{
		{"init", "--quiet", main},
		{"-C", main, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "--quiet", "--allow-empty", "--message=first"},
		{"-C", main, "worktree", "add", "--quiet", "-b", "login", linked},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	if err := os.MkdirAll(filepath.Join(main, "deploy"), 0o755); err != nil {
		t.Fatal(err)
	}
	return main, linked
}

func mkdir(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func rename(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

func TestLocate(t *testing.T) {
	main, linked := checkout(t)
	homes := []Home{{Name: "shop", Dir: main}}
	if f := Locate(homes, filepath.Join(main, "deploy")); f.Name != "shop" || f.At != main || f.Place != AtHome {
		t.Errorf("a subdirectory belongs to the den of the project: %+v", f)
	}
	if f := Locate(homes, main+"-2"); f.Place != Nowhere {
		t.Error("a directory with the same prefix is another project")
	}
	// Agents often keep worktrees inside the main checkout.
	nested := filepath.Join(main, ".claude", "worktrees", "x")
	if out, err := exec.Command("git", "-C", main, "worktree", "add", "--quiet", "-b", "x", nested).CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	for _, dir := range []string{linked, nested} {
		if f := Locate(homes, dir); f.Place != Nowhere {
			t.Errorf("worktree %s must not use den %s of the main checkout", dir, f.Name)
		}
	}
	// The worktree does not find its repository any more, but still is not part of it.
	rename(t, main, main+"-now")
	nested = filepath.Join(main+"-now", ".claude", "worktrees", "x")
	if f := Locate([]Home{{Name: "shop", Dir: main + "-now"}}, nested); f.Place != Nowhere {
		t.Errorf("a worktree with a broken link uses den %s", f.Name)
	}
	if got := mounts(nested); !slices.Equal(got, []string{nested}) {
		t.Errorf("mounts of a worktree with a broken link: %v", got)
	}
}

// TestLocateByIdentity moves projects around. A den follows its directory, whatever
// is at the old path.
func TestLocateByIdentity(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	shop, next, old := mkdir(t, filepath.Join(root, "shop")), mkdir(t, filepath.Join(root, "next")), filepath.Join(root, "old")
	if api.LastingID(shop) == "" {
		t.Skip("this file system does not know when a directory was made")
	}
	homes := []Home{{Name: "shop", Dir: shop, DirID: api.LastingID(shop)}, {Name: "next", Dir: next, DirID: api.LastingID(next)}}
	check := func(when, dir, name string, place Place) {
		t.Helper()
		if f := Locate(homes, dir); f.Name != name || f.Place != place {
			t.Errorf("%s: %s has den %q, %v; want %q, %v", when, filepath.Base(dir), f.Name, f.Place, name, place)
		}
	}
	check("at first", shop, "shop", AtHome)
	rename(t, shop, old)
	check("after a move", old, "shop", Moved)
	check("from a folder", mkdir(t, filepath.Join(old, "src", "api")), "shop", Moved)
	mkdir(t, filepath.Join(shop, ".idea"))
	check("with something else at the old path", old, "shop", Moved)
	check("something else at the old path", shop, "shop", Replaced)
	if err := os.RemoveAll(shop); err != nil {
		t.Fatal(err)
	}
	rename(t, next, shop)
	check("after a swap", shop, "next", Moved)
	check("after a swap", old, "shop", Moved)

	// The den of the project wins over that of the directory it was moved into.
	outer := mkdir(t, filepath.Join(root, "outer"))
	homes = append(homes, Home{Name: "outer", Dir: outer, DirID: api.LastingID(outer)})
	rename(t, old, filepath.Join(outer, "shop"))
	check("moved into another project", filepath.Join(outer, "shop"), "shop", Moved)
	check("moved into another project", outer, "outer", AtHome)

	// Inode numbers are used again.
	for range 20 {
		dir := filepath.Join(root, "short")
		mkdir(t, dir)
		homes = []Home{{Name: "short", Dir: filepath.Join(root, "gone"), DirID: api.LastingID(dir)}}
		os.Remove(dir)
		time.Sleep(20 * time.Millisecond) // the clock of file systems ticks every few milliseconds
		check("made again", mkdir(t, dir), "", Nowhere)
		os.Remove(dir)
	}

	// A link leads from the old path to the new one.
	rename(t, shop, old+"-2")
	if err := os.Symlink(old+"-2", shop); err != nil {
		t.Fatal(err)
	}
	homes = []Home{{Name: "next", Dir: shop, DirID: api.LastingID(old + "-2")}}
	check("behind a link", old+"-2", "next", Moved)
	if !homes[0].Away() {
		t.Error("a link counts as the directory")
	}
}

// TestLocateFolder has a project in a folder of a repository, which git deletes and
// makes again when it switches branches.
func TestLocateFolder(t *testing.T) {
	main, _ := checkout(t)
	api, web := mkdir(t, filepath.Join(main, "api")), filepath.Join(main, "web")
	home := func(name, dir string) Home {
		return Home{Name: name, Dir: dir, DirID: lasting(t, dir), Tree: TreeID(dir)}
	}
	check := func(when, dir string, place Place, homes ...Home) {
		t.Helper()
		if f := Locate(homes, dir); f.Place != place || place != Nowhere && f.Name != "api" {
			t.Errorf("%s: den %q, %v; want %v", when, f.Name, f.Place, place)
		}
	}
	remake := func(dir string) {
		t.Helper()
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
		mkdir(t, dir)
	}
	h := home("api", api)
	if h.Remade() {
		t.Error("nothing has happened yet")
	}
	remake(api)
	check("made again", api, AtHome, h)
	if h.Away() || !h.Remade() {
		t.Errorf("made again: away %v, remade %v", h.Away(), h.Remade())
	}
	h = home("api", api)
	rename(t, api, web)
	check("renamed", web, Moved, h, Home{Name: "web", Dir: web, DirID: "1@1.0", Tree: TreeID(web)})
	h = home("api", web)
	rename(t, main, main+"-now")
	remake(filepath.Join(main+"-now", "web"))
	check("the repository was renamed, too", filepath.Join(main+"-now", "web"), Moved, h)
	// Another clone has the same folder, but is not the same project.
	if out, err := exec.Command("git", "clone", "--quiet", main+"-now", main).CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	mkdir(t, web)
	check("cloned again", web, Replaced, h)
}

func lasting(t *testing.T, dir string) string {
	t.Helper()
	id := api.LastingID(dir)
	if id == "" {
		t.Skip("this file system does not know when a directory was made")
	}
	return id
}

func TestLocateKeptData(t *testing.T) {
	dir, now := t.TempDir(), time.Now()
	early, late := Home{Name: "early", Dir: dir, Kept: true, Used: now.Add(-time.Hour)}, Home{Name: "late", Dir: dir, Kept: true, Used: now}
	if f := Locate([]Home{late, early}, dir); f.Name != "late" || len(f.Rival) != 0 {
		t.Errorf("not the data used last: %+v", f)
	}
	early.Used = now
	if f := Locate([]Home{late, early}, dir); len(f.Rival) != 1 {
		t.Errorf("it is not known which one was used last: %+v", f)
	}
	if f := Locate([]Home{late, {Name: "den", Dir: dir}, early}, dir); f.Name != "den" || len(f.Rival) != 0 {
		t.Errorf("a den goes before kept data: %+v", f)
	}
	// The den was here under another path, the data under this one.
	id := lasting(t, dir)
	moved := Home{Name: "den", Dir: dir + "-gone", DirID: id, Used: now.Add(time.Hour)}
	if f := Locate([]Home{moved, {Name: "late", Dir: dir, DirID: id, Kept: true, Used: now}}, dir); f.Name != "late" {
		t.Errorf("a den that was somewhere else goes before the data made here: %+v", f)
	}
}

func TestBindsChanged(t *testing.T) {
	main, linked := checkout(t)
	d := Den{Spec: Spec{Dir: linked}, Binds: []string{wslLibs, filepath.Join(main, ".git"), linked}}
	if d.BindsChanged() {
		t.Error("nothing has changed yet")
	}
	rename(t, main, main+"-now")
	if out, err := exec.Command("git", "-C", main+"-now", "worktree", "repair", linked).CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	if !d.BindsChanged() {
		t.Error("the repository of the worktree was moved")
	}
}

func TestMounts(t *testing.T) {
	main, linked := checkout(t)
	for _, c := range []struct {
		dir  string
		want []string
	}{
		{main, []string{main}},
		{filepath.Join(main, "deploy"), []string{main}},
		{linked, []string{linked, filepath.Join(main, ".git")}},
		{filepath.Dir(main), []string{filepath.Dir(main)}},
	} {
		if got := mounts(c.dir); !slices.Equal(got, c.want) {
			t.Errorf("mounts(%s) = %v, want %v", c.dir, got, c.want)
		}
	}
}

func TestHomeStaysOutside(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	home, link := filepath.Join(root, "home", "me"), filepath.Join(root, "link")
	project := filepath.Join(home, "work", "app")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "--quiet", home).CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{home, link} {
		t.Setenv("HOME", h)
		for dir, want := range map[string]bool{home: true, filepath.Dir(home): true, "/": true, project: false, home + "-2": false} {
			if ExposesHome(dir) != want {
				t.Errorf("HOME=%s: ExposesHome(%s) = %v", h, dir, !want)
			}
		}
		// Dotfiles in git must not drag the whole home directory into a den.
		if got := mounts(project); !slices.Equal(got, []string{project}) {
			t.Errorf("HOME=%s: mounts = %v", h, got)
		}
	}
}

func TestBindQuotesPaths(t *testing.T) {
	const path = `/home/me/a,readonly "b"`
	fields, err := csv.NewReader(strings.NewReader(bind(path, path, false))).Read()
	if err != nil || len(fields) != 3 || fields[1] != "source="+path || fields[2] != "target="+path {
		t.Errorf("fields = %q, err = %v", fields, err)
	}
}

func TestCreateArgs(t *testing.T) {
	dir := t.TempDir()
	args, labels, err := CreateArgs("shop", Spec{Dir: dir, Memory: "8g", Project: "p", UID: 1001, GID: 1001, Token: "s3cret"}, "img", "1.0")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "s3cret") {
		t.Error("the token is visible in the process list")
	}
	if !strings.HasPrefix(labels, "stackden.spec={") || !strings.Contains(labels, "s3cret") || strings.Count(labels, "\n") != 1 {
		t.Errorf("label file: %q", labels)
	}
	for _, want := range []string{"--name stackden-shop", "--memory 8g --memory-swap 8g", "STACKDEN_UID=1001", "STACKDEN_PROJECT=p",
		"--restart unless-stopped", "--cgroupns private", "--stop-timeout 75", "--ulimit core=1:1", "stackden-shop-data:/var/lib/docker"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %s", want, joined)
		}
	}
	if !slices.Equal(args[len(args)-2:], []string{"img", "_init"}) {
		t.Errorf("ends with %v", args[len(args)-2:])
	}
}
