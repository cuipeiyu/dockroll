package bundle

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	MaxFiles     = 50000
	MaxTotalSize = int64(4 << 30)
)

// defaultDir is where add stages files locally: a per-UID private directory so
// concurrent users on the same machine (e.g. a shared CI runner) never share
// or read each other's staged files.
func defaultDir() string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("dockroll-bundle-%d", os.Getuid()))
}

// defaultMetaPath is the bundle metadata file kept outside the bundle dir.
func defaultMetaPath() string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("bundle-meta-%d", os.Getuid()))
}

var (
	// Content ids are the sha1 digest of the deterministic gzip tar archive,
	// written as sha1:<40 hex>. The algorithm name is the prefix so a receiver
	// can pick the matching digest to verify the archive. Legacy random ids
	// (timestamp + random suffix) stay valid so existing metadata and
	// directories keep working, as do other supported algorithm prefixes.
	idRe           = regexp.MustCompile(`^(sha1:[0-9a-f]{40}|sha256:[0-9a-f]{64}|[A-Za-z0-9][A-Za-z0-9._-]{0,63})$`)
	submissionIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)
	shaRe          = regexp.MustCompile(`^[0-9a-f]{64}$`)
	hexRe          = regexp.MustCompile(`^[0-9a-f]+$`)
	validKinds     = map[string]bool{"nginx": true, "deploy": true}
)

type File struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type Meta struct {
	ID           string `json:"id"`
	SubmissionID string `json:"submission_id,omitempty"`
	Kind         string `json:"kind"`
	CreatedAt    string `json:"created_at"`
	Files        []File `json:"files"`
}

// ArchivePath returns the path of the staged archive for a bundle dir.
func ArchivePath(dir string) string { return filepath.Join(dir, ".archive.tgz") }

// WriteArchiveToFile writes the deterministic archive to a file and returns
// its size and content id. The CLI stages the archive once during `add` and
// uploads/skips it during `push`.
func WriteArchiveToFile(dir string, meta Meta, archivePath string) (int64, string, error) {
	if err := meta.Validate(); err != nil {
		return 0, "", err
	}
	tmp := archivePath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, "", err
	}
	h := sha1.New()
	werr := WriteArchive(dir, meta, io.MultiWriter(f, h))
	closeErr := f.Close()
	if werr != nil || closeErr != nil {
		_ = os.Remove(tmp)
		return 0, "", errors.Join(werr, closeErr)
	}
	if err := os.Rename(tmp, archivePath); err != nil {
		_ = os.Remove(tmp)
		return 0, "", err
	}
	fi, err := os.Stat(archivePath)
	if err != nil {
		return 0, "", err
	}
	return fi.Size(), "sha1:" + hex.EncodeToString(h.Sum(nil)), nil
}

// NewID is only used for task ids (deploy / nginx-apply tasks). Bundle ids
// are content hashes computed by the CLI at push time.
func NewID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return time.Now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b[:])
}

// NewSubmissionID creates a stable idempotency key for one staged push.
func NewSubmissionID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(b[:])
}

// ContentID derives the bundle id from the deterministic gzip tar archive of
// the bundle: the sha1 digest prefixed with its algorithm name (sha1:<hex>).
// File order in the archive follows meta.Files (sorted by path), tar headers
// carry no timestamps, and gzip writes no header timestamp, so the same file
// set always yields the same bytes and therefore the same id.
func ContentID(archive []byte) string {
	sum := sha1.Sum(archive)
	return "sha1:" + hex.EncodeToString(sum[:])
}

// DigestScheme splits an algorithm-prefixed id ("sha1:<hex>") into the
// algorithm name and its hex digest so the receiver can verify an uploaded
// archive with the matching digest. A legacy random id carries no digest and
// returns "" with a nil error. Unsupported algorithms are rejected.
func DigestScheme(id string) (scheme, sum string, err error) {
	i := strings.IndexByte(id, ':')
	if i < 0 {
		return "", "", nil // legacy random id: no digest
	}
	if i == 0 {
		return "", "", fmt.Errorf("invalid digest scheme in bundle id %q", id)
	}
	scheme = id[:i]
	sum = id[i+1:]
	if scheme != "sha1" && scheme != "sha256" {
		return "", "", fmt.Errorf("unsupported digest algorithm %q in bundle id (want sha1 or sha256)", scheme)
	}
	wantLen := 40
	if scheme == "sha256" {
		wantLen = 64
	}
	if len(sum) != wantLen || !hexRe.MatchString(sum) {
		return "", "", fmt.Errorf("invalid %s digest in bundle id %q", scheme, id)
	}
	return scheme, sum, nil
}

// VerifyArchiveDigest checks the id's digest scheme against the archive bytes.
func VerifyArchiveDigest(id string, archive []byte) error {
	scheme, want, err := DigestScheme(id)
	if err != nil {
		return err
	}
	if scheme == "" || want == "" {
		return nil // legacy id: no content digest to check
	}
	var got string
	switch scheme {
	case "sha1":
		sum := sha1.Sum(archive)
		got = hex.EncodeToString(sum[:])
	case "sha256":
		sum := sha256.Sum256(archive)
		got = hex.EncodeToString(sum[:])
	default:
		return fmt.Errorf("unsupported digest algorithm %q", scheme)
	}
	if got != want {
		return fmt.Errorf("archive digest mismatch: id says %s:%s, archive is %s:%s", scheme, want, scheme, got)
	}
	return nil
}

// CleanPath normalizes and validates an in-bundle relative path.
func CleanPath(p string) (string, error) {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimPrefix(p, "./")
	clean := path.Clean(p)
	if clean == "." || clean == "" {
		return "", fmt.Errorf("empty bundle path")
	}
	if strings.HasPrefix(clean, "/") || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("bundle path %q escapes the bundle", p)
	}
	return clean, nil
}

// ValidID reports whether id is an acceptable bundle id. Content ids are
// "<algorithm>:<hex>" and only the supported algorithms accepted by
// DigestScheme are allowed; anything else is a legacy plain id (no colon).
func ValidID(id string) bool {
	if strings.Contains(id, ":") {
		_, _, err := DigestScheme(id)
		return err == nil
	}
	return idRe.MatchString(id)
}

// ValidSubmissionID reports whether id is a canonical submission id.
func ValidSubmissionID(id string) bool {
	return submissionIDRe.MatchString(id)
}

// Validate checks the metadata before any upload is accepted.
func (m Meta) Validate() error {
	if !ValidID(m.ID) {
		return fmt.Errorf("invalid bundle id %q", m.ID)
	}
	if m.SubmissionID != "" && !submissionIDRe.MatchString(m.SubmissionID) {
		return fmt.Errorf("invalid submission id %q", m.SubmissionID)
	}
	if !validKinds[m.Kind] {
		return fmt.Errorf("invalid bundle kind %q (want nginx or deploy)", m.Kind)
	}
	if len(m.Files) == 0 {
		return errors.New("bundle is empty")
	}
	if len(m.Files) > MaxFiles {
		return fmt.Errorf("too many files in bundle (limit %d)", MaxFiles)
	}
	seen := map[string]bool{}
	var total int64
	for _, f := range m.Files {
		clean, err := CleanPath(f.Path)
		if err != nil {
			return err
		}
		if clean != f.Path {
			return fmt.Errorf("bundle path %q is not normalized (want %q)", f.Path, clean)
		}
		if seen[f.Path] {
			return fmt.Errorf("duplicate bundle path %q", f.Path)
		}
		seen[f.Path] = true
		if f.Size < 0 {
			return fmt.Errorf("bundle file %q has negative size", f.Path)
		}
		if !shaRe.MatchString(strings.ToLower(f.SHA256)) {
			return fmt.Errorf("bundle file %q has invalid sha256", f.Path)
		}
		total += f.Size
		if total > MaxTotalSize {
			return fmt.Errorf("bundle too large (limit %d bytes)", MaxTotalSize)
		}
	}
	return nil
}

// LoadMeta reads a bundle-meta file.
func LoadMeta(metaPath string) (Meta, error) {
	var m Meta
	data, err := os.ReadFile(metaPath)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("parse %s: %w", metaPath, err)
	}
	if err := m.Validate(); err != nil {
		return m, err
	}
	return m, nil
}

// SaveMeta writes bundle-meta atomically.
func SaveMeta(metaPath string, m Meta) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(metaPath), 0o700); err != nil {
		return err
	}
	tmp := metaPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, metaPath)
}

// Dir returns the local bundle directory (overridable for tests).
func Dir() string {
	if v := strings.TrimSpace(os.Getenv("DOCKROLL_BUNDLE_DIR")); v != "" {
		return v
	}
	return defaultDir()
}

// MetaFile returns the local bundle-meta path (overridable for tests).
func MetaFile() string {
	if v := strings.TrimSpace(os.Getenv("DOCKROLL_BUNDLE_META")); v != "" {
		return v
	}
	return defaultMetaPath()
}

// Add stages the given files or directories (by basename) into the local
// bundle and updates bundle-meta. It is a pure local operation.
func Add(kind string, paths []string) (Meta, error) {
	return AddTo(Dir(), MetaFile(), kind, paths)
}

// AddTo is Add with an explicit bundle/meta path.
func AddTo(dir, metaPath, kind string, paths []string) (Meta, error) {
	if !validKinds[kind] {
		return Meta{}, fmt.Errorf("invalid bundle kind %q", kind)
	}
	if len(paths) == 0 {
		return Meta{}, errors.New("add requires at least one file or directory")
	}
	var meta Meta
	if _, err := os.Stat(metaPath); err == nil {
		loaded, lerr := LoadMeta(metaPath)
		if lerr != nil {
			// A corrupt/old meta is rebuilt from scratch.
			meta = Meta{}
		} else {
			meta = loaded
			if meta.Kind != kind {
				return Meta{}, fmt.Errorf("current bundle %s is for %s; push it first or remove %s", meta.ID, meta.Kind, metaPath)
			}
		}
	}
	if meta.ID == "" {
		// Local staging id; push replaces it with the archive content id.
		meta = Meta{ID: "staging-" + NewID(), Kind: kind, CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	}
	submissionID := NewSubmissionID()
	if submissionID == "" {
		return Meta{}, errors.New("generate submission id: secure random source unavailable")
	}
	meta.SubmissionID = submissionID
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Meta{}, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return Meta{}, err
	}
	files := map[string]File{}
	for _, f := range meta.Files {
		files[f.Path] = f
	}
	addOne := func(src, rel string) error {
		clean, err := CleanPath(rel)
		if err != nil {
			return err
		}
		dst := filepath.Join(dir, filepath.FromSlash(clean))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		in, err := os.Open(src)
		if err != nil {
			return err
		}
		tmp := dst + ".tmp"
		out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			in.Close()
			return err
		}
		h := sha256.New()
		n, cerr := io.Copy(io.MultiWriter(out, h), in)
		in.Close()
		closeErr := out.Close()
		if err := errors.Join(cerr, closeErr); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		if err := os.Rename(tmp, dst); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		files[clean] = File{Path: clean, Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}
		return nil
	}
	for _, p := range paths {
		info, err := os.Lstat(p)
		if err != nil {
			return Meta{}, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return Meta{}, fmt.Errorf("%s: symlinks are not supported", p)
		}
		if info.IsDir() {
			base := filepath.Base(filepath.Clean(p))
			err := filepath.WalkDir(p, func(cur string, d os.DirEntry, werr error) error {
				if werr != nil {
					return werr
				}
				if d.IsDir() {
					return nil
				}
				if d.Name() == ".DS_Store" || d.Name() == "Thumbs.db" {
					return nil
				}
				if !d.Type().IsRegular() {
					return fmt.Errorf("%s is not a regular file (symlinks and specials are not supported)", cur)
				}
				rel, rerr := filepath.Rel(p, cur)
				if rerr != nil {
					return rerr
				}
				return addOne(cur, filepath.Join(base, rel))
			})
			if err != nil {
				return Meta{}, err
			}
			continue
		}
		if !info.Mode().IsRegular() {
			return Meta{}, fmt.Errorf("%s is not a regular file", p)
		}
		if err := addOne(p, filepath.Base(filepath.Clean(p))); err != nil {
			return Meta{}, err
		}
	}
	meta.Files = make([]File, 0, len(files))
	for _, f := range files {
		meta.Files = append(meta.Files, f)
	}
	sort.Slice(meta.Files, func(i, j int) bool { return meta.Files[i].Path < meta.Files[j].Path })
	if err := meta.Validate(); err != nil {
		return Meta{}, err
	}
	if err := SaveMeta(metaPath, meta); err != nil {
		return Meta{}, err
	}
	return meta, nil
}

// Clear removes the local bundle directory and bundle-meta.
func Clear(dir, metaPath string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.Remove(metaPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// WriteArchive packages the bundle directory into a gzip-compressed tar
// stream written to w, containing only the files listed in meta.Files. It
// streams file contents so large bundles are never buffered in memory.
func WriteArchive(dir string, meta Meta, w io.Writer) error {
	if err := meta.Validate(); err != nil {
		return err
	}
	// Deterministic archive: files are already sorted by path, tar headers
	// carry no timestamps and gzip writes no header timestamp, so the same
	// file set always produces identical bytes (the archive sha1 is the
	// bundle id, written as sha1:<hex>).
	gw := gzip.NewWriter(w)
	gw.ModTime = time.Time{}
	tw := tar.NewWriter(gw)
	for _, f := range meta.Files {
		src := filepath.Join(dir, filepath.FromSlash(f.Path))
		in, err := os.Open(src)
		if err != nil {
			return err
		}
		hdr := &tar.Header{Name: f.Path, Mode: 0o644, Size: f.Size, Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			in.Close()
			return err
		}
		_, copyErr := io.Copy(tw, in)
		closeErr := in.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gw.Close()
}

// ExtractAndVerify unpacks an archive stream into dest and verifies every
// extracted file against meta. The destination must not contain unlisted
// files, symlinks or specials after extraction; the exact file set, sizes and
// sha256 hashes must match meta.
func ExtractAndVerify(meta Meta, r io.Reader, dest string) error {
	if err := meta.Validate(); err != nil {
		return err
	}
	want := make(map[string]File, len(meta.Files))
	for _, f := range meta.Files {
		want[f.Path] = f
	}
	br := bufio.NewReaderSize(r, 64<<10)
	var tr *tar.Reader
	magic, _ := br.Peek(2)
	if len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return fmt.Errorf("read gzip stream: %w", err)
		}
		defer gz.Close()
		tr = tar.NewReader(gz)
	} else {
		tr = tar.NewReader(br)
	}
	seen := map[string]bool{}
	var total int64
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar: %w", err)
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			return fmt.Errorf("entry %q is not a regular file; links and specials are rejected", hdr.Name)
		}
		clean, cerr := CleanPath(hdr.Name)
		if cerr != nil {
			return fmt.Errorf("entry %q: %w", hdr.Name, cerr)
		}
		if clean != hdr.Name {
			return fmt.Errorf("entry %q is not normalized (want %q)", hdr.Name, clean)
		}
		exp, ok := want[clean]
		if !ok {
			return fmt.Errorf("entry %q is not listed in bundle-meta", clean)
		}
		if seen[clean] {
			return fmt.Errorf("duplicate entry %q", clean)
		}
		seen[clean] = true
		total += hdr.Size
		if total > MaxTotalSize {
			return fmt.Errorf("upload too large (limit %d bytes)", MaxTotalSize)
		}
		// Reject size mismatches before touching the disk so a crafted tar
		// header cannot make us write more bytes than the manifest declares.
		if hdr.Size != exp.Size {
			return fmt.Errorf("file %q size mismatch: archive header %d, manifest %d", clean, hdr.Size, exp.Size)
		}
		target := filepath.Join(dest, filepath.FromSlash(clean))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		h := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(f, h), io.LimitReader(tr, exp.Size+1))
		closeErr := f.Close()
		if err := errors.Join(copyErr, closeErr); err != nil {
			return err
		}
		if n != exp.Size {
			return fmt.Errorf("file %q size mismatch: got %d, manifest %d", clean, n, exp.Size)
		}
		if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, exp.SHA256) {
			return fmt.Errorf("file %q hash mismatch", clean)
		}
	}
	for p := range want {
		if !seen[p] {
			return fmt.Errorf("bundle file %q missing from upload", p)
		}
	}
	return nil
}
