// Command release-sign signs and verifies LandRemote release checksum manifests.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"landremote/internal/releasesig"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: release-sign <keygen|pubkey|sign|verify> [flags]")
	}
	command := args[0]
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	args = args[1:]
	switch command {
	case "keygen":
		out := flags.String("out", "", "private key output path")
		pubOut := flags.String("pub-out", "", "optional public key output path")
		if err := parseFlags(flags, args, "out"); err != nil {
			return err
		}
		return keygen(*out, *pubOut, stdout)
	case "pubkey":
		key := flags.String("key", "", "private key PEM path")
		if err := parseFlags(flags, args, "key"); err != nil {
			return err
		}
		priv, err := readPrivateKey(*key)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, releasesig.FormatPublicKey(priv.Public().(ed25519.PublicKey)))
		return err
	case "sign":
		b2 := flags.String("b2-installer", "", "generate a B2 descriptor and two-entry SUMS alongside this installer")
		format := flags.String("format", "v1", "signature format (v1 or v2)")
		critical := flags.Bool("security-critical", false, "mark V2 release security critical")
		key := flags.String("key", "", "private key PEM path")
		version := flags.String("version", "", "release version")
		sums := flags.String("sums", "", "checksum manifest path")
		out := flags.String("out", "", "signature output path")
		if err := parseFlags(flags, args, "key", "version", "sums", "out"); err != nil {
			return err
		}
		specified := false
		flags.Visit(func(f *flag.Flag) {
			if f.Name == "security-critical" {
				specified = true
			}
		})
		if *format != "v1" && *format != "v2" {
			return errors.New("expected -format v1 or v2")
		}
		if *format == "v1" && specified {
			return errors.New("-security-critical requires -format v2")
		}
		return sign(*key, *version, *sums, *out, *format, *critical, *b2)
	case "verify":
		b2 := flags.String("b2-installer", "", "also verify this B2 installer and its sibling release descriptor")
		pub := flags.String("pub", "", "base64 public key or comma-separated key list")
		version := flags.String("version", "", "release version")
		sums := flags.String("sums", "", "checksum manifest path")
		sig := flags.String("sig", "", "signature path")
		if err := parseFlags(flags, args, "pub", "version", "sums", "sig"); err != nil {
			return err
		}
		return verify(*pub, *version, *sums, *sig, *b2, stdout)
	default:
		return fmt.Errorf("unknown release-sign command %q", command)
	}
}

func parseFlags(flags *flag.FlagSet, args []string, required ...string) error {
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("%s does not accept positional arguments", flags.Name())
	}
	for _, name := range required {
		if flags.Lookup(name).Value.String() == "" {
			return fmt.Errorf("%s requires -%s", flags.Name(), name)
		}
	}
	return nil
}

func keygen(keyPath, pubPath string, stdout io.Writer) error {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	pemBytes, err := releasesig.MarshalPrivateKeyPEM(priv)
	if err != nil {
		return err
	}
	if err := writeNewFile(keyPath, pemBytes, 0600); err != nil {
		return fmt.Errorf("write private key: %w", err)
	}
	pubText := releasesig.FormatPublicKey(pub)
	if pubPath != "" {
		if err := writeNewFile(pubPath, []byte(pubText+"\n"), 0644); err != nil {
			return errors.Join(fmt.Errorf("write public key: %w", err), os.Remove(keyPath))
		}
	}
	_, err = fmt.Fprintf(stdout, "key_id=%s\npublic_key=%s\n", releasesig.KeyID(pub), pubText)
	return err
}

func writeNewFile(path string, data []byte, mode os.FileMode) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

func readPrivateKey(path string) (ed25519.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read private key: %w", err)
	}
	return releasesig.ParsePrivateKeyPEM(data)
}

func sign(keyPath, version, sumsPath, sigPath, format string, critical bool, b2 string) error {
	priv, err := readPrivateKey(keyPath)
	if err != nil {
		return err
	}
	var descriptor, sums []byte
	if b2 != "" {
		release, e := describeInstaller(version, b2, sumsPath, sigPath)
		if e != nil {
			return e
		}
		descriptor, err = json.MarshalIndent(release, "", "  ")
		if err != nil {
			return err
		}
		descriptor = append(descriptor, '\n')
		sums = []byte(fmt.Sprintf("%s  %s\n%x  %s\n", release.SHA256, release.Installer, sha256.Sum256(descriptor), releasesig.B2DescriptorName(version)))
	} else {
		sums, err = os.ReadFile(sumsPath)
	}
	if err != nil {
		return fmt.Errorf("read checksum manifest: %w", err)
	}
	var signature []byte
	if format == "v2" {
		signature, err = releasesig.SignManifestV2(priv, version, time.Now(), sums, critical)
	} else {
		signature, _, err = releasesig.SignSums(priv, version, sums, time.Now())
	}
	if err != nil {
		return err
	}
	if b2 == "" {
		return os.WriteFile(sigPath, signature, 0644)
	}
	if _, err = releasesig.VerifyB2Release([]ed25519.PublicKey{priv.Public().(ed25519.PublicKey)}, version, sums, signature, descriptor); err != nil {
		return err
	}
	// Never overwrite an existing (possibly A-line) release in the same directory.
	descPath := filepath.Join(filepath.Dir(b2), releasesig.B2DescriptorName(version))
	if err = writeNewFile(descPath, descriptor, 0644); err != nil {
		return err
	}
	if err = writeNewFile(sumsPath, sums, 0644); err != nil {
		return errors.Join(err, os.Remove(descPath))
	}
	if err = writeNewFile(sigPath, signature, 0644); err != nil {
		return errors.Join(err, os.Remove(sumsPath), os.Remove(descPath))
	}
	return nil
}

func describeInstaller(version, path, sums, signature string) (releasesig.B2Release, error) {
	if filepath.Base(path) != releasesig.B2InstallerName(version) ||
		filepath.Clean(sums) != filepath.Join(filepath.Dir(path), "SHA256SUMS.txt") || filepath.Clean(signature) != filepath.Clean(sums)+".sig" {
		return releasesig.B2Release{}, errors.New("B2 requires exact asset names in one directory")
	}
	f, err := os.Open(path)
	if err != nil {
		return releasesig.B2Release{}, err
	}
	defer f.Close()
	return releasesig.DescribeB2(version, f)
}

func readBounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, limit+1))
}

func verify(publicKeys, version, sumsPath, sigPath, b2 string, stdout io.Writer) error {
	pubs, err := releasesig.ParsePublicKeys(publicKeys)
	if err != nil {
		return err
	}
	var sums []byte
	if b2 != "" {
		sums, err = readBounded(sumsPath, releasesig.MaxB2SumsSize)
	} else {
		sums, err = os.ReadFile(sumsPath)
	}
	if err != nil {
		return fmt.Errorf("read checksum manifest: %w", err)
	}
	signature, err := readBounded(sigPath, releasesig.MaxSignatureFileSize)
	if err != nil {
		return fmt.Errorf("read signature: %w", err)
	}
	if b2 != "" {
		descriptor, err := readBounded(filepath.Join(filepath.Dir(b2), releasesig.B2DescriptorName(version)), releasesig.MaxB2DescriptorSize)
		if err != nil {
			return err
		}
		want, err := releasesig.VerifyB2Release(pubs, version, sums, signature, descriptor)
		if err != nil {
			return err
		}
		got, err := describeInstaller(version, b2, sumsPath, sigPath)
		if err != nil {
			return err
		}
		if got != want {
			return errors.New("B2 installer does not match signed descriptor")
		}
	}
	envelope, err := releasesig.VerifyManifest(pubs, version, sums, signature)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "verified key_id=%s version=%s format=%s security_critical=%t\n", envelope.KeyID, envelope.Version, envelope.Format, envelope.SecurityCritical)
	return err
}
