// Command release-sign signs and verifies LandRemote release checksum manifests.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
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
		return sign(*key, *version, *sums, *out, *format, *critical)
	case "verify":
		pub := flags.String("pub", "", "base64 public key or comma-separated key list")
		version := flags.String("version", "", "release version")
		sums := flags.String("sums", "", "checksum manifest path")
		sig := flags.String("sig", "", "signature path")
		if err := parseFlags(flags, args, "pub", "version", "sums", "sig"); err != nil {
			return err
		}
		return verify(*pub, *version, *sums, *sig, stdout)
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

func sign(keyPath, version, sumsPath, sigPath, format string, critical bool) error {
	priv, err := readPrivateKey(keyPath)
	if err != nil {
		return err
	}
	sums, err := os.ReadFile(sumsPath)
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
	return os.WriteFile(sigPath, signature, 0644)
}

func verify(publicKeys, version, sumsPath, sigPath string, stdout io.Writer) error {
	pubs, err := releasesig.ParsePublicKeys(publicKeys)
	if err != nil {
		return err
	}
	sums, err := os.ReadFile(sumsPath)
	if err != nil {
		return fmt.Errorf("read checksum manifest: %w", err)
	}
	file, err := os.Open(sigPath)
	if err != nil {
		return fmt.Errorf("open signature: %w", err)
	}
	defer file.Close()
	signature, err := io.ReadAll(io.LimitReader(file, releasesig.MaxSignatureFileSize+1))
	if err != nil {
		return fmt.Errorf("read signature: %w", err)
	}
	envelope, err := releasesig.VerifyManifest(pubs, version, sums, signature)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "verified key_id=%s version=%s format=%s security_critical=%t\n", envelope.KeyID, envelope.Version, envelope.Format, envelope.SecurityCritical)
	return err
}
