package image

import (
	"archive/tar"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/sqldb"
)

func TestImagesBecomeOneApp(t *testing.T) {
	ctx := context.Background()
	layer := archive(t,
		entry{name: "opt/run", data: string(elf)},
		entry{name: "opt/same", kind: tar.TypeSymlink, link: "run"},
		entry{name: "opt/up", kind: tar.TypeSymlink, link: "../../../opt/run"},
		entry{name: "srv/app/media/first", data: "1"},
		entry{name: "srv/app/media/link", kind: tar.TypeSymlink, link: "/srv/app/x"},
		entry{name: "srv/app/node_modules/dep", data: "dep"},
		entry{name: "srv/app/old.py", data: "old"},
		entry{name: "etc/conf", data: "old"},
		entry{name: "data", kind: tar.TypeSymlink, link: "/var/data"},
		entry{name: "var/data/seed", data: "s"},
	)
	img := saved(t, about, layer)
	list := []Container{
		{Name: "web", Archive: img, Front: 80, Env: []string{"X=mine"}, Mounts: []Mount{
			{Target: "srv/app/media", Volume: "media"},
			{Target: "srv/app", Files: map[string][]byte{"new.py": []byte("new"), "node_modules/dep": []byte("no")}},
			{Target: "srv/app/node_modules"},
			{Target: "etc/conf", File: []byte{}},
		}},
		{Name: "jobs", Archive: img, Command: []string{"work"}, Folder: "sub", After: []string{"web"}, Mounts: []Mount{
			{Target: "srv/app/media", Volume: "media"}, {Target: "data/deep", Volume: "deep"},
		}},
		{Name: "bare", Archive: img, Entrypoint: []string{"/opt/run"}},
	}
	all, variables, err := together(ctx, list, []string{"db", "cache"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(variables, " "); got != "HOME PATH X" {
		t.Errorf("variables: %s", got)
	}
	code, err := write(all)
	if err != nil {
		t.Fatal(err)
	}
	got := contents(t, code)
	for name, want := range map[string]string{
		"web/opt/same":                 "-> /web/opt/run",
		"web/opt/up":                   "-> /web/opt/run", // no link leads out of a container
		"web/srv/app/new.py":           "new",
		"web/srv/app/node_modules/dep": "dep",
		"web/etc/conf":                 "",
		"web/data":                     "-> /web/var/data",
		"jobs/srv/app/media":           "-> /.volumes/media",
		"jobs/var/data/deep":           "-> /.volumes/deep", // through the link
		"jobs/var/data/seed":           "s",
		"web/srv/app/media":            "-> /.volumes/media",
		".volumes/media/first":         "1",
		"bare/srv/app/old.py":          "old",
		"web/etc/hosts":                "127.0.0.1 localhost\n127.0.1.1 web\n127.0.1.2 jobs\n127.0.1.3 bare\n127.0.0.1 db cache\n",
	} {
		have := got[name]
		for strings.HasPrefix(have, "= ") {
			have = got[have[2:]]
		}
		if want != have {
			t.Errorf("%s: %q, want %q", name, have, want)
		}
	}
	if _, there := got["web/srv/app/old.py"]; there {
		t.Error("what a mounted folder covers is still there")
	}
	again, _, err := together(ctx, list, []string{"db", "cache"})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := write(again); string(b) != string(code) {
		t.Error("the same images make another package")
	}
}

func TestImagesThatMakeNoApp(t *testing.T) {
	img := saved(t, about, archive(t, entry{name: "opt/run", data: string(elf)}))
	for name, list := range map[string][]Container{
		"nothing to start": {{Name: "a", Archive: img, Entrypoint: []string{}}},
		"all of it":        {{Name: "a", Archive: img, Mounts: []Mount{{Target: "", Volume: "v"}}}},
		"a volume's name":  {{Name: "a", Archive: img, Mounts: []Mount{{Target: "x", Volume: "../v"}}}},
		"no image":         {{Name: "a", Archive: []byte("no")}},
		"it does not run":  {{Name: "a", Archive: img, Front: 80}},
		"too many":         make([]Container, 40),
	} {
		if _, err := Compose(context.Background(), list, nil, sqldb.Engine{}, io.Discard); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
