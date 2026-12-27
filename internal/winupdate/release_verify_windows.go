package winupdate

import (
	"errors"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
	"landremote/internal/managedstate"
	"landremote/internal/releasesig"
	"landremote/internal/rendezvous"
)

// ReleasePublicKeys is set at build time by the official packaging pipeline.
// Neither a caller-supplied digest nor the application's key list authorizes
// the privileged copy.
var ReleasePublicKeys string

func (e *B2Evidence) verify(version string) (releasesig.B2Release, error) {
	keys, err := releasesig.ParsePublicKeys(ReleasePublicKeys)
	if err != nil || e == nil {
		return releasesig.B2Release{}, managedstate.ErrRecovery
	}
	if order, err := rendezvous.CompareAppVersion(version, managedstate.MinimumVersion); err != nil || order < 0 {
		return releasesig.B2Release{}, errors.New("B2 target below minimum version")
	}
	return releasesig.VerifyB2Release(keys, version, e.Sums, e.Signature, e.Descriptor)
}

// The returned handle denies writes and deletes. Keep it alive until the
// operation that consumes these bytes reaches a definitive terminal state.
func VerifyB2Installer(path string, release releasesig.B2Release) (*os.File, error) {
	if filepath.Base(path) != releasesig.B2InstallerName(release.Version) {
		return nil, errors.New("unexpected B2 installer name")
	}
	f, err := stageOpenSource(path)
	if err != nil {
		return nil, err
	}
	if err = verifyB2Handle(f, release); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

func verifyB2Handle(f *os.File, want releasesig.B2Release) error {
	id, err := identifyFile(windows.Handle(f.Fd()))
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != want.Size || want.Size <= 0 || want.Size > releasesig.MaxB2InstallerSize {
		return errors.Join(err, errors.New("invalid B2 installer size"))
	}
	got, err := releasesig.DescribeB2(want.Version, io.NewSectionReader(f, 0, want.Size))
	if err != nil || got != want {
		return errors.Join(err, errors.New("B2 installer digest mismatch"))
	}
	again, err := identifyFile(windows.Handle(f.Fd()))
	if err != nil || again != id {
		return errors.Join(err, errors.New("B2 installer object changed"))
	}
	return nil
}

// VerifyB2Directory is an offline verification-only entry for a first hop
// before a service exists. It grants no permit and launches no executable.
func VerifyB2Directory(version, dir string) error {
	if !releaseVersion.MatchString(version) || len(version) > 128 {
		return errors.New("invalid B2 target")
	}
	pins, err := stagePinDirectory(dir)
	if err != nil {
		return err
	}
	defer pins.close()
	read := func(name string, limit int64) ([]byte, error) {
		f, err := stageOpenSource(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return io.ReadAll(io.LimitReader(f, limit+1))
	}
	var e B2Evidence
	if e.Sums, err = read("SHA256SUMS.txt", releasesig.MaxB2SumsSize); err != nil {
		return err
	}
	if e.Signature, err = read("SHA256SUMS.txt.sig", releasesig.MaxSignatureFileSize); err != nil {
		return err
	}
	if e.Descriptor, err = read(releasesig.B2DescriptorName(version), releasesig.MaxB2DescriptorSize); err != nil {
		return err
	}
	release, err := e.verify(version)
	if err != nil {
		return err
	}
	image, err := VerifyB2Installer(filepath.Join(dir, release.Installer), release)
	if err != nil {
		return err
	}
	return image.Close()
}
