package warp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
)

// MaxPoolSize is the hard ceiling for the desired membership. It bounds what a
// membership file (or a POST /exits) may ask for, so a bad value cannot make
// the pool enroll an unbounded number of exits.
const MaxPoolSize = 64

const membershipVersion = 1

// membershipFile is the on-disk shape of membership.json. Only membership facts
// are stored, never secrets (no ids, private keys, tokens or IPs).
type membershipFile struct {
	Version int    `json:"version"`
	Stack   string `json:"stack"`
	Desired int    `json:"desired"`
	Standby int    `json:"standby"`
}

// MembershipStore persists the desired membership so an accepted add/remove
// survives a restart. Save runs before the pool mutates memory: a failed save
// leaves the pool unchanged (the API answers state_write_failed).
type MembershipStore interface {
	Save(desired int) error
	// Load returns the persisted desired count and whether the file was valid.
	// Absent, corrupt, unknown-version, foreign-stack or out-of-range content is
	// ignored (ok=false), never an error that blocks startup.
	Load() (desired int, ok bool)
}

// FileMembershipStore writes membership.json atomically (temp file in the same
// directory, fsync, rename over the destination) and validates strictly on load.
type FileMembershipStore struct {
	path  string
	stack string
	mu    sync.Mutex
}

// NewFileMembershipStore builds a store for path tied to one stack. A file
// written by another stack is ignored on load, because the exit pools of the
// two stacks are not interchangeable.
func NewFileMembershipStore(path, stack string) *FileMembershipStore {
	return &FileMembershipStore{path: path, stack: stack}
}

// Save atomically replaces the membership file with desired. The temporary file
// lives in the same directory as the destination so the rename is atomic on the
// same filesystem.
func (s *FileMembershipStore) Save(desired int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := json.Marshal(membershipFile{
		Version: membershipVersion,
		Stack:   s.stack,
		Desired: desired,
		Standby: 0, // standby is config-driven; never persisted
	})
	if err != nil {
		return err
	}

	dir := filepath.Dir(s.path)
	tmp, err := os.CreateTemp(dir, ".membership-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp membership file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		cleanup()
		return fmt.Errorf("write temp membership file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync temp membership file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("close temp membership file: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("rename membership file: %w", err)
	}
	return nil
}

// Load reads and strictly validates membership.json. Any problem is reported as
// one log line and ok=false so the process starts with the configured pool_size
// instead of failing.
func (s *FileMembershipStore) Load() (int, bool) {
	desired, err := s.load()
	if err != nil {
		log.Printf("WARP membership %s ignored: %v; using pool_size from config", s.path, err)
		return 0, false
	}
	return desired, true
}

func (s *FileMembershipStore) load() (int, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return 0, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var m membershipFile
	if err := dec.Decode(&m); err != nil {
		return 0, fmt.Errorf("decode: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return 0, fmt.Errorf("decode: trailing data after membership object")
	}
	if m.Version != membershipVersion {
		return 0, fmt.Errorf("unsupported version %d", m.Version)
	}
	if m.Stack != s.stack {
		return 0, fmt.Errorf("stack %q does not match configured %q", m.Stack, s.stack)
	}
	if m.Desired < 1 || m.Desired > MaxPoolSize {
		return 0, fmt.Errorf("desired %d outside [1, %d]", m.Desired, MaxPoolSize)
	}
	return m.Desired, nil
}
