package cgi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/node"
)

// Twenty apps run in one node, each a server that keeps running. The test
// writes down what they take: memory, the time to replay their logs, and
// the time of a question while the others work. SERV_MANY_APP is a program
// or package to measure in place of the small one, SERV_MANY the
// number of apps and SERV_MANY_WRITES that of the writes to each.
func TestTwentyAppsInOneNode(t *testing.T) {
	apps, writes := 20, 50
	var code []byte
	path, method, target := "/hits", http.MethodPost, "/hit?name=n"
	if file := os.Getenv("SERV_MANY_APP"); file != "" {
		var err error
		if code, err = os.ReadFile(file); err != nil {
			t.Fatal(err)
		}
		path, target = "/", "/"
	} else {
		code = program(t, "counter-server")
	}
	if n, err := strconv.Atoi(os.Getenv("SERV_MANY")); err == nil {
		apps = n
	}
	if n, err := strconv.Atoi(os.Getenv("SERV_MANY_WRITES")); err == nil {
		writes = n
	}
	c := &chain.Mem{}
	ctx := t.Context()
	id := func(name string) chain.AppID { return chain.AppID([]byte(fmt.Sprintf("%-32s", name))) }
	var names []string
	var list []node.App
	roots := map[string]node.Status{}
	var deployed, written time.Duration
	for i := range apps {
		name := fmt.Sprint("app", i)
		names = append(names, name)
		list = append(list, node.App{Name: name})
		n := node.New(c, id(name), chain.Address{1}, &Runner{})
		n.SetCheck(Check)
		began := time.Now()
		if _, err := n.Deploy(ctx, code); err != nil {
			t.Fatal(err)
		}
		deployed += time.Since(began)
		began = time.Now()
		for range writes {
			w := httptest.NewRecorder()
			n.Handler().ServeHTTP(w, httptest.NewRequest(method, target, nil))
			if w.Code >= 500 {
				t.Fatalf("a write: %d %s", w.Code, w.Body)
			}
		}
		written += time.Since(began)
		roots[name] = n.Status()
	}
	t.Logf("one app alone: deploy %v, a write %v", (deployed / time.Duration(apps)).Round(time.Millisecond), (written / time.Duration(apps*writes)).Round(10*time.Microsecond))

	before := heap()
	var mu sync.Mutex
	nodes := map[string]*node.Node{}
	h := &node.Host{Follow: time.Second, Open: func(ctx context.Context, app node.App) (*node.Node, func(), error) {
		n := node.New(c, id(app.Name), chain.Address{2}, &Runner{})
		n.SetCheck(Check)
		mu.Lock()
		nodes[app.Name] = n
		mu.Unlock()
		return n, func() {}, n.Sync(ctx)
	}}
	began := time.Now()
	h.Set(ctx, list)
	for running := 0; running < apps; time.Sleep(10 * time.Millisecond) {
		running = 0
		for _, is := range h.Apps() {
			if is {
				running++
			}
		}
		if time.Since(began) > 20*time.Minute {
			t.Fatalf("%d of %d apps run", running, apps)
		}
	}
	t.Logf("%d apps of %d KiB, %d entries each, replayed in %v", apps, len(code)>>10, roots["app0"].Applied, time.Since(began).Round(time.Millisecond))
	after := heap()
	t.Logf("memory: %d MiB for all, %.1f MiB an app", (after-before)>>20, float64(after-before)/float64(apps)/(1<<20))
	for name, want := range roots {
		if got := nodes[name].Status(); got != want {
			t.Errorf("%s is at %+v, want %+v", name, got, want)
		}
	}

	// Questions to every app at the same time.
	var took []time.Duration
	var wg sync.WaitGroup
	began = time.Now()
	for _, name := range names {
		wg.Go(func() {
			for range 10 {
				one := time.Now()
				w, r := httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil)
				r.Host = name + ".localhost"
				h.ServeHTTP(w, r)
				if w.Code >= 500 {
					t.Errorf("%s: %d %s", name, w.Code, w.Body)
				}
				mu.Lock()
				took = append(took, time.Since(one))
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	slices.Sort(took)
	t.Logf("%d questions, one at a time for each app: %.0f a second; middle %v, slowest %v", len(took), float64(len(took))/time.Since(began).Seconds(), took[len(took)/2].Round(time.Microsecond), took[len(took)-1].Round(time.Microsecond))
	h.Set(ctx, nil)
}

// heap is the memory in use after a collection.
func heap() int64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}
