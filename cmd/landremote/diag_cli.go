package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"

	"landremote/internal/diag"
)

type storedDiagConfig struct {
	URL       string `json:"uploadUrl"`
	Protected string `json:"protectedToken,omitempty"`
}

var errDiagConfig = errors.New("invalid or inaccessible diagnostic configuration")

func diagConfigPath(dir string) (string, error) {
	p, err := updateConfigPath(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(p), "diag-config.json"), nil
}

func readDiagConfig(dir string) (storedDiagConfig, error) {
	var cfg storedDiagConfig
	path, err := diagConfigPath(dir)
	if err != nil {
		return cfg, errDiagConfig
	}
	raw, err := readUpdateFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil || decodeSettings(raw, &cfg, "uploadUrl") != nil {
		return storedDiagConfig{}, errDiagConfig
	}
	if cfg.URL != "" {
		if _, err = diag.ValidateUploadURL(cfg.URL); err != nil {
			return storedDiagConfig{}, errDiagConfig
		}
	} else if cfg.Protected != "" {
		return storedDiagConfig{}, errDiagConfig
	}
	return cfg, nil
}

func saveDiagConfig(dir, url, token string, clearToken bool) (storedDiagConfig, error) {
	var empty storedDiagConfig
	if url != "" {
		if _, err := diag.ValidateUploadURL(url); err != nil {
			return empty, err
		}
	}
	if !validUpdateToken(token) || token != "" && (clearToken || url == "" || strings.Contains(url, token)) {
		return empty, errDiagConfig
	}
	path, err := diagConfigPath(dir)
	if err != nil || prepareUpdateDir(filepath.Dir(path)) != nil {
		return empty, errDiagConfig
	}
	unlock, err := lockStore(path)
	if err != nil {
		return empty, errDiagConfig
	}
	defer unlock()
	cfg := storedDiagConfig{URL: url}
	if token != "" {
		// Bind the secret to the destination, including its path. A URL edit on
		// disk must never silently redirect a previously saved credential.
		cfg.Protected, err = protectUpdateToken(url + "\n" + token)
		if err != nil {
			return empty, errDiagConfig
		}
	} else if !clearToken && url != "" {
		old, e := readDiagConfig(dir)
		if e != nil {
			return empty, e
		}
		if old.URL == url {
			cfg.Protected = old.Protected
		}
	}
	if writePreferenceJSON(path, ".diag-config-*", cfg) != nil {
		return empty, errDiagConfig
	}
	return cfg, nil
}

func diagUploadConfig(dir, url, tokenFile string) (diag.UploadConfig, error) {
	cfg := diag.UploadConfig{URL: url, AppVersion: currentAppVersion()}
	var saved storedDiagConfig
	var err error
	if url == "" || tokenFile == "" {
		saved, err = readDiagConfig(dir)
		if err != nil {
			return cfg, err
		}
		if url == "" {
			cfg.URL = saved.URL
		}
	}
	if _, err = diag.ValidateUploadURL(cfg.URL); err != nil {
		return cfg, err
	}
	if tokenFile != "" {
		f, e := os.Open(tokenFile)
		if e != nil {
			return cfg, errors.New("cannot open diagnostic token file")
		}
		defer f.Close()
		data, e := io.ReadAll(io.LimitReader(f, maxUpdateToken+3))
		defer clear(data)
		cfg.Token = strings.TrimSpace(string(data))
		if e != nil || len(data) > maxUpdateToken+2 || cfg.Token == "" || !validUpdateToken(cfg.Token) {
			return cfg, errors.New("invalid diagnostic token file")
		}
	} else if cfg.URL == saved.URL && saved.Protected != "" {
		plain, e := unprotectUpdateToken(saved.Protected)
		dest, token, ok := strings.Cut(plain, "\n")
		if e != nil || !ok || dest != cfg.URL || token == "" || !validUpdateToken(token) {
			return cfg, errDiagConfig
		}
		cfg.Token = token
	}
	return cfg, nil
}

func diagOptions(dir, log string, status func() (bool, bool)) diag.Options {
	if status == nil {
		status = desktopServiceStatus
	}
	installed, running := status()
	return diag.Options{StateDir: dir, HostLogPath: log, AppVersion: currentAppVersion(), AppCommit: currentAppCommit(), ServiceInstalled: installed, ServiceRunning: running}
}

func uploadDiagnostics(ctx context.Context, opts diag.Options, url, tokenFile, keep string) (diag.UploadResult, error) {
	cfg, err := diagUploadConfig(opts.StateDir, url, tokenFile)
	if err != nil {
		return diag.UploadResult{}, err
	}
	if tokenFile != "" {
		secret, err := os.Stat(tokenFile)
		if err != nil {
			return diag.UploadResult{}, errors.New("cannot inspect diagnostic token file")
		}
		log := opts.HostLogPath
		if log == "" {
			log = filepath.Join(opts.StateDir, "host-service.log")
		}
		for _, path := range []string{log, keep, filepath.Join(opts.StateDir, "prefs.json"), filepath.Join(opts.StateDir, "super-screen-journal.json")} {
			if st, e := os.Stat(path); e == nil && os.SameFile(secret, st) {
				return diag.UploadResult{}, errors.New("diagnostic token file must be separate from bundle files")
			}
		}
	}
	if keep == "" {
		dir, e := os.MkdirTemp("", "landremote-diag-*")
		if e != nil {
			return diag.UploadResult{}, e
		}
		defer os.Remove(dir)
		opts.DefaultDir = dir
	}
	bundle, err := diag.ExportBundle(opts, keep)
	if err != nil {
		return diag.UploadResult{}, err
	}
	if keep == "" {
		defer os.Remove(bundle.Path)
	}
	return diag.UploadBundle(ctx, bundle.Path, cfg)
}

func diagCommand(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 || (args[0] != "export" && args[0] != "upload") {
		return errors.New("usage: landremote diag export | upload")
	}
	fs := flag.NewFlagSet("diag "+args[0], flag.ContinueOnError)
	dir := fs.String("state-dir", "", "state directory")
	log := fs.String("host-log", "", "host diagnostic .log file")
	var path, url, tokenFile string
	if args[0] == "export" {
		fs.StringVar(&path, "out", "", "destination .zip")
	} else {
		fs.StringVar(&path, "keep", "", "retain a copy at this .zip path")
		fs.StringVar(&url, "url", "", "HTTPS diagnostic server")
		fs.StringVar(&tokenFile, "token-file", "", "read bearer token from file")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected diagnostic arguments")
	}
	state, err := resolveDefaultStateDir(*dir)
	if err != nil {
		return err
	}
	opts := diagOptions(state, *log, nil)
	var result any
	if args[0] == "export" {
		result, err = diag.ExportBundle(opts, path)
	} else {
		result, err = uploadDiagnostics(ctx, opts, url, tokenFile, path)
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(result)
}
