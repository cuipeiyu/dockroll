package bundle

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fileSum(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestArchiveDeterministicAndContentID(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "b")
	writeFile(t, filepath.Join(dir, "a.conf"), "A")
	writeFile(t, filepath.Join(dir, "dir", "b.conf"), "B")
	meta := Meta{ID: "staging-1", Kind: "nginx", Files: []File{
		{Path: "dir/b.conf", Size: 1, SHA256: fileSum("B")},
		{Path: "a.conf", Size: 1, SHA256: fileSum("A")},
	}}
	var a, b bytes.Buffer
	if err := WriteArchive(dir, meta, &a); err != nil {
		t.Fatal(err)
	}
	if err := WriteArchive(dir, meta, &b); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a.Bytes(), b.Bytes()) {
		t.Fatal("archive must be deterministic")
	}
	id := string(ContentID(a.Bytes()))
	sum := sha1.Sum(a.Bytes())
	want := "sha1:" + hex.EncodeToString(sum[:])
	if id != want {
		t.Fatalf("content id = %q, want %q", id, want)
	}
	if !ValidID(id) {
		t.Fatal("content id must be a valid meta id")
	}
	if !strings.HasPrefix(id, "sha1:") || len(id) != len("sha1:")+40 {
		t.Fatalf("content id = %q", id)
	}
	// DigestScheme picks the algorithm from the id prefix.
	scheme, hexSum, err := DigestScheme(id)
	if err != nil || scheme != "sha1" || hexSum != hex.EncodeToString(sum[:]) {
		t.Fatalf("DigestScheme(%q) = %q %q %v", id, scheme, hexSum, err)
	}
	if !ValidID("sha256:" + strings.Repeat("a", 64)) {
		t.Fatal("sha256-prefixed id should be accepted")
	}
	if ValidID("md5:"+strings.Repeat("a", 32)) || ValidID("sha1:xyz") || ValidID("sha1:"+strings.Repeat("a", 39)) || ValidID("sha1:"+strings.Repeat("a", 41)) || ValidID(":abc") {
		t.Fatal("invalid digest ids must be rejected")
	}
	if !ValidID("012030-100000-deadbeef") {
		t.Fatal("legacy random ids must stay valid")
	}
	// Metadata JSON keeps ID untouched.
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	var back Meta
	if err := json.Unmarshal(raw, &back); err != nil || back.ID != "staging-1" {
		t.Fatalf("meta round trip = %+v err=%v", back, err)
	}
}

func TestWriteArchiveToFileMatchesStream(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "b")
	writeFile(t, filepath.Join(dir, "x.conf"), "X")
	meta := Meta{ID: "staging-2", Kind: "nginx", Files: []File{{Path: "x.conf", Size: 1, SHA256: fileSum("X")}}}
	archivePath := filepath.Join(tmp, ".archive.tgz")
	size, id, err := WriteArchiveToFile(dir, meta, archivePath)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(archivePath)
	if err != nil || int64(len(data)) != size {
		t.Fatalf("archive size=%d len=%d err=%v", size, len(data), err)
	}
	if string(ContentID(data)) != id {
		t.Fatalf("ids differ: %s vs %s", ContentID(data), id)
	}
	// Second write keeps the same bytes and id.
	_, id2, err := WriteArchiveToFile(dir, meta, archivePath)
	if err != nil || id2 != id {
		t.Fatalf("second write id=%s err=%v", id2, err)
	}
}
