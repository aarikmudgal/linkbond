package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strings"
)

type settings struct {
	Relay     string `json:"relay"`
	Port      uint16 `json:"port"`
	Via       string `json:"via"`
	TestMiB   uint   `json:"test_mib"`
	RelayIPv6 bool   `json:"relay_ipv6"`
	ClientKey string `json:"client_key"`
	RelayKey  string `json:"relay_key"`
	dir       string
}

// Always use the installed executable's directory, even via PATH or sudo.
func loadSettings() (settings, error) {
	s := settings{Port: 7443, TestMiB: 128, ClientKey: "~/.linkbond/client.key", RelayKey: "relay.key"}
	exe, err := os.Executable()
	if err != nil {
		return s, err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return s, err
	}
	s.dir = filepath.Dir(exe)
	path := filepath.Join(s.dir, "linkbond.json")
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, fmt.Errorf("%s: %w", path, err)
	}
	if dec.Decode(new(any)) != io.EOF {
		return s, fmt.Errorf("%s: expected a single JSON object", path)
	}
	if s.Port == 0 || s.TestMiB < 1 || s.TestMiB > 4096 || s.ClientKey == "" || s.RelayKey == "" {
		return s, fmt.Errorf("%s: port must be 1–65535, test_mib 1–4096 and key paths nonempty", path)
	}
	return s, nil
}

func homeDir() (string, error) {
	if id := os.Getenv("SUDO_UID"); os.Geteuid() == 0 && id != "" {
		u, err := user.LookupId(id)
		if err != nil {
			return "", err
		}
		return u.HomeDir, nil
	}
	return os.UserHomeDir()
}

func (s settings) keyFile(path string) (string, error) {
	if rel, ok := strings.CutPrefix(path, "~/"); ok {
		home, err := homeDir()
		return filepath.Join(home, rel), err
	}
	if filepath.IsAbs(path) {
		return path, nil
	}
	return filepath.Join(s.dir, path), nil
}
