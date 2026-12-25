package site

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"
)

// assetSet is the embedded asset tree as it is served: every file has a
// content hash, and stylesheets have their url(...) references to other
// assets rewritten to carry that file's hash. A font named in site.css
// therefore has the same URL as the one the asset template function gives
// the layout's preload link, so the browser fetches it once, and the
// immutable cache lifetime on AssetPrefix is safe for it.
type assetSet struct {
	files  fs.FS
	hashes map[string]string
}

var assets = sync.OnceValue(func() *assetSet {
	sub, err := fs.Sub(staticFiles, "static")
	if err != nil {
		panic(err)
	}
	set, err := newAssetSet(sub)
	if err != nil {
		panic(err)
	}
	return set
})

func newAssetSet(files fs.FS) (*assetSet, error) {
	set := &assetSet{hashes: map[string]string{}}
	sheets := map[string][]byte{}
	err := fs.WalkDir(files, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(files, p)
		if err != nil {
			return err
		}
		if path.Ext(p) == ".css" {
			sheets[p] = data
			return nil
		}
		set.hashes[p] = contentHash(data)
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Stylesheets are hashed after the rewrite, so a changed font changes the
	// stylesheet's own URL too. A stylesheet that names another stylesheet is
	// left as written: nothing here needs it, and the order would matter.
	for p, data := range sheets {
		sheets[p] = set.versionURLs(p, data)
		set.hashes[p] = contentHash(sheets[p])
	}
	set.files = overlayFS{base: files, over: sheets}
	return set, nil
}

func contentHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:5])
}

// url returns the public URL of an asset, with its content hash when the
// asset exists.
func (s *assetSet) url(name string) string {
	if h, ok := s.hashes[name]; ok {
		return AssetPrefix + name + "?v=" + h
	}
	return AssetPrefix + name
}

var cssURL = regexp.MustCompile(`url\(\s*(?:"([^"]*)"|'([^']*)'|([^"'()\s]+))\s*\)`)

// versionURLs appends ?v=<hash> to every url(...) in the stylesheet named
// sheet that points at another embedded asset by relative path. Absolute,
// data: and fragment references, and ones that already carry a query, are
// left alone.
func (s *assetSet) versionURLs(sheet string, css []byte) []byte {
	return cssURL.ReplaceAllFunc(css, func(match []byte) []byte {
		groups := cssURL.FindSubmatch(match)
		ref := string(groups[1]) + string(groups[2]) + string(groups[3])
		if ref == "" || strings.ContainsAny(ref, ":?#") || strings.HasPrefix(ref, "/") {
			return match
		}
		hash, ok := s.hashes[path.Join(path.Dir(sheet), ref)]
		if !ok {
			return match
		}
		return bytes.Replace(match, []byte(ref), []byte(ref+"?v="+hash), 1)
	})
}

// assetURL returns the public URL of an embedded asset with a content hash, so
// the immutable cache headers on AssetPrefix stay correct across deploys.
func assetURL(name string) string { return assets().url(name) }

// overlayFS serves the files in over in place of the same names in base.
type overlayFS struct {
	base fs.FS
	over map[string][]byte
}

func (o overlayFS) Open(name string) (fs.File, error) {
	if data, ok := o.over[name]; ok {
		return &memFile{Reader: bytes.NewReader(data), name: path.Base(name)}, nil
	}
	return o.base.Open(name)
}

// memFile is a read-only in-memory file; the embedded *bytes.Reader makes it
// seekable, which http.FileServerFS needs.
type memFile struct {
	*bytes.Reader
	name string
}

func (f *memFile) Stat() (fs.FileInfo, error) { return memInfo{f.name, f.Reader.Size()}, nil }
func (f *memFile) Close() error               { return nil }

type memInfo struct {
	name string
	size int64
}

func (i memInfo) Name() string       { return i.name }
func (i memInfo) Size() int64        { return i.size }
func (i memInfo) Mode() fs.FileMode  { return 0o444 }
func (i memInfo) ModTime() time.Time { return time.Time{} }
func (i memInfo) IsDir() bool        { return false }
func (i memInfo) Sys() any           { return nil }
