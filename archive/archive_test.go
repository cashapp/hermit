package archive

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/alecthomas/assert/v2"
	"github.com/cashapp/hermit/manifest"
	"github.com/cashapp/hermit/redact"
	"github.com/cashapp/hermit/ui"
)

func TestRegularTarEntryWithLinkname(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)

	target := []byte("target content")
	assert.NoError(t, tw.WriteHeader(&tar.Header{
		Name:     "target",
		Mode:     0644,
		Typeflag: tar.TypeReg,
		Size:     int64(len(target)),
	}))
	_, err := tw.Write(target)
	assert.NoError(t, err)

	payload := []byte("regular file content")
	assert.NoError(t, tw.WriteHeader(&tar.Header{
		Name:     "regular",
		Mode:     0644,
		Typeflag: tar.TypeReg,
		Linkname: "target",
		Size:     int64(len(payload)),
	}))
	_, err = tw.Write(payload)
	assert.NoError(t, err)
	assert.NoError(t, tw.Close())

	p, _ := ui.NewForTesting()
	dest := t.TempDir()
	assert.NoError(t, extractPackageTarball(p.Task("extract"), bytes.NewReader(buf.Bytes()), dest, 0))

	info, err := os.Lstat(filepath.Join(dest, "regular"))
	assert.NoError(t, err)
	assert.True(t, info.Mode().IsRegular())
	contents, err := os.ReadFile(filepath.Join(dest, "regular"))
	assert.NoError(t, err)
	assert.Equal(t, payload, contents)
}

func TestExtractPackageTarballSkipsPaxGlobalHeader(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	// GitHub release tarballs start with a pax global header carrying the commit ID.
	assert.NoError(t, tw.WriteHeader(&tar.Header{
		Name:       "pax_global_header",
		Typeflag:   tar.TypeXGlobalHeader,
		PAXRecords: map[string]string{"comment": "0123456789abcdef0123456789abcdef01234567"},
	}))
	payload := []byte("binary content")
	assert.NoError(t, tw.WriteHeader(&tar.Header{
		Name:     "bin/tool",
		Mode:     0755,
		Typeflag: tar.TypeReg,
		Size:     int64(len(payload)),
	}))
	_, err := tw.Write(payload)
	assert.NoError(t, err)
	assert.NoError(t, tw.Close())

	p, _ := ui.NewForTesting()
	dest := t.TempDir()
	assert.NoError(t, extractPackageTarball(p.Task("extract"), bytes.NewReader(buf.Bytes()), dest, 0))

	_, err = os.Lstat(filepath.Join(dest, "pax_global_header"))
	assert.True(t, os.IsNotExist(err), "pax global header was extracted as a file")
	contents, err := os.ReadFile(filepath.Join(dest, "bin", "tool"))
	assert.NoError(t, err)
	assert.Equal(t, payload, contents)
}

func TestExtractRegularTarEntryWithLinkname(t *testing.T) {
	tmpDir := t.TempDir()
	t.Cleanup(func() {
		_ = makeWritable(tmpDir)
	})

	archivePath := filepath.Join(tmpDir, "regular-with-linkname.tar.gz")
	f, err := os.Create(archivePath)
	assert.NoError(t, err)
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)

	target := []byte("target content")
	assert.NoError(t, tw.WriteHeader(&tar.Header{
		Name:     "target",
		Mode:     0644,
		Typeflag: tar.TypeReg,
		Size:     int64(len(target)),
	}))
	_, err = tw.Write(target)
	assert.NoError(t, err)

	payload := []byte("regular file content")
	assert.NoError(t, tw.WriteHeader(&tar.Header{
		Name:     "regular",
		Mode:     0644,
		Typeflag: tar.TypeReg,
		Linkname: "target",
		Size:     int64(len(payload)),
	}))
	_, err = tw.Write(payload)
	assert.NoError(t, err)
	assert.NoError(t, tw.Close())
	assert.NoError(t, gw.Close())
	assert.NoError(t, f.Close())

	p, _ := ui.NewForTesting()
	dest := filepath.Join(tmpDir, "extracted")
	finalise, err := Extract(
		p.Task("extract"),
		archivePath,
		&manifest.Package{Dest: dest, Source: redact.URL(filepath.Base(archivePath))},
	)
	assert.NoError(t, err)
	assert.NoError(t, finalise())

	info, err := os.Lstat(filepath.Join(dest, "regular"))
	assert.NoError(t, err)
	assert.True(t, info.Mode().IsRegular())
	contents, err := os.ReadFile(filepath.Join(dest, "regular"))
	assert.NoError(t, err)
	assert.Equal(t, payload, contents)
}

func makeWritable(path string) error {
	return filepath.Walk(path, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		return os.Chmod(path, info.Mode()|0200) // Add write permission
	})
}

func TestExtract(t *testing.T) {
	tests := []struct {
		file     string
		expected []string
	}{
		{"archive.7z", []string{"darwin_exe", "linux_exe"}},
		{"archive.tar.bz2", []string{"darwin_exe", "linux_exe"}},
		{"archive.tar.gz", []string{"darwin_exe", "linux_exe"}},
		{"archive.tar.xz", []string{"darwin_exe", "linux_exe"}},
		{"archive.zip", []string{"darwin_exe", "linux_exe"}},
		{"darwin_exe", []string{"darwin_exe"}},
		{"linux_exe", []string{"linux_exe"}},
		{"darwin_exe.gz", []string{"darwin_exe"}},
		{"linux_exe.gz", []string{"linux_exe"}},
		{"bzip2_1.0.6-9.2_deb10u1_amd64.deb", []string{"/bin/bzip2"}},
		{"bzip2-1.0.6-13.el7.x86_64.rpm", []string{"/usr/bin/bzip2"}},
		{"directory", []string{"foo"}},
	}
	for _, test := range tests {
		t.Run(test.file, func(t *testing.T) {
			p, _ := ui.NewForTesting()

			tmpDir := t.TempDir()
			dest := filepath.Join(tmpDir, "extracted")
			t.Cleanup(func() {
				_ = makeWritable(tmpDir)
			})

			finalise, err := Extract(
				p.Task("extract"),
				filepath.Join("testdata", test.file),
				&manifest.Package{Dest: dest, Source: redact.URL(test.file)},
			)
			assert.NoError(t, err)
			assert.NoError(t, finalise())
			for _, expected := range test.expected {
				info, err := os.Stat(filepath.Join(dest, expected))
				assert.NoError(t, err)
				assert.True(t, info.Mode()&unix.S_IXUSR != 0, "is not executable")
			}
		})
	}
}

// TestLinkTraversal tests that extracting archives with symlinks or hardlinks pointing
// outside the destination directory fails and doesn't create any files outside the dest.
func TestLinkTraversal(t *testing.T) {
	tmpDir := t.TempDir()

	// Create a nested destination two levels deep so we can detect escapes
	// Structure: tmpDir/nested/extracted/
	nestedDir := filepath.Join(tmpDir, "nested")
	err := os.MkdirAll(nestedDir, 0750)
	assert.NoError(t, err)

	// Create the malicious tarball with both symlink and hardlink escapes
	maliciousTarball := filepath.Join(tmpDir, "malicious.tar.gz")
	f, err := os.Create(maliciousTarball)
	assert.NoError(t, err)

	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)

	// Add a regular file first
	err = tw.WriteHeader(&tar.Header{
		Name: "safe_file.txt",
		Mode: 0644,
		Size: 12,
	})
	assert.NoError(t, err)
	_, err = tw.Write([]byte("safe content"))
	assert.NoError(t, err)

	// Add a malicious symlink that points one directory up (escaping dest)
	err = tw.WriteHeader(&tar.Header{
		Name:     "evil_symlink",
		Mode:     0777,
		Typeflag: tar.TypeSymlink,
		Linkname: "../escape_marker",
	})
	assert.NoError(t, err)

	// Add a malicious hardlink that points one directory up (escaping dest)
	err = tw.WriteHeader(&tar.Header{
		Name:     "evil_hardlink",
		Mode:     0644,
		Typeflag: tar.TypeLink,
		Linkname: "../escape_marker",
	})
	assert.NoError(t, err)

	assert.NoError(t, tw.Close())
	assert.NoError(t, gw.Close())
	assert.NoError(t, f.Close())

	// Try to extract the malicious tarball into nested/extracted
	p, _ := ui.NewForTesting()
	dest := filepath.Join(nestedDir, "extracted")

	_, err = Extract(
		p.Task("extract"),
		maliciousTarball,
		&manifest.Package{Dest: dest, Source: "malicious.tar.gz"},
	)

	// Extraction should fail with an error about illegal link path
	assert.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "illegal") || strings.Contains(err.Error(), "symlink"),
		"expected error about illegal link path, got: %v", err)

	// Walk the entire tmpDir to verify nothing escaped
	// Only the tarball and nested directory should exist at tmpDir level
	err = filepath.Walk(tmpDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		// Get relative path from tmpDir
		relPath, err := filepath.Rel(tmpDir, path)
		if err != nil {
			return err
		}
		// Skip the root
		if relPath == "." {
			return nil
		}
		// Allow only: malicious.tar.gz, nested/, nested/extracted/
		// Nothing should exist in nested/ besides extracted/ (and its contents)
		allowedPrefixes := []string{"malicious.tar.gz", "nested"}
		allowed := false
		for _, prefix := range allowedPrefixes {
			if strings.HasPrefix(relPath, prefix) {
				allowed = true
				break
			}
		}
		assert.True(t, allowed, "unexpected file outside extraction directory: %s", path)
		// Specifically check that no "escape_marker" file was created
		assert.False(t, strings.Contains(relPath, "escape_marker"), "symlink/hardlink escape detected: %s", path)
		return nil
	})
	assert.NoError(t, err)
}

// TestLinkTraversalWithStrip tests that symlinks don't escape when strip is applied.
// Archive contains: foo/bar -> ../waz and foo/waz
// With strip=1, this becomes: bar -> ../waz which would escape if not handled properly.
func TestLinkTraversalWithStrip(t *testing.T) {
	tmpDir := t.TempDir()

	// Create a nested destination two levels deep so we can detect escapes
	nestedDir := filepath.Join(tmpDir, "nested")
	err := os.MkdirAll(nestedDir, 0750)
	assert.NoError(t, err)

	// Create tarball with internal symlink that escapes after stripping
	tarball := filepath.Join(tmpDir, "strip_escape.tar.gz")
	f, err := os.Create(tarball)
	assert.NoError(t, err)

	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)

	// Add foo/ directory
	err = tw.WriteHeader(&tar.Header{
		Name:     "foo/",
		Mode:     0755,
		Typeflag: tar.TypeDir,
	})
	assert.NoError(t, err)

	// Add foo/waz file (the symlink target)
	err = tw.WriteHeader(&tar.Header{
		Name: "foo/waz",
		Mode: 0644,
		Size: 11,
	})
	assert.NoError(t, err)
	_, err = tw.Write([]byte("waz content"))
	assert.NoError(t, err)

	// Add foo/bar -> ../waz symlink
	// After strip=1, this becomes bar -> ../waz which escapes!
	err = tw.WriteHeader(&tar.Header{
		Name:     "foo/bar",
		Mode:     0777,
		Typeflag: tar.TypeSymlink,
		Linkname: "../waz",
	})
	assert.NoError(t, err)

	assert.NoError(t, tw.Close())
	assert.NoError(t, gw.Close())
	assert.NoError(t, f.Close())

	// Try to extract with strip=1 into nested/extracted
	p, _ := ui.NewForTesting()
	dest := filepath.Join(nestedDir, "extracted")

	_, err = Extract(
		p.Task("extract"),
		tarball,
		&manifest.Package{Dest: dest, Source: "strip_escape.tar.gz", Strip: 1},
	)

	// Extraction should fail because the symlink escapes after stripping
	assert.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "illegal") || strings.Contains(err.Error(), "symlink"),
		"expected error about illegal link path, got: %v", err)

	// Walk to verify nothing escaped
	err = filepath.Walk(tmpDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		relPath, err := filepath.Rel(tmpDir, path)
		if err != nil {
			return err
		}
		if relPath == "." {
			return nil
		}
		// Should not find "waz" outside of nested/extracted
		if relPath == "waz" || relPath == "nested/waz" {
			t.Errorf("symlink escape detected: %s", path)
		}
		return nil
	})
	assert.NoError(t, err)
}

// TestZipInternalSymlink tests that relative symlinks pointing to sibling directories
// within the archive are allowed. This is the pattern used by packages like bats-core
// which contain test fixtures with symlinks like ../recursive/subsuite.
func TestZipInternalSymlink(t *testing.T) {
	tmpDir := t.TempDir()

	zipPath := filepath.Join(tmpDir, "internal_symlink.zip")
	f, err := os.Create(zipPath)
	assert.NoError(t, err)

	zw := zip.NewWriter(f)

	// Add directory: suite/recursive/
	_, err = zw.Create("suite/recursive/")
	assert.NoError(t, err)

	// Add file: suite/recursive/test.bats
	w, err := zw.Create("suite/recursive/test.bats")
	assert.NoError(t, err)
	_, err = w.Write([]byte("test content"))
	assert.NoError(t, err)

	// Add directory: suite/recursive/subsuite/
	_, err = zw.Create("suite/recursive/subsuite/")
	assert.NoError(t, err)

	// Add file: suite/recursive/subsuite/sub.bats
	w, err = zw.Create("suite/recursive/subsuite/sub.bats")
	assert.NoError(t, err)
	_, err = w.Write([]byte("sub content"))
	assert.NoError(t, err)

	// Add directory: suite/recursive_with_symlinks/
	_, err = zw.Create("suite/recursive_with_symlinks/")
	assert.NoError(t, err)

	// Add symlink: suite/recursive_with_symlinks/subsuite -> ../recursive/subsuite
	header := &zip.FileHeader{
		Name: "suite/recursive_with_symlinks/subsuite",
	}
	header.SetMode(os.ModeSymlink | 0777)
	w, err = zw.CreateHeader(header)
	assert.NoError(t, err)
	_, err = w.Write([]byte("../recursive/subsuite"))
	assert.NoError(t, err)

	assert.NoError(t, zw.Close())
	assert.NoError(t, f.Close())

	p, _ := ui.NewForTesting()
	dest := filepath.Join(tmpDir, "extracted")

	_, err = Extract(
		p.Task("extract"),
		zipPath,
		&manifest.Package{Dest: dest, Source: "internal_symlink.zip"},
	)
	assert.NoError(t, err, "internal symlinks within the archive should be allowed")

	// Verify the symlink was created and points to the right target
	target, err := os.Readlink(filepath.Join(dest, "suite", "recursive_with_symlinks", "subsuite"))
	assert.NoError(t, err)
	assert.Equal(t, "../recursive/subsuite", target)
}

// TestZipEscapingSymlink tests that symlinks in zip archives that escape
// the extraction root are rejected.
func TestZipEscapingSymlink(t *testing.T) {
	tmpDir := t.TempDir()

	zipPath := filepath.Join(tmpDir, "escaping_symlink.zip")
	f, err := os.Create(zipPath)
	assert.NoError(t, err)

	zw := zip.NewWriter(f)

	header := &zip.FileHeader{
		Name: "evil",
	}
	header.SetMode(os.ModeSymlink | 0777)
	w, err := zw.CreateHeader(header)
	assert.NoError(t, err)
	_, err = w.Write([]byte("../../etc/passwd"))
	assert.NoError(t, err)

	assert.NoError(t, zw.Close())
	assert.NoError(t, f.Close())

	p, _ := ui.NewForTesting()
	dest := filepath.Join(tmpDir, "extracted")

	_, err = Extract(
		p.Task("extract"),
		zipPath,
		&manifest.Package{Dest: dest, Source: "escaping_symlink.zip"},
	)
	assert.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "illegal symlink target"),
		"expected error about illegal symlink target, got: %v", err)
}

// TestSymlinkChainEscape ensures that extraction cannot be tricked into writing
// outside the destination via nested symlinks in the archive, and that any such
// archive is rejected without modifying files outside the destination.
func TestSymlinkChainEscape(t *testing.T) {
	tmpDir := t.TempDir()
	// Extraction unpacks into a temp dir alongside dest, so "../canary.txt" from there
	// lands in dest's parent.
	dest := filepath.Join(tmpDir, "extracted")
	canary := filepath.Join(tmpDir, "canary.txt")
	assert.NoError(t, os.WriteFile(canary, []byte("ORIGINAL"), 0600))

	tarball := filepath.Join(tmpDir, "chain.tar.gz")
	f, err := os.Create(tarball)
	assert.NoError(t, err)
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)

	symlink := func(name, target string) {
		assert.NoError(t, tw.WriteHeader(&tar.Header{
			Name: name, Typeflag: tar.TypeSymlink, Linkname: target, Mode: 0777,
		}))
	}
	symlink("a", ".")
	symlink("a/b", ".")
	symlink("a/b/c", ".")
	symlink("a/b/c/pwn", "../canary.txt")
	assert.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "a/b/c/pwn", Typeflag: tar.TypeReg, Mode: 0600, Size: int64(len("PWNED")),
	}))
	_, err = tw.Write([]byte("PWNED"))
	assert.NoError(t, err)
	assert.NoError(t, tw.Close())
	assert.NoError(t, gw.Close())
	assert.NoError(t, f.Close())

	p, _ := ui.NewForTesting()
	t.Cleanup(func() { _ = makeWritable(tmpDir) })
	_, err = Extract(
		p.Task("extract"),
		tarball,
		&manifest.Package{Dest: dest, Source: "chain.tar.gz"},
	)
	assert.Error(t, err)

	got, _ := os.ReadFile(canary)
	assert.Equal(t, "ORIGINAL", string(got), "canary outside dest must not be modified")
}

// TestSymlinkTargetComponentEscape covers the variant where a symlinked component
// appears in the symlink target itself rather than only in the parent path.
func TestSymlinkTargetComponentEscape(t *testing.T) {
	tmpDir := t.TempDir()
	dest := filepath.Join(tmpDir, "extracted")
	canary := filepath.Join(tmpDir, "canary.txt")
	assert.NoError(t, os.WriteFile(canary, []byte("ORIGINAL"), 0600))

	tarball := filepath.Join(tmpDir, "component.tar.gz")
	f, err := os.Create(tarball)
	assert.NoError(t, err)
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)

	symlink := func(name, target string) {
		assert.NoError(t, tw.WriteHeader(&tar.Header{
			Name: name, Typeflag: tar.TypeSymlink, Linkname: target, Mode: 0777,
		}))
	}
	symlink("x", ".")
	symlink("pwn", "x/../canary.txt")
	assert.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "pwn", Typeflag: tar.TypeReg, Mode: 0600, Size: int64(len("PWNED")),
	}))
	_, err = tw.Write([]byte("PWNED"))
	assert.NoError(t, err)
	assert.NoError(t, tw.Close())
	assert.NoError(t, gw.Close())
	assert.NoError(t, f.Close())

	p, _ := ui.NewForTesting()
	t.Cleanup(func() { _ = makeWritable(tmpDir) })
	_, err = Extract(
		p.Task("extract"),
		tarball,
		&manifest.Package{Dest: dest, Source: "component.tar.gz"},
	)
	assert.Error(t, err)

	got, _ := os.ReadFile(canary)
	assert.Equal(t, "ORIGINAL", string(got), "canary outside dest must not be modified")
}

// TestSymlinkChainEscapeOutOfOrder covers the ordering where the escaping link is
// written before the symlinked component that makes it escape, so the link looks
// harmlessly dangling at creation time and is only resolvable as an escape once the
// later component exists.
func TestSymlinkChainEscapeOutOfOrder(t *testing.T) {
	tmpDir := t.TempDir()
	dest := filepath.Join(tmpDir, "extracted")
	canary := filepath.Join(tmpDir, "canary.txt")
	assert.NoError(t, os.WriteFile(canary, []byte("ORIGINAL"), 0600))

	tarball := filepath.Join(tmpDir, "ooo.tar.gz")
	f, err := os.Create(tarball)
	assert.NoError(t, err)
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	symlink := func(name, target string) {
		assert.NoError(t, tw.WriteHeader(&tar.Header{
			Name: name, Typeflag: tar.TypeSymlink, Linkname: target, Mode: 0777,
		}))
	}
	// pwn is written first (x does not exist yet, so it looks dangling), then x -> .
	// is created, which makes pwn resolve above dest.
	symlink("pwn", "x/../canary.txt")
	symlink("x", ".")
	assert.NoError(t, tw.Close())
	assert.NoError(t, gw.Close())
	assert.NoError(t, f.Close())

	p, _ := ui.NewForTesting()
	t.Cleanup(func() { _ = makeWritable(tmpDir) })
	_, err = Extract(
		p.Task("extract"),
		tarball,
		&manifest.Package{Dest: dest, Source: "ooo.tar.gz"},
	)
	assert.Error(t, err)

	got, _ := os.ReadFile(canary)
	assert.Equal(t, "ORIGINAL", string(got), "canary outside dest must not be modified")
}

// TestMakeDestPathStripBypass checks the shared path computation used by all
// extractors (tar, zip, 7z, rpm) keeps extracted paths within the destination,
// including after strip is applied, and that a legitimate path still works.
func TestMakeDestPathStripBypass(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dest")

	_, err := makeDestPath(dest, "p/q/../../victim/PWNED", 2)
	assert.Error(t, err, "path that resolves outside dest after strip must be rejected")

	err = sanitizeExtractPath("../dest-evil/x", dest)
	assert.Error(t, err, "path that only shares the dest name prefix must be rejected")

	// A legitimate stripped path is still accepted.
	got, err := makeDestPath(dest, "top/bin/tool", 1)
	assert.NoError(t, err)
	assert.Equal(t, filepath.Join(dest, "bin", "tool"), got)
}

// TestStripBypassRegularFile checks that a regular-file entry cannot be written
// outside the destination when strip is applied.
func TestStripBypassRegularFile(t *testing.T) {
	tmpDir := t.TempDir()
	dest := filepath.Join(tmpDir, "extracted")
	canary := filepath.Join(tmpDir, "canary.txt")
	assert.NoError(t, os.WriteFile(canary, []byte("ORIGINAL"), 0600))

	tarball := filepath.Join(tmpDir, "strip.tar.gz")
	f, err := os.Create(tarball)
	assert.NoError(t, err)
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	assert.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "p/q/../../canary.txt", Typeflag: tar.TypeReg, Mode: 0600, Size: int64(len("PWNED")),
	}))
	_, err = tw.Write([]byte("PWNED"))
	assert.NoError(t, err)
	assert.NoError(t, tw.Close())
	assert.NoError(t, gw.Close())
	assert.NoError(t, f.Close())

	p, _ := ui.NewForTesting()
	t.Cleanup(func() { _ = makeWritable(tmpDir) })
	_, err = Extract(
		p.Task("extract"),
		tarball,
		&manifest.Package{Dest: dest, Source: "strip.tar.gz", Strip: 2},
	)
	assert.Error(t, err)

	got, _ := os.ReadFile(canary)
	assert.Equal(t, "ORIGINAL", string(got), "canary outside dest must not be modified")
}

// TestHardLinkWithStrip checks that a hard link's target is stripped the same
// way as its name, so the link resolves to the extracted file.
func TestHardLinkWithStrip(t *testing.T) {
	tmpDir := t.TempDir()
	dest := filepath.Join(tmpDir, "extracted")

	tarball := filepath.Join(tmpDir, "hardlink.tar.gz")
	f, err := os.Create(tarball)
	assert.NoError(t, err)
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	assert.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "pkg/bin/a", Typeflag: tar.TypeReg, Mode: 0700, Size: int64(len("hello")),
	}))
	_, err = tw.Write([]byte("hello"))
	assert.NoError(t, err)
	assert.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "pkg/bin/b", Typeflag: tar.TypeLink, Linkname: "pkg/bin/a", Mode: 0700,
	}))
	assert.NoError(t, tw.Close())
	assert.NoError(t, gw.Close())
	assert.NoError(t, f.Close())

	p, _ := ui.NewForTesting()
	t.Cleanup(func() { _ = makeWritable(tmpDir) })
	_, err = Extract(
		p.Task("extract"),
		tarball,
		&manifest.Package{Dest: dest, Source: "hardlink.tar.gz", Strip: 1},
	)
	assert.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(dest, "bin", "b"))
	assert.NoError(t, err)
	assert.Equal(t, "hello", string(got))
}
