package serve

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// SaveOptions says what to keep as the known state.
type SaveOptions struct {
	DB, Settings, Known string
	WithDatabase        bool
	// Replace allows a known state that is there already to be replaced; the
	// old file is kept beside the new one.
	Replace bool
	Getenv  func(string) string
	Now     time.Time
}

// SaveKnownState copies the settings, and with WithDatabase the database,
// into the known folder. It returns what it did, a line each.
func SaveKnownState(o SaveOptions) (did []string, err error) {
	if o.Known == "" {
		return nil, errors.New("no known state folder named")
	}
	st := &settingsStore{path: o.Settings, getenv: o.Getenv}
	f, err := st.load()
	if err != nil {
		return nil, fmt.Errorf("the settings would not start af serve, so they are not kept as the known state: %w", err)
	}
	if f.APIKey != "" {
		return nil, errKeyInFile
	}
	b, err := os.ReadFile(o.Settings)
	if errors.Is(err, fs.ErrNotExist) {
		b, did = []byte("{}\n"), append(did, "there is no settings file: the known state is empty settings (what the environment gives)")
	} else if err != nil {
		return nil, err
	}
	if o.WithDatabase {
		v, runs, err := fileVersion(o.DB)
		if err != nil {
			return nil, fmt.Errorf("database %s: %w", o.DB, err)
		}
		if !runs {
			return nil, fmt.Errorf("database %s (version %d) is not an af database", o.DB, v)
		}
	}
	names := []string{knownSettings}
	if o.WithDatabase {
		names = append(names, knownDatabase)
	}
	if err := os.MkdirAll(o.Known, 0o700); err != nil {
		return nil, err
	}
	old := map[string]bool{}
	for _, n := range names {
		p := filepath.Join(o.Known, n)
		if _, err := os.Lstat(p); err == nil {
			if !o.Replace {
				return nil, fmt.Errorf("%s exists: give --replace to replace it", p)
			}
			old[n] = true
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	// Written beside its place first, so that a failure leaves the old one.
	stamp := o.Now.UTC().Format("20060102T150405Z")
	put := func(n string, write func(tmp string) error) error {
		p := filepath.Join(o.Known, n)
		tmp := p + ".new-" + stamp
		if err := write(tmp); err != nil {
			return err
		}
		if old[n] {
			keep := p + ".replaced-" + stamp
			if _, err := os.Lstat(keep); err == nil {
				return fmt.Errorf("%s exists", keep)
			}
			if err := os.Rename(p, keep); err != nil {
				return err
			}
			did = append(did, "the old one is kept as "+keep)
		}
		if err := os.Rename(tmp, p); err != nil {
			return err
		}
		did = append(did, "saved "+p)
		return nil
	}
	if o.WithDatabase {
		if err := put(knownDatabase, func(tmp string) error { return seedCopy(o.DB, tmp) }); err != nil {
			return did, err
		}
	}
	return did, put(knownSettings, func(tmp string) error {
		w, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = w.Write(b)
		if cerr := w.Close(); err == nil {
			err = cerr
		}
		return err
	})
}

// seedCopy copies a database for later starts from it. What was refused and
// changed until now stays out of the copy: an instance started from it
// counts from nothing.
func seedCopy(from, to string) error {
	if err := copyDatabase(from, to); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", to)
	if err != nil {
		return err
	}
	defer db.Close()
	for _, t := range []string{"refusals", "settings_changes"} {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, t).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			if _, err := db.Exec(`DELETE FROM ` + t); err != nil {
				return err
			}
		}
	}
	return nil
}
