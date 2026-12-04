package sand

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// ImageConfig is the part of an OCI image config that sand uses.
type ImageConfig struct {
	Env        []string `json:"Env"`
	Entrypoint []string `json:"Entrypoint"`
	Cmd        []string `json:"Cmd"`
	WorkingDir string   `json:"WorkingDir"`
	User       string   `json:"User"`
}

// Image is an imported `docker save` archive. The archive is kept as is;
// each runtime derives its own form from it in Prepare.
type Image struct {
	ID     string      `json:"id"`     // sha256 of the image config
	Names  []string    `json:"names"`  // tags; the first comes from the archive
	Layers []string    `json:"layers"` // paths inside the archive, bottom first
	Config ImageConfig `json:"config"`
	Dir    string      `json:"-"`
}

func (img *Image) Archive() string { return filepath.Join(img.Dir, "archive.tar") }

// Import stores a `docker save` archive holding exactly one image.
func (s *Sand) Import(src io.Reader, alias string) (*Image, error) {
	base := filepath.Join(s.Root, "images")
	tmp, err := os.MkdirTemp(base, ".tmp-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	f, err := os.Create(filepath.Join(tmp, "archive.tar"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := io.Copy(f, src); err != nil {
		return nil, err
	}
	idx, err := indexTar(f)
	if err != nil {
		return nil, fmt.Errorf("reading archive: %w", err)
	}
	var man []struct {
		Config   string
		RepoTags []string
		Layers   []string
	}
	raw, err := idx.read(f, "manifest.json")
	if err != nil {
		return nil, fmt.Errorf("not a docker save archive: %w", err)
	}
	if err := json.Unmarshal(raw, &man); err != nil || len(man) != 1 {
		return nil, fmt.Errorf("archive must hold exactly one image (found %d)", len(man))
	}
	raw, err = idx.read(f, man[0].Config)
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Config ImageConfig `json:"config"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("image config: %w", err)
	}
	sum := sha256.Sum256(raw)
	img := &Image{ID: hex.EncodeToString(sum[:]), Names: man[0].RepoTags, Layers: man[0].Layers, Config: cfg.Config}
	if alias != "" {
		img.Names = append(img.Names, alias)
	}
	img.Dir = filepath.Join(base, img.ID)

	all, err := s.Images()
	if err != nil {
		return nil, err
	}
	for _, old := range all { // a tag names one image: take it from the others
		if old.ID == img.ID {
			for _, n := range old.Names {
				if !slices.Contains(img.Names, n) {
					img.Names = append(img.Names, n)
				}
			}
			continue
		}
		kept := slices.DeleteFunc(slices.Clone(old.Names), func(n string) bool { return slices.Contains(img.Names, n) })
		if len(kept) != len(old.Names) {
			old.Names = kept
			if err := writeJSON(filepath.Join(old.Dir, "image.json"), old); err != nil {
				return nil, err
			}
		}
	}
	if err := os.Rename(tmp, img.Dir); err != nil && !os.IsExist(err) && !isNotEmpty(err) {
		return nil, err
	}
	return img, writeJSON(filepath.Join(img.Dir, "image.json"), img)
}

// Images lists the imported images.
func (s *Sand) Images() ([]*Image, error) {
	ents, err := os.ReadDir(filepath.Join(s.Root, "images"))
	if err != nil {
		return nil, err
	}
	var out []*Image
	for _, e := range ents {
		img := &Image{Dir: filepath.Join(s.Root, "images", e.Name())}
		if readJSON(filepath.Join(img.Dir, "image.json"), img) == nil {
			out = append(out, img)
		}
	}
	return out, nil
}

// Image finds an image by ID prefix or by name. The registry prefix and the
// tag may be left out: "alpine" finds "docker.io/library/alpine:3.20".
func (s *Sand) Image(ref string) (*Image, error) {
	all, err := s.Images()
	if err != nil {
		return nil, err
	}
	for _, img := range all {
		if len(ref) >= 4 && strings.HasPrefix(img.ID, ref) {
			return img, nil
		}
		for _, n := range img.Names {
			repo := n
			if i := strings.LastIndex(n, ":"); i > strings.LastIndex(n, "/") {
				repo = n[:i]
			}
			for _, have := range []string{n, repo} {
				if have == ref || strings.HasSuffix(have, "/"+ref) {
					return img, nil
				}
			}
		}
	}
	return nil, fmt.Errorf("image %q not found (see `sand image import`)", ref)
}

// RemoveImage deletes an image and everything derived from it.
func (s *Sand) RemoveImage(ref string) error {
	img, err := s.Image(ref)
	if err != nil {
		return err
	}
	return os.RemoveAll(img.Dir)
}

// Resolve merges p over the image defaults and returns the final process with
// a numeric "uid:gid" user.
func (img *Image) Resolve(p Process) (Process, error) {
	c := img.Config
	out := Process{Dir: p.Dir, Env: mergeEnv(c.Env, p.Env)}
	out.Args = append(slices.Clone(c.Entrypoint), p.Args...)
	if len(p.Args) == 0 {
		out.Args = append(out.Args, c.Cmd...)
	}
	if len(out.Args) == 0 {
		return out, fmt.Errorf("no command: the image has no ENTRYPOINT or CMD")
	}
	if out.Dir == "" {
		out.Dir = c.WorkingDir
	}
	if out.Dir == "" {
		out.Dir = "/"
	}
	user := p.User
	if user == "" {
		user = c.User
	}
	uid, gid, err := img.user(user)
	out.User = fmt.Sprintf("%d:%d", uid, gid)
	return out, err
}

// user resolves "name|uid[:group|gid]" against the image's passwd and group.
func (img *Image) user(u string) (uid, gid int, err error) {
	if u == "" {
		return 0, 0, nil
	}
	name, group, hasGroup := strings.Cut(u, ":")
	gid = -1
	uid, nerr := strconv.Atoi(name)
	passwd, _ := img.ReadFile("etc/passwd")
	found := false
	for _, f := range colonFile(passwd) { // name:x:uid:gid
		if len(f) > 3 && (f[0] == name || (nerr == nil && f[2] == name)) {
			uid, _ = strconv.Atoi(f[2])
			gid, _ = strconv.Atoi(f[3])
			found = true
			break
		}
	}
	if nerr != nil && !found {
		return 0, 0, fmt.Errorf("user %q not in the image's /etc/passwd", name)
	}
	if hasGroup {
		if gid, err = strconv.Atoi(group); err != nil {
			groups, _ := img.ReadFile("etc/group")
			for _, f := range colonFile(groups) { // name:x:gid
				if len(f) > 2 && f[0] == group {
					gid, err = strconv.Atoi(f[2])
					return uid, gid, err
				}
			}
			return 0, 0, fmt.Errorf("group %q not in the image's /etc/group", group)
		}
	}
	return uid, max(gid, 0), nil
}

// ReadFile returns a file from the flattened image.
func (img *Image) ReadFile(name string) ([]byte, error) {
	var data []byte
	found := false
	whiteout := path.Join(path.Dir(name), ".wh."+path.Base(name))
	err := img.layers(func(_ int, tr *tar.Reader) error {
		for {
			h, err := tr.Next()
			if err == io.EOF {
				return nil
			} else if err != nil {
				return err
			}
			switch cleanName(h.Name) {
			case name:
				found = true
				if data, err = io.ReadAll(tr); err != nil {
					return err
				}
			case whiteout:
				found = false
			}
		}
	})
	if err == nil && !found {
		err = fs.ErrNotExist
	}
	return data, err
}

// Flatten writes the image's merged root filesystem as one tar stream,
// applying whiteouts. Ownership and modes are kept as recorded, so no
// privileges are needed.
func (img *Image) Flatten(w io.Writer) error {
	// Pass 1: decide which layer supplies each path.
	type entry struct {
		layer, seq int
		dir        bool
	}
	win := map[string]entry{}
	drop := func(p string, below int, self bool) { // forget p (if self) and all under it from lower layers
		for k, e := range win {
			if e.layer < below && ((self && k == p) || strings.HasPrefix(k, p+"/")) {
				delete(win, k)
			}
		}
	}
	err := img.layers(func(i int, tr *tar.Reader) error {
		for seq := 0; ; seq++ {
			h, err := tr.Next()
			if err == io.EOF {
				return nil
			} else if err != nil {
				return err
			}
			name := cleanName(h.Name)
			dir, base := path.Split(name)
			dir = strings.TrimSuffix(dir, "/")
			switch {
			case name == "":
			case base == ".wh..wh..opq":
				drop(dir, i, false)
			case strings.HasPrefix(base, ".wh."):
				drop(path.Join(dir, base[4:]), i, true)
			default:
				if old, ok := win[name]; ok && old.dir && h.Typeflag != tar.TypeDir {
					drop(name, i, false)
				}
				win[name] = entry{i, seq, h.Typeflag == tar.TypeDir}
			}
		}
	})
	if err != nil {
		return err
	}
	// Pass 2: copy the winners, lower layers first so parents precede children.
	tw := tar.NewWriter(w)
	err = img.layers(func(i int, tr *tar.Reader) error {
		for seq := 0; ; seq++ {
			h, err := tr.Next()
			if err == io.EOF {
				return nil
			} else if err != nil {
				return err
			}
			name := cleanName(h.Name)
			if e, ok := win[name]; !ok || e.layer != i || e.seq != seq {
				continue
			}
			h.Name, h.Format = name, tar.FormatUnknown
			if err := tw.WriteHeader(h); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			if _, err := io.Copy(tw, tr); err != nil {
				return err
			}
		}
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

// layers calls fn with a reader for each layer, bottom first.
func (img *Image) layers(fn func(i int, tr *tar.Reader) error) error {
	f, err := os.Open(img.Archive())
	if err != nil {
		return err
	}
	defer f.Close()
	idx, err := indexTar(f)
	if err != nil {
		return err
	}
	for i, name := range img.Layers {
		ent, ok := idx[path.Clean(name)]
		if !ok {
			return fmt.Errorf("layer %s missing from archive", name)
		}
		br := bufio.NewReaderSize(io.NewSectionReader(f, ent[0], ent[1]), 1<<20)
		var r io.Reader = br
		switch magic, _ := br.Peek(4); {
		case bytes.HasPrefix(magic, []byte{0x1f, 0x8b}):
			if r, err = gzip.NewReader(br); err != nil {
				return err
			}
		case bytes.Equal(magic, []byte{0x28, 0xb5, 0x2f, 0xfd}):
			return fmt.Errorf("layer %s is zstd-compressed, which is not supported yet", name)
		}
		if err := fn(i, tar.NewReader(r)); err != nil {
			return fmt.Errorf("layer %s: %w", name, err)
		}
	}
	return nil
}

// tarIndex maps member names of an uncompressed tar file to (offset, size).
type tarIndex map[string][2]int64

func indexTar(f *os.File) (tarIndex, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	idx := tarIndex{}
	tr := tar.NewReader(f) // unbuffered: after Next the file sits at the member's data
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return idx, nil
		} else if err != nil {
			return nil, err
		}
		off, err := f.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, err
		}
		idx[path.Clean(h.Name)] = [2]int64{off, h.Size}
	}
}

func (idx tarIndex) read(f *os.File, name string) ([]byte, error) {
	ent, ok := idx[path.Clean(name)]
	if !ok {
		return nil, fmt.Errorf("%s: %w", name, fs.ErrNotExist)
	}
	return io.ReadAll(io.NewSectionReader(f, ent[0], ent[1]))
}

func cleanName(n string) string { return strings.TrimPrefix(path.Clean("/"+n), "/") }

// mergeEnv returns base with over applied; later values win per key.
func mergeEnv(base, over []string) []string {
	var out []string
	at := map[string]int{}
	for _, kv := range append(slices.Clone(base), over...) {
		k, _, _ := strings.Cut(kv, "=")
		if i, ok := at[k]; ok {
			out[i] = kv
			continue
		}
		at[k] = len(out)
		out = append(out, kv)
	}
	return out
}

func colonFile(b []byte) [][]string {
	var out [][]string
	for _, line := range strings.Split(string(b), "\n") {
		out = append(out, strings.Split(line, ":"))
	}
	return out
}
