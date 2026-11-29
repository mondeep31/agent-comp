// Package auth checks bearer API keys against a file of SHA-256 digests.
//
// The keys file holds one "name:sha256hex" entry per line, optionally followed
// by " # comment"; blank lines and lines starting with # are ignored. A name
// may have several keys, which is how a key is rotated without downtime: add
// a new key for the name, move the agent to it, then revoke the old one. Only
// digests are stored, so the file is not a secret on its own, but it should
// still be root-only.
package auth

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/mondeep31/agent-comp/internal/storage"
)

// TokenPrefix marks agent-comp API keys so they are easy to spot in leaks.
const TokenPrefix = "ac_"

// IDLen is the length of a key ID: a prefix of the hex digest, safe to show
// and log, that names one key in listings and revocations.
const IDLen = 8

type entry struct {
	name    string
	digest  [sha256.Size]byte
	comment string
}

// KeyInfo describes one key without revealing it.
type KeyInfo struct {
	Name    string `json:"name"`
	ID      string `json:"id"`
	Comment string `json:"comment,omitempty"`
}

func (e entry) info() KeyInfo {
	return KeyInfo{Name: e.name, ID: hex.EncodeToString(e.digest[:])[:IDLen], Comment: e.comment}
}

// Keys is a reloadable set of API key digests.
type Keys struct {
	path    string
	mu      sync.RWMutex
	entries []entry
}

// Load reads the keys file. A missing path is an error: running without auth
// is never a silent default.
func Load(path string) (*Keys, error) {
	k := &Keys{path: path}
	if err := k.Reload(); err != nil {
		return nil, err
	}
	return k, nil
}

// Reload re-reads the file, keeping the old keys on error.
func (k *Keys) Reload() error {
	if k.path == "" {
		return errors.New("auth: api_keys_file is not set")
	}
	f, err := os.Open(k.path)
	if err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	defer f.Close()
	entries, err := parse(bufio.NewScanner(f))
	if err != nil {
		return fmt.Errorf("auth: %s: %w", k.path, err)
	}
	k.mu.Lock()
	k.entries = entries
	k.mu.Unlock()
	return nil
}

func parse(sc *bufio.Scanner) ([]entry, error) {
	var out []entry
	digests := map[[sha256.Size]byte]bool{}
	for line := 1; sc.Scan(); line++ {
		e, ok, err := parseLine(sc.Text())
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		if !ok {
			continue
		}
		if digests[e.digest] {
			return nil, fmt.Errorf("line %d: the same key appears twice", line)
		}
		digests[e.digest] = true
		out = append(out, e)
	}
	return out, sc.Err()
}

// parseLine parses one line; ok is false for blank and comment lines.
func parseLine(text string) (e entry, ok bool, err error) {
	text = strings.TrimSpace(text)
	if text == "" || strings.HasPrefix(text, "#") {
		return entry{}, false, nil
	}
	text, comment, _ := strings.Cut(text, "#")
	name, hexDigest, found := strings.Cut(strings.TrimSpace(text), ":")
	if !found || name == "" {
		return entry{}, false, errors.New("want name:sha256hex")
	}
	raw, err := hex.DecodeString(hexDigest)
	if err != nil || len(raw) != sha256.Size {
		return entry{}, false, errors.New("digest must be 64 hex characters")
	}
	e = entry{name: name, comment: strings.TrimSpace(comment)}
	copy(e.digest[:], raw)
	return e, true, nil
}

// Authenticate returns the key's name. It compares against every entry in
// constant time so timing does not reveal which digest is closest.
func (k *Keys) Authenticate(token string) (string, bool) {
	if token == "" {
		return "", false
	}
	sum := sha256.Sum256([]byte(token))
	k.mu.RLock()
	defer k.mu.RUnlock()
	match := ""
	for _, e := range k.entries {
		if subtle.ConstantTimeCompare(sum[:], e.digest[:]) == 1 {
			match = e.name
		}
	}
	return match, match != ""
}

// Entries lists the loaded keys in file order.
func (k *Keys) Entries() []KeyInfo {
	k.mu.RLock()
	defer k.mu.RUnlock()
	out := make([]KeyInfo, 0, len(k.entries))
	for _, e := range k.entries {
		out = append(out, e.info())
	}
	return out
}

// Has reports whether any loaded key belongs to name.
func (k *Keys) Has(name string) bool {
	k.mu.RLock()
	defer k.mu.RUnlock()
	for _, e := range k.entries {
		if e.name == name {
			return true
		}
	}
	return false
}

// Len reports how many keys are loaded.
func (k *Keys) Len() int {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return len(k.entries)
}

// Generate returns a new random token and the keys-file line for it.
func Generate(name string) (token, line string, err error) {
	if name == "" || strings.ContainsAny(name, ": \t\n#") {
		return "", "", errors.New("auth: name must be non-empty without ':', '#' or whitespace")
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	token = TokenPrefix + base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(token))
	return token, name + ":" + hex.EncodeToString(sum[:]), nil
}

// ReadFile lists the keys in a keys file without loading them for use.
func ReadFile(path string) ([]KeyInfo, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	entries, err := parse(bufio.NewScanner(strings.NewReader(string(data))))
	if err != nil {
		return nil, fmt.Errorf("auth: %s: %w", path, err)
	}
	out := make([]KeyInfo, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.info())
	}
	return out, nil
}

// AppendKey adds a keys-file line from Generate, with an optional comment,
// to path, creating the file 0600 if needed. The file is replaced atomically
// and must stay valid: a line for a key already present is rejected.
func AppendKey(path, line, comment string) error {
	if strings.ContainsAny(comment, "\n") {
		return errors.New("auth: comment must be one line")
	}
	if _, ok, err := parseLine(line); err != nil {
		return fmt.Errorf("auth: invalid key line: %w", err)
	} else if !ok {
		return errors.New("auth: invalid key line: blank or comment")
	}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("auth: %w", err)
	}
	text := string(data)
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	text += line
	if comment != "" {
		text += " # " + comment
	}
	text += "\n"
	if _, err := parse(bufio.NewScanner(strings.NewReader(text))); err != nil {
		return fmt.Errorf("auth: %s: %w", path, err)
	}
	return writeKeysFile(path, []byte(text))
}

// writeKeysFile replaces the keys file, keeping its mode and owner: the
// installer lets an unprivileged acd read it through its group.
func writeKeysFile(path string, data []byte) error {
	mode, uid, gid := os.FileMode(0o600), -1, -1
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
		uid, gid = fileOwner(st)
	}
	return storage.WriteFileAtomicOwned(path, data, mode, uid, gid)
}

// RemoveKeys deletes the keys in path that match, keeping every other line
// (comments included) as it was, and returns what it removed. The file is
// replaced atomically.
func RemoveKeys(path string, match func(KeyInfo) bool) ([]KeyInfo, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	if _, err := parse(bufio.NewScanner(strings.NewReader(string(data)))); err != nil {
		return nil, fmt.Errorf("auth: %s: %w", path, err)
	}
	var (
		kept    []string
		removed []KeyInfo
	)
	for _, l := range strings.SplitAfter(string(data), "\n") {
		if e, ok, _ := parseLine(l); ok && match(e.info()) {
			removed = append(removed, e.info())
			continue
		}
		kept = append(kept, l)
	}
	if len(removed) == 0 {
		return nil, nil
	}
	if err := writeKeysFile(path, []byte(strings.Join(kept, ""))); err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	return removed, nil
}
