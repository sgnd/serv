package sqldb

import (
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/util/vfsutil"
	"github.com/ncruces/go-sqlite3/vfs"
)

// The image of a database is copied into SQLite, and out of it, through a
// file that is only in memory. Each copy has a file of its own, so that one
// that fails in the middle is in the way of no other.

const imageVFS = "serv-image"

func init() { vfs.Register(imageVFS, images{}) }

var (
	imageFiles sync.Map // name to *[]byte
	imageCount atomic.Uint64
)

// save returns the database of db as one image.
func save(db *sqlite3.Conn) ([]byte, error) {
	var image []byte
	err := through(&image, "nolock=1", func(uri string) error { return db.Backup("main", uri) })
	return image, err
}

// load puts image in the place of the database of db.
func load(db *sqlite3.Conn, image []byte) error {
	return through(&image, "immutable=1", func(uri string) error { return db.Restore("main", uri) })
}

func through(image *[]byte, how string, use func(uri string) error) error {
	name := fmt.Sprintf("%016x", imageCount.Add(1))
	imageFiles.Store(name, image)
	defer imageFiles.Delete(name)
	return use("file:" + name + "?" + how + "&vfs=" + imageVFS)
}

type images struct{}

func (images) Open(name string, flags vfs.OpenFlag) (vfs.File, vfs.OpenFlag, error) {
	image, ok := imageFiles.Load(name)
	if !ok || flags&vfs.OPEN_MAIN_DB == 0 {
		return nil, flags, sqlite3.CANTOPEN
	}
	return (*vfsutil.SliceFile)(image.(*[]byte)), flags | vfs.OPEN_MEMORY, nil
}

func (images) Delete(string, bool) error { return sqlite3.IOERR_DELETE } // no journals

func (images) Access(name string, _ vfs.AccessFlag) (bool, error) {
	_, ok := imageFiles.Load(name)
	return ok, nil
}

func (images) FullPathname(name string) (string, error) { return name, nil }
