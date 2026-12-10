package cache

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/cashapp/hermit/errors"
	"github.com/cashapp/hermit/redact"
	"github.com/cashapp/hermit/ui"
	"github.com/cashapp/hermit/util"
)

type gitSource struct {
	URL    redact.URL
	runner util.CommandRunner
}

func (s *gitSource) OpenLocal(c *Cache, checksum string) (*os.File, error) {
	f, err := os.Open(c.Path(checksum, s.URL))
	return f, errors.WithStack(err)
}

func (s *gitSource) Download(b *ui.Task, cache *Cache, checksum string) (string, string, string, error) {
	base := BasePath(checksum, s.URL)
	checkoutDir := filepath.Join(cache.root, base)
	repo, tag, err := parseGitURL(s.URL)
	if err != nil {
		return "", "", "", err
	}
	pinned := false
	if isFullGitSHA(tag) {
		// A full-hex name may still be a valid branch or tag name. Only treat
		// it as a commit pin when the remote does not advertise a ref with
		// that exact name, preserving prior "git clone --branch" behaviour.
		advertised, aerr := s.resolveAdvertisedRef(b, repo, tag)
		if aerr != nil {
			return "", "", "", aerr
		}
		pinned = advertised == ""
	}
	// Other processes treat an existing checkout as cached and copy it without
	// waiting for this download, so clone into a temporary directory and move
	// the complete checkout into place.
	if err := os.MkdirAll(filepath.Dir(checkoutDir), 0700); err != nil {
		return "", "", "", errors.WithStack(err)
	}
	tmpDir, err := os.MkdirTemp(filepath.Dir(checkoutDir), filepath.Base(checkoutDir)+".*.hermit.tmp.download")
	if err != nil {
		return "", "", "", errors.WithStack(err)
	}
	defer os.RemoveAll(tmpDir)
	if pinned {
		err = s.checkoutGitCommit(b, cache.root, repo, tag, tmpDir)
	} else {
		args := redact.Args(util.GitArgs("clone", "--depth=1")...)
		if tag != "" {
			args = append(args, redact.Plain("--branch="+tag))
		}
		args = append(args, redact.Plain("--"), repo, redact.Plain(tmpDir))
		err = s.runner.RunInDir(b, cache.root, args...)
	}
	if err != nil {
		return "", "", "", errors.WithStack(err)
	}

	etag, err := s.checkoutHead(b, tmpDir)
	if err != nil {
		return "", "", "", errors.WithStack(err)
	}
	if err := s.installCheckout(b, tmpDir, checkoutDir, etag); err != nil {
		return "", "", "", errors.WithStack(err)
	}
	return checkoutDir, etag, "", nil
}

func (s *gitSource) checkoutHead(b *ui.Task, dir string) (string, error) {
	bts, err := s.runner.CaptureInDir(b, dir, redact.Args("git", "rev-parse", "HEAD")...)
	if err != nil {
		return "", errors.WithStack(err)
	}
	return strings.TrimSpace(string(bts)), nil
}

// installCheckout moves the checkout of commit etag in tmpDir to dest.
//
// A checkout of the same commit already at dest came from a concurrent
// download, and other processes may be copying from it, so it is kept. A
// checkout of another commit is an older channel version, which is replaced.
func (s *gitSource) installCheckout(b *ui.Task, tmpDir, dest, etag string) error {
	err := os.Rename(tmpDir, dest)
	if !errors.Is(err, fs.ErrExist) {
		return errors.WithStack(err)
	}
	if existing, err := s.checkoutHead(b, dest); err == nil && existing == etag {
		return nil
	}
	// Move the old checkout aside so that dest is missing only between two renames.
	old := tmpDir + ".old"
	if err := os.Rename(dest, old); err != nil {
		return errors.WithStack(err)
	}
	defer os.RemoveAll(old)
	return errors.WithStack(os.Rename(tmpDir, dest))
}

func (s *gitSource) ETag(b *ui.Task) (etag string, err error) {
	repo, tag, err := parseGitURL(s.URL)
	if err != nil {
		return "", err
	}
	if isFullGitSHA(tag) {
		advertised, err := s.resolveAdvertisedRef(b, repo, tag)
		if err != nil {
			return "", errors.Wrap(err, s.URL.String())
		}
		if advertised != "" {
			return advertised, nil
		}
		// Not an advertised branch or tag, so it is a pinned commit, which is
		// immutable and its own ETag.
		return tag, nil
	}
	if tag == "" {
		tag = "HEAD"
	}
	// For an annotated tag ls-remote reports the tag object, and the commit it
	// points to only under "<ref>^{}". Checkouts record the commit, so ask for
	// both.
	args := append(redact.Args(util.GitArgs("ls-remote", "--")...), repo, redact.Plain(tag), redact.Plain(tag+"^{}"))
	bts, err := s.runner.CaptureInDir(b, "", args...)
	if err != nil {
		return "", errors.Wrap(err, s.URL.String())
	}
	str := string(bts)
	lines := strings.Split(strings.TrimSpace(str), "\n")
	sha, ref, ok := strings.Cut(lines[0], "\t")
	if ok && len(lines) == 2 {
		peeled, peeledRef, _ := strings.Cut(lines[1], "\t")
		if peeledRef == ref+"^{}" {
			return peeled, nil
		}
	}
	if !ok || len(lines) != 1 {
		return "", errors.Errorf("invalid HEAD: %s", str)
	}

	return sha, nil
}

func (s *gitSource) Validate() error {
	_, err := s.lsRemote(nil)
	return errors.Wrap(err, "error getting remote HEAD")
}

func (s *gitSource) lsRemote(log ui.Logger) ([]byte, error) {
	repo, tag, err := parseGitURL(s.URL)
	if err != nil {
		return nil, err
	}
	if tag == "" || isFullGitSHA(tag) {
		tag = "HEAD"
	}
	args := append(redact.Args(util.GitArgs("ls-remote", "--")...), repo, redact.Plain(tag))
	return s.runner.CaptureInDir(log, "", args...)
}

// resolveAdvertisedRef returns the commit the remote advertises for the
// branch or tag with the exact name ref, or "" when the remote advertises no
// such ref. Branches take precedence over tags, matching "git clone --branch".
func (s *gitSource) resolveAdvertisedRef(b *ui.Task, repo redact.URL, ref string) (string, error) {
	args := append(redact.Args(util.GitArgs("ls-remote", "--")...), repo, redact.Plain("refs/heads/"+ref), redact.Plain("refs/tags/"+ref))
	bts, err := s.runner.CaptureInDir(b, "", args...)
	if err != nil {
		return "", errors.WithStack(err)
	}
	out := strings.TrimSpace(string(bts))
	if out == "" {
		return "", nil
	}
	// ls-remote output is sorted by ref name, so refs/heads sorts first.
	line, _, _ := strings.Cut(out, "\n")
	sha, _, ok := strings.Cut(line, "\t")
	if !ok {
		return "", errors.Errorf("invalid ls-remote output: %s", line)
	}
	return sha, nil
}

// checkoutGitCommit fetches a single commit by SHA and checks it out.
//
// A commit SHA cannot be passed to "git clone --branch", so initialise an
// empty repository and fetch just the commit instead. This requires the
// server to allow fetching by commit SHA (GitHub and GitLab both do).
func (s *gitSource) checkoutGitCommit(b *ui.Task, root string, repo redact.URL, sha, checkoutDir string) error {
	if err := s.runner.RunInDir(b, root, redact.Args("git", "init", "--", checkoutDir)...); err != nil {
		return errors.WithStack(err)
	}
	args := append(redact.Args(util.GitArgs("fetch", "--depth=1", "--")...), repo, redact.Plain(sha))
	if err := s.runner.RunInDir(b, checkoutDir, args...); err != nil {
		return errors.WithStack(err)
	}
	return errors.WithStack(s.runner.RunInDir(b, checkoutDir, redact.Args("git", "checkout", "--detach", "FETCH_HEAD")...))
}

// isFullGitSHA reports whether ref is a full lowercase hex commit hash
// (40 characters for SHA-1, 64 for SHA-256).
func isFullGitSHA(ref string) bool {
	if len(ref) != 40 && len(ref) != 64 {
		return false
	}
	for _, r := range ref {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func parseGitURL(source redact.URL) (repo redact.URL, tag string, err error) {
	parts := strings.SplitN(source.Reveal(), "#", 2)
	repo = redact.URL(parts[0])

	if err := util.ValidateGitURL(repo); err != nil {
		return "", "", errors.WithStack(err)
	}

	if len(parts) > 1 {
		tag = parts[1]
	}
	return repo, tag, nil
}
