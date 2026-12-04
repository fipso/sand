package sand

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"reflect"
	"sort"
	"testing"
)

type file struct {
	name, body string
	typ        byte
	uid        int
}

func tarOf(t *testing.T, files ...file) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range files {
		h := &tar.Header{Name: f.name, Typeflag: f.typ, Size: int64(len(f.body)), Mode: 0o644, Uid: f.uid}
		if f.typ == 0 {
			h.Typeflag = tar.TypeReg
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(f.body))
	}
	tw.Close()
	return buf.Bytes()
}

func gz(b []byte) string {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	w.Write(b)
	w.Close()
	return buf.String()
}

// testImage imports an archive of two layers that exercises every overlay rule.
func testImage(t *testing.T) (*Sand, *Image) {
	t.Helper()
	dir := byte(tar.TypeDir)
	lower := tarOf(t,
		file{name: "etc/", typ: dir},
		file{name: "etc/passwd", body: "root:x:0:0::/root:/bin/sh\napp:x:1000:1001::/app:/bin/sh\n"},
		file{name: "etc/group", body: "root:x:0:\nstaff:x:50:\n"},
		file{name: "keep", body: "lower", uid: 7},
		file{name: "replaced", body: "lower"},
		file{name: "deleted", body: "gone"},
		file{name: "dir/", typ: dir},
		file{name: "dir/a", body: "a"},
		file{name: "opaque/", typ: dir},
		file{name: "opaque/old", body: "old"},
		file{name: "wasdir/", typ: dir},
		file{name: "wasdir/child", body: "c"},
	)
	upper := tarOf(t,
		file{name: "./replaced", body: "upper"},
		file{name: ".wh.deleted"},
		file{name: "dir/.wh.a"},
		file{name: "dir/b", body: "b"},
		file{name: "opaque/", typ: dir},
		file{name: "opaque/new", body: "new"},
		file{name: "opaque/.wh..wh..opq"},
		file{name: "wasdir", body: "now a file"},
	)
	config := `{"config":{"Env":["PATH=/bin","A=1"],"Entrypoint":["/entry"],"Cmd":["default"],"WorkingDir":"/work","User":"app"}}`
	manifest, _ := json.Marshal([]map[string]any{{"Config": "config.json", "RepoTags": []string{"example.com/team/app:v1"}, "Layers": []string{"l0/layer.tar", "l1.tar"}}})
	archive := tarOf(t,
		file{name: "manifest.json", body: string(manifest)},
		file{name: "config.json", body: config},
		file{name: "l1.tar", body: gz(upper)}, // out of order and compressed on purpose
		file{name: "l0/layer.tar", body: string(lower)},
	)
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	img, err := s.Import(bytes.NewReader(archive), "")
	if err != nil {
		t.Fatal(err)
	}
	return s, img
}

func TestFlatten(t *testing.T) {
	_, img := testImage(t)
	var buf bytes.Buffer
	if err := img.Flatten(&buf); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	uids := map[string]int{}
	tr := tar.NewReader(&buf)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		if _, dup := got[h.Name]; dup {
			t.Errorf("%s written twice", h.Name)
		}
		got[h.Name], uids[h.Name] = string(body), h.Uid
	}
	want := map[string]string{
		"etc": "", "etc/passwd": got["etc/passwd"], "etc/group": got["etc/group"],
		"keep": "lower", "replaced": "upper", "dir": "", "dir/b": "b",
		"opaque": "", "opaque/new": "new", "wasdir": "now a file",
	}
	if !reflect.DeepEqual(got, want) {
		var names []string
		for n := range got {
			names = append(names, n)
		}
		sort.Strings(names)
		t.Errorf("flattened to %v", names)
	}
	if uids["keep"] != 7 {
		t.Errorf("ownership lost: uid %d", uids["keep"])
	}
}

func TestResolve(t *testing.T) {
	_, img := testImage(t)
	p, err := img.Resolve(Process{})
	want := Process{Args: []string{"/entry", "default"}, Env: []string{"PATH=/bin", "A=1"}, Dir: "/work", User: "1000:1001"}
	if err != nil || !reflect.DeepEqual(p, want) {
		t.Errorf("defaults: %+v, %v", p, err)
	}
	p, err = img.Resolve(Process{Args: []string{"x"}, Env: []string{"A=2", "B=3"}, Dir: "/tmp", User: "0:staff"})
	want = Process{Args: []string{"/entry", "x"}, Env: []string{"PATH=/bin", "A=2", "B=3"}, Dir: "/tmp", User: "0:50"}
	if err != nil || !reflect.DeepEqual(p, want) {
		t.Errorf("overrides: %+v, %v", p, err)
	}
	if _, err := img.Resolve(Process{User: "ghost"}); err == nil {
		t.Error("unknown user accepted")
	}
}

func TestImageLookup(t *testing.T) {
	s, img := testImage(t)
	for _, ref := range []string{"app", "team/app", "app:v1", "example.com/team/app:v1", img.ID[:8]} {
		if got, err := s.Image(ref); err != nil || got.ID != img.ID {
			t.Errorf("Image(%q): %v", ref, err)
		}
	}
	for _, ref := range []string{"ap", "app:v2", "pp"} {
		if _, err := s.Image(ref); err == nil {
			t.Errorf("Image(%q) matched", ref)
		}
	}
}
