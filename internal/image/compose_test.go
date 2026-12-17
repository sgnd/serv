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
		entry{name: "srv/app/media/now", kind: tar.TypeSymlink, link: "first"},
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
		{Name: "bare", Names: []string{"b.local"}, Archive: img, Entrypoint: []string{"/opt/run"}, Mounts: []Mount{
			{Target: "var", Volume: "code"}, {Target: "var/conf/x", File: []byte("x")}, {Target: "var/deep", Volume: "deep"}, {Target: "etc", Volume: "settings"},
			{Target: "var/deep/x/conf", File: []byte("y")}, {Target: "var/data", Files: map[string][]byte{"new": []byte("n")}}, {Target: "var/data/seed"},
		}},
	}
	all, variables, err := together(ctx, list, []string{"db", "cache"}, io.Discard)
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
		".volumes/media/now":           "-> /.volumes/media/first",
		".volumes/code/data/seed":      "s",
		".volumes/code/conf/x":         "x", // below a volume
		".volumes/code/deep":           "-> /.volumes/deep",
		".volumes/deep/x/conf":         "y",
		".volumes/code/data/new":       "n",
		".volumes/settings/hosts":      "127.0.0.1 localhost\n127.0.1.1 web\n127.0.1.2 jobs\n127.0.1.3 bare b.local\n127.0.0.1 db cache\n",
		"bare/srv/app/old.py":          "old",
		"web/etc/hosts":                "127.0.0.1 localhost\n127.0.1.1 web\n127.0.1.2 jobs\n127.0.1.3 bare b.local\n127.0.0.1 db cache\n",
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
	again, _, err := together(ctx, list, []string{"db", "cache"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := write(again); string(b) != string(code) {
		t.Error("the same images make another package")
	}
}

func TestKeysOfServStayHere(t *testing.T) {
	const key = "0xABCDEF0123456789"
	img := saved(t, about, archive(t, entry{name: "opt/run", data: string(elf)}))
	for name, c := range map[string]Container{
		"a variable": {Env: []string{"K=" + strings.ToLower(key[2:])}},
		"its name":   {Env: []string{"SERV_KEY=x"}},
		"another":    {Env: []string{"SERV_READ_KEY=x"}},
		"a file":     {Mounts: []Mount{{Target: "x", File: []byte("SERV_KEY=" + key)}}},
		"the image":  {Archive: saved(t, about, archive(t, entry{name: "opt/run", data: string(elf)}, entry{name: "app/config", data: key}))},
	} {
		c.Name = "a"
		if c.Archive == nil {
			c.Archive = img
		}
		if _, err := Compose(context.Background(), []Container{c}, nil, []string{"0x99", key + " "}, sqldb.Engine{}, io.Discard); err == nil || !strings.Contains(err.Error(), "take it out") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestImagesThatMakeNoApp(t *testing.T) {
	img := saved(t, about, archive(t, entry{name: "opt/run", data: string(elf)}))
	for name, list := range map[string][]Container{
		"nothing to start": {{Name: "a", Archive: img, Entrypoint: []string{}}},
		"all of it":        {{Name: "a", Archive: img, Mounts: []Mount{{Target: "", Volume: "v"}}}},
		"a volume's name":  {{Name: "a", Archive: img, Mounts: []Mount{{Target: "x", Volume: "../v"}}}},
		"two in a volume": {
			{Name: "a", Archive: img, Mounts: []Mount{{Target: "x", Volume: "v"}, {Target: "x/c", File: []byte("1")}}},
			{Name: "b", Archive: img, Mounts: []Mount{{Target: "x", Volume: "v"}, {Target: "x/c", File: []byte("2")}}},
		},
		"another folder in it": {
			{Name: "a", Archive: img, Mounts: []Mount{{Target: "x", Volume: "v"}, {Target: "x/c", Files: map[string][]byte{"one": nil}}}},
			{Name: "b", Archive: img, Mounts: []Mount{{Target: "x", Volume: "v"}, {Target: "x/c", Files: map[string][]byte{"two": nil}}}},
		},
		"another volume in it": {
			{Name: "a", Archive: img, Mounts: []Mount{{Target: "x", Volume: "v"}, {Target: "x/c", Volume: "w"}}},
			{Name: "b", Archive: img, Mounts: []Mount{{Target: "x", Volume: "v"}, {Target: "x/c", Volume: "u"}}},
		},
		"a file over a volume in it": {
			{Name: "a", Archive: img, Mounts: []Mount{{Target: "x", Volume: "v"}, {Target: "x/c", Volume: "w"}}},
			{Name: "b", Archive: img, Mounts: []Mount{{Target: "x", Volume: "v"}, {Target: "x/c", File: []byte("1")}}},
		},
		"no image":        {{Name: "a", Archive: []byte("no")}},
		"it does not run": {{Name: "a", Archive: img, Front: 80}},
		"too many":        make([]Container, 40),
	} {
		if _, err := Compose(context.Background(), list, nil, nil, sqldb.Engine{}, io.Discard); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A service and its worker often have the very same mounts, one in another.
func TestTwoContainersWithTheSameMounts(t *testing.T) {
	img := saved(t, about, archive(t, entry{name: "opt/run", data: string(elf)}, entry{name: "app/src/a", data: "1"}, entry{name: "app/b", data: "2"}))
	settings := []Mount{{Target: "etc", Volume: "e"}}
	if _, _, err := together(context.Background(), []Container{{Name: "web", Archive: img, Mounts: append(settings, Mount{Target: "etc/hosts", File: []byte("x")})}, {Name: "worker", Archive: img, Mounts: settings}}, nil, io.Discard); err != nil {
		t.Error(err) // etc/hosts is serv's own
	}
	mounts := []Mount{
		{Target: "app", Volume: "code"}, {Target: "app/src", Volume: "src"}, {Target: "app/src/deep", Volume: "deep"},
		{Target: "app/conf", Files: map[string][]byte{"c": []byte("3"), "d": []byte("4")}}, {Target: "app/conf/c", File: []byte("5")},
	}
	all, _, err := together(context.Background(), []Container{{Name: "web", Archive: img, Mounts: mounts}, {Name: "worker", Archive: img, Mounts: mounts}}, nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		".volumes/src/a": "1", ".volumes/code/b": "2", ".volumes/code/conf/c": "5", ".volumes/code/conf/d": "4",
		"web/app": "-> /.volumes/code", "worker/app": "-> /.volumes/code", ".volumes/code/src": "-> /.volumes/src", ".volumes/src/deep": "-> /.volumes/deep",
	} {
		n, there := all[name]
		have := string(n.data)
		if n.target != "" {
			have = "-> " + n.target
		}
		if !there || have != want {
			t.Errorf("%s: %q, want %q", name, have, want)
		}
	}
}
