package tenant

import (
	"net/url"
	"path/filepath"
	"strings"
)

// FileURI builds a SQLite file: URI for an absolute database path that is
// valid on every platform. On Windows an absolute path starts with a drive
// letter (D:\dir\db.db); SQLite requires file:///D:/dir/db.db, whereas a
// hand-built url.URL{Scheme:"file", Path: ...} produces
// file:D:/dir/db.db and fails with "invalid uri authority".
//
// query is appended verbatim (without the leading '?') when non-empty.
func FileURI(dbPath, query string) string {
	p := filepath.ToSlash(dbPath)
	if filepath.IsAbs(dbPath) && !strings.HasPrefix(p, "/") {
		p = "/" + p // Windows drive path -> leading slash for file:///D:/...
	}
	u := url.URL{Scheme: "file", Path: p}
	if query != "" {
		u.RawQuery = query
	}
	return u.String()
}
