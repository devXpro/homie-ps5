// Package store keeps the registered consoles, the apps seen on them, the launch macro and the PSN link in ps5.json
// inside the plugin data dir.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/devXpro/homie-ps5/ps5"
)

// FileName is the store file inside the data dir.
const FileName = "ps5.json"

// Console is one registered PS5.
type Console struct {
	ID          string          `json:"id"`          // short and stable, e.g. "ps5"
	Name        string          `json:"name"`        // what people call it, e.g. "Living room PS5"
	Addr        string          `json:"addr"`        // IPv4 address on the LAN
	HostID      string          `json:"hostId"`      // the console's host id, hex; it survives an address change
	Credentials ps5.Credentials `json:"credentials"` // secret: what registration returned
	Apps        []App           `json:"apps,omitempty"`
}

// App is an app or game seen running on a console, or launched through the plugin.
type App struct {
	TitleID      string    `json:"titleId,omitempty"`
	Name         string    `json:"name"`
	LastLaunched time.Time `json:"lastLaunched,omitzero"`
}

// PSN is the link to a PSN account. The plugin only keeps it; internal/psn fills and reads it.
type PSN struct {
	AccountID    string          `json:"accountId"`
	RefreshToken string          `json:"refreshToken,omitempty"` // secret
	Data         json.RawMessage `json:"data,omitempty"`         // anything else internal/psn needs to keep; secret
}

// Game is a game of a PSN account.
type Game struct {
	TitleID    string    `json:"titleId,omitempty"`
	Name       string    `json:"name"`
	Platform   string    `json:"platform,omitempty"` // "PS5", "PS4"
	LastPlayed time.Time `json:"lastPlayed,omitzero"`
}

// ErrNotFound means no console has the given id.
var ErrNotFound = errors.New("no such console")

// ErrExists means the id is already taken.
var ErrExists = errors.New("a console with this id already exists")

type file struct {
	Consoles []Console `json:"consoles"`
	Macro    *Macro    `json:"macro,omitempty"`
	PSN      *PSN      `json:"psn,omitempty"`
}

// Store reads and writes ps5.json. Every call reads the file again, so edits by hand are picked up; writes are
// atomic and keep the file at mode 0600.
type Store struct {
	path string
	mu   sync.Mutex
}

// New returns the store for dir/ps5.json. The file is created on the first write.
func New(dir string) *Store {
	return &Store{path: filepath.Join(dir, FileName)}
}

// List returns every console in the order they were added.
func (s *Store) List() ([]Console, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.load()
	return f.Consoles, err
}

// Get returns the console with the given id.
func (s *Store) Get(id string) (Console, error) {
	cs, err := s.List()
	if err != nil {
		return Console{}, err
	}
	i := slices.IndexFunc(cs, func(c Console) bool { return c.ID == id })
	if i < 0 {
		return Console{}, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	return cs[i], nil
}

// Add appends a new console; its id must be free.
func (s *Store) Add(c Console) error {
	if c.ID == "" {
		return errors.New("store: console id is empty")
	}
	return s.modify(func(f *file) error {
		if slices.ContainsFunc(f.Consoles, func(x Console) bool { return x.ID == c.ID }) {
			return fmt.Errorf("%w: %q", ErrExists, c.ID)
		}
		f.Consoles = append(f.Consoles, c)
		return nil
	})
}

// Update changes the console with the given id in place; fn must not change the id.
func (s *Store) Update(id string, fn func(*Console)) (Console, error) {
	var out Console
	err := s.modify(func(f *file) error {
		i := slices.IndexFunc(f.Consoles, func(c Console) bool { return c.ID == id })
		if i < 0 {
			return fmt.Errorf("%w: %q", ErrNotFound, id)
		}
		fn(&f.Consoles[i])
		f.Consoles[i].ID = id
		out = f.Consoles[i]
		return nil
	})
	return out, err
}

// Remove deletes the console with the given id, its credentials and its apps.
func (s *Store) Remove(id string) error {
	return s.modify(func(f *file) error {
		i := slices.IndexFunc(f.Consoles, func(c Console) bool { return c.ID == id })
		if i < 0 {
			return fmt.Errorf("%w: %q", ErrNotFound, id)
		}
		f.Consoles = slices.Delete(f.Consoles, i, i+1)
		return nil
	})
}

// RememberApp records an app seen on the console. An app is the same one when the title ids match, or when either
// has none and the names match without regard to case. A known app keeps its last launch time unless a.LastLaunched
// is set; nothing is written when nothing changes. An app without a name is ignored.
func (s *Store) RememberApp(consoleID string, a App) error {
	if strings.TrimSpace(a.Name) == "" {
		return nil
	}
	return s.modifyIfChanged(func(f *file) (bool, error) {
		i := slices.IndexFunc(f.Consoles, func(c Console) bool { return c.ID == consoleID })
		if i < 0 {
			return false, fmt.Errorf("%w: %q", ErrNotFound, consoleID)
		}
		c := &f.Consoles[i]
		j := slices.IndexFunc(c.Apps, func(x App) bool { return sameApp(x, a) })
		if j < 0 {
			c.Apps = append(c.Apps, a)
			return true, nil
		}
		old := c.Apps[j]
		merged := old
		if a.TitleID != "" {
			merged.TitleID = a.TitleID
		}
		merged.Name = a.Name
		if !a.LastLaunched.IsZero() {
			merged.LastLaunched = a.LastLaunched
		}
		if merged.LastLaunched.Equal(old.LastLaunched) && merged.TitleID == old.TitleID && merged.Name == old.Name {
			return false, nil
		}
		c.Apps[j] = merged
		return true, nil
	})
}

func sameApp(a, b App) bool {
	if a.TitleID != "" && b.TitleID != "" {
		return a.TitleID == b.TitleID
	}
	return strings.EqualFold(a.Name, b.Name)
}

// Macro returns the launch macro: the stored one, or the default; fields left at zero take their default.
func (s *Store) Macro() (Macro, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.load()
	if err != nil {
		return Macro{}, err
	}
	if f.Macro == nil {
		return DefaultMacro(), nil
	}
	return f.Macro.WithDefaults(), nil
}

// SetMacro stores m after filling its zero fields with the defaults and validating it. It returns the stored macro.
func (s *Store) SetMacro(m Macro) (Macro, error) {
	m = m.WithDefaults()
	if err := m.Validate(); err != nil {
		return Macro{}, err
	}
	err := s.modify(func(f *file) error {
		f.Macro = &m
		return nil
	})
	return m, err
}

// ResetMacro forgets the stored macro, so the default applies again.
func (s *Store) ResetMacro() error {
	return s.modify(func(f *file) error {
		f.Macro = nil
		return nil
	})
}

// PSN returns the PSN link; ok is false when none is stored.
func (s *Store) PSN() (link PSN, ok bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.load()
	if err != nil || f.PSN == nil {
		return PSN{}, false, err
	}
	return *f.PSN, true, nil
}

// SetPSN stores the PSN link.
func (s *Store) SetPSN(p PSN) error {
	return s.modify(func(f *file) error {
		f.PSN = &p
		return nil
	})
}

func (s *Store) modify(fn func(*file) error) error {
	return s.modifyIfChanged(func(f *file) (bool, error) { return true, fn(f) })
}

// modifyIfChanged loads the file, runs fn, and saves when fn says it changed something.
func (s *Store) modifyIfChanged(fn func(*file) (bool, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.load()
	if err != nil {
		return err
	}
	changed, err := fn(&f)
	if err != nil || !changed {
		return err
	}
	return s.save(f)
}

func (s *Store) load() (file, error) {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return file{}, nil
	}
	if err != nil {
		return file{}, fmt.Errorf("store: %w", err)
	}
	if strings.TrimSpace(string(raw)) == "" {
		return file{}, nil
	}
	var f file
	if err := json.Unmarshal(raw, &f); err != nil {
		return file{}, fmt.Errorf("store: %s: %w", s.path, err)
	}
	return f, nil
}

// save writes the file through a temporary file in the same dir and a rename.
func (s *Store) save(f file) error {
	if f.Consoles == nil {
		f.Consoles = []Console{}
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	raw = append(raw, '\n')
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	tmp, err := os.CreateTemp(dir, FileName+".*.tmp")
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // a no-op after the rename
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("store: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("store: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("store: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}
