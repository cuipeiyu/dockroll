package bundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAddBasenameAndFolderRules(t *testing.T) {
	tmp := t.TempDir()
	bundleDir := filepath.Join(tmp, "bundle")
	metaPath := filepath.Join(tmp, "bundle-meta")
	src := filepath.Join(tmp, "src")
	writeFile(t, filepath.Join(src, "a.conf"), "A")
	writeFile(t, filepath.Join(src, "sub", "b.txt"), "B")
	writeFile(t, filepath.Join(src, "conf.d", "site.conf"), "S")

	meta, err := AddTo(bundleDir, metaPath, "nginx", []string{
		filepath.Join(src, "a.conf"),
		filepath.Join(src, "conf.d"),
	})
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]bool{}
	for _, f := range meta.Files {
		paths[f.Path] = true
	}
	if !paths["a.conf"] || !paths["conf.d/site.conf"] || len(meta.Files) != 2 {
		t.Fatalf("files = %+v", meta.Files)
	}
	if meta.ID == "" || meta.Kind != "nginx" {
		t.Fatalf("meta = %+v", meta)
	}
	if !ValidID(meta.ID) {
		t.Fatalf("staging id %q must be valid", meta.ID)
	}
	// Second add appends to the same bundle and later entries overwrite.
	writeFile(t, filepath.Join(src, "a.conf"), "A2")
	meta2, err := AddTo(bundleDir, metaPath, "nginx", []string{filepath.Join(src, "a.conf")})
	if err != nil {
		t.Fatal(err)
	}
	if meta2.ID != meta.ID {
		t.Fatalf("id changed: %s -> %s", meta.ID, meta2.ID)
	}
	data, err := os.ReadFile(filepath.Join(bundleDir, "a.conf"))
	if err != nil || string(data) != "A2" {
		t.Fatalf("overwritten content = %q err=%v", data, err)
	}
	// Kind conflict is rejected while a bundle is pending.
	if _, err := AddTo(bundleDir, metaPath, "deploy", []string{filepath.Join(src, "a.conf")}); err == nil {
		t.Fatal("expected kind mismatch error")
	}
}

func TestAddRejectsSymlink(t *testing.T) {
	tmp := t.TempDir()
	link := filepath.Join(tmp, "leak.conf")
	if err := os.Symlink("/etc/passwd", link); err != nil {
		t.Fatal(err)
	}
	if _, err := AddTo(filepath.Join(tmp, "b"), filepath.Join(tmp, "m"), "nginx", []string{link}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink rejection, got %v", err)
	}
}

func TestArchiveAndVerifyRoundTrip(t *testing.T) {
	tmp := t.TempDir()
	bundleDir := filepath.Join(tmp, "bundle")
	metaPath := filepath.Join(tmp, "bundle-meta")
	src := filepath.Join(tmp, "src")
	writeFile(t, filepath.Join(src, "conf.d", "a.conf"), "server {}")
	meta, err := AddTo(bundleDir, metaPath, "nginx", []string{filepath.Join(src, "conf.d")})
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := WriteArchive(bundleDir, meta, &archive); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(tmp, "upload")
	if err := ExtractAndVerify(meta, bytes.NewReader(archive.Bytes()), dest); err != nil {
		t.Fatalf("verify: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "conf.d", "a.conf"))
	if err != nil || string(got) != "server {}" {
		t.Fatalf("extracted = %q err=%v", got, err)
	}

	// Tampered content must fail hash verification.
	badMeta := meta
	badMeta.Files = append([]File{}, meta.Files...)
	badMeta.Files[0].SHA256 = strings.Repeat("0", 64)
	if err := ExtractAndVerify(badMeta, bytes.NewReader(archive.Bytes()), filepath.Join(tmp, "u2")); err == nil || !strings.Contains(err.Error(), "hash mismatch") {
		t.Fatalf("expected hash mismatch, got %v", err)
	}

	// Missing manifest file must fail.
	missing := meta
	missing.Files = append(append([]File{}, meta.Files...), File{Path: "conf.d/missing.conf", Size: 1, SHA256: strings.Repeat("a", 64)})
	if err := ExtractAndVerify(missing, bytes.NewReader(archive.Bytes()), filepath.Join(tmp, "u3")); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("expected missing file error, got %v", err)
	}
}

func TestMetaValidateRejectsBadPaths(t *testing.T) {
	base := Meta{ID: "id1", Kind: "nginx", Files: []File{{Path: "a.conf", Size: 1, SHA256: strings.Repeat("a", 64)}}}
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"../x", "/abs/x", "a/../b", "", "a//b"} {
		m := base
		m.Files = []File{{Path: bad, Size: 1, SHA256: strings.Repeat("a", 64)}}
		if err := m.Validate(); err == nil {
			t.Fatalf("path %q should be rejected", bad)
		}
	}
	m := base
	m.Kind = "other"
	if err := m.Validate(); err == nil {
		t.Fatal("bad kind should be rejected")
	}
}

func TestExtractRejectsHeaderSizeBeforeWriting(t *testing.T) {
	tmp := t.TempDir()
	// Manifest claims a 1-byte file; the tar header lies and claims 4 bytes.
	meta := Meta{ID: "id1", Kind: "nginx", Files: []File{{Path: "a.conf", Size: 1, SHA256: strings.Repeat("a", 64)}}}
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	if err := tw.WriteHeader(&tar.Header{Name: "a.conf", Mode: 0o644, Size: 4, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("abcd")); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gw.Close()
	dest := filepath.Join(tmp, "dest")
	err := ExtractAndVerify(meta, bytes.NewReader(buf.Bytes()), dest)
	if err == nil || !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("expected size mismatch, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dest, "a.conf")); !os.IsNotExist(statErr) {
		t.Fatalf("mismatched entry must not be written to disk: %v", statErr)
	}
}
