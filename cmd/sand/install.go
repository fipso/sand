package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/bzip2"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/fipso/sand"
)

// A recipe downloads a runtime release into dir and says how to run it.
// Checksums come from the same origin as the files, so they catch corruption,
// not a compromised publisher.
var recipes = map[string]func(dir string) (sand.RuntimeConfig, error){
	"gvisor": func(dir string) (sand.RuntimeConfig, error) {
		arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
		url := "https://storage.googleapis.com/gvisor/releases/release/latest/" + arch + "/gvisor.tar.bz2"
		data, err := fetch(url, url+".sha512", "gvisor.tar.bz2", sha512sum)
		if err != nil {
			return sand.RuntimeConfig{}, err
		}
		tr := tar.NewReader(bzip2.NewReader(bytes.NewReader(data)))
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			} else if err != nil {
				return sand.RuntimeConfig{}, err
			}
			if h.Typeflag == tar.TypeReg {
				if err := writeFile(dir, h.Name, tr); err != nil {
					return sand.RuntimeConfig{}, err
				}
			}
		}
		return sand.RuntimeConfig{Adapter: "runsc", Bin: filepath.Join(dir, "runsc")}, nil
	},
	"ttc": func(dir string) (sand.RuntimeConfig, error) {
		base := "https://github.com/NVlabs/TimeTravelContainer/releases/latest/download/"
		name := "ttc-linux-" + runtime.GOARCH + ".zip"
		data, err := fetch(base+name, base+"SHA256SUMS", name, sha256sum)
		if err != nil {
			return sand.RuntimeConfig{}, err
		}
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return sand.RuntimeConfig{}, err
		}
		for _, f := range zr.File {
			r, err := f.Open()
			if err != nil {
				return sand.RuntimeConfig{}, err
			}
			err = writeFile(dir, f.Name, r)
			r.Close()
			if err != nil {
				return sand.RuntimeConfig{}, err
			}
		}
		return sand.RuntimeConfig{Adapter: "ttc", Bin: filepath.Join(dir, "ttc")}, nil
	},
}

// install runs a recipe into a fresh directory and swaps it into place.
func install(s *sand.Sand, name string) (sand.RuntimeConfig, error) {
	recipe, ok := recipes[name]
	if !ok {
		return sand.RuntimeConfig{}, fmt.Errorf("no recipe for %q (have gvisor, ttc); use `sand runtime add` for other binaries", name)
	}
	dir := filepath.Join(s.Root, "bin", name)
	tmp, err := os.MkdirTemp(filepath.Dir(dir), ".tmp-")
	if err != nil {
		return sand.RuntimeConfig{}, err
	}
	defer os.RemoveAll(tmp)
	cfg, err := recipe(tmp)
	if err != nil {
		return cfg, err
	}
	if err := os.RemoveAll(dir); err != nil {
		return cfg, err
	}
	cfg.Bin = filepath.Join(dir, filepath.Base(cfg.Bin))
	return cfg, os.Rename(tmp, dir)
}

func sha256sum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
func sha512sum(b []byte) string { s := sha512.Sum512(b); return hex.EncodeToString(s[:]) }

// fetch downloads url and checks it against the line for name in sumsURL.
func fetch(url, sumsURL, name string, sum func([]byte) string) ([]byte, error) {
	fmt.Fprintln(os.Stderr, "downloading", url)
	data, err := get(url)
	if err != nil {
		return nil, err
	}
	sums, err := get(sumsURL)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(line); len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			if f[0] != sum(data) {
				return nil, fmt.Errorf("%s: checksum mismatch", name)
			}
			return data, nil
		}
	}
	return nil, fmt.Errorf("%s: no checksum published at %s", name, sumsURL)
}

func get(url string) ([]byte, error) {
	resp, err := http.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

// writeFile stores an archive member under dir, refusing paths that escape it.
func writeFile(dir, name string, r io.Reader) error {
	if !filepath.IsLocal(name) {
		return fmt.Errorf("archive member %q escapes the install directory", name)
	}
	if strings.HasSuffix(name, "/") {
		return nil
	}
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
