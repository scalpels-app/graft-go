package graft

import (
	"bufio"
	"fmt"
	"os"
	"slices"
	"strings"
)

// LockFile is graft.lock, which pins the Laravel PHP app this app serves:
//
//	repository = "https://github.com/acme/shop"
//	branch     = "main"
//	commit     = "3f2a9c1e…"
//
//	# The PHP code marked #[Ported], as it was when Go took it over.
//	[ported]
//	'App\Jobs\ThankSigner' = "9f86d08…"
//
// graft.sh reads the pin to fetch the PHP app; graft:check compares the
// ported hashes with the PHP app's current code.
const LockFile = "graft.lock"

// Lock is graft.lock's contents.
type Lock struct {
	Repository, Branch, Commit string
	// Ported maps a #[Ported] class, or class::method, to the sha256 of its
	// code when it was ported.
	Ported map[string]string

	header []string // lines before [ported], kept as written
}

// ReadLock reads graft.lock at path. A missing file is an empty Lock.
func ReadLock(path string) (*Lock, error) {
	lock := &Lock{Ported: map[string]string{}}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return lock, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	section := ""
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		if trimmed == "[ported]" {
			section = "ported"
			continue
		}
		if section == "" {
			lock.header = append(lock.header, line)
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		key, value, ok := strings.Cut(trimmed, "=")
		if !ok {
			return nil, fmt.Errorf("%s: can't read %q", path, line)
		}
		key, value = unquote(strings.TrimSpace(key)), unquote(strings.TrimSpace(value))
		switch {
		case section == "ported":
			lock.Ported[key] = value
		case key == "repository":
			lock.Repository = value
		case key == "branch":
			lock.Branch = value
		case key == "commit":
			lock.Commit = value
		}
	}

	return lock, scanner.Err()
}

// Write writes the lock to path, keeping everything above [ported] as it was.
func (l *Lock) Write(path string) error {
	var b strings.Builder
	header := slices.Clone(l.header)
	for len(header) > 0 && strings.TrimSpace(header[len(header)-1]) == "" {
		header = header[:len(header)-1]
	}
	for _, line := range header {
		b.WriteString(line + "\n")
	}
	if len(l.Ported) > 0 {
		b.WriteString("\n# The PHP code marked #[Ported], as it was when Go took it over.\n# `app graft:check --accept` updates this after you port a change.\n[ported]\n")
		keys := make([]string, 0, len(l.Ported))
		for key := range l.Ported {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		for _, key := range keys {
			fmt.Fprintf(&b, "'%s' = %q\n", key, l.Ported[key])
		}
	}

	return os.WriteFile(path, []byte(b.String()), 0o644)
}

func unquote(s string) string {
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}
