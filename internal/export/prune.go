package export

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

var (
	exportName = regexp.MustCompile(`^(.+)-(\d{8}T\d{6}Z)(?:-\d+)?\.jsonl$`)
	tempName   = regexp.MustCompile(`^\.export-\d+\.jsonl\.tmp$`)
)

// Prune removes the export files in dir, and temp files a crash left there,
// that are more than days days old at now, and returns how many it removed.
// It keeps every file it can't tell Write made. One failing file doesn't stop
// the others.
func Prune(dir string, now time.Time, days int) (int, error) {
	if days <= 0 {
		return 0, nil
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("export: read directory: %w", err)
	}
	cutoff := now.UTC().AddDate(0, 0, -days)
	removed := 0
	var errs []error
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		old, err := expired(path, e, cutoff)
		if err == nil && old {
			if err = os.Remove(path); err == nil {
				removed++
			}
		}
		// Another lazybus may have removed it first.
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return removed, errors.Join(errs...)
}

// expired reports whether e is a file Write made before cutoff and nobody
// has changed since cutoff.
func expired(path string, e fs.DirEntry, cutoff time.Time) (bool, error) {
	name := exportName.FindStringSubmatch(e.Name())
	if !e.Type().IsRegular() || (name == nil && !tempName.MatchString(e.Name())) {
		return false, nil
	}
	info, err := e.Info()
	if err != nil {
		return false, err
	}
	if !info.ModTime().Before(cutoff) {
		return false, nil
	}
	if name == nil {
		return true, nil
	}
	exportedAt, err := time.Parse(timestampLayout, name[2])
	if err != nil || !exportedAt.Before(cutoff) {
		return false, nil
	}
	return writtenAs(path, name[1], name[2])
}

// writtenAs reports whether the first record in path gives the file the
// entity and timestamp in its name.
func writtenAs(path, prefix, ts string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var rec Record
	if err := json.NewDecoder(f).Decode(&rec); err != nil {
		return false, nil //nolint:nilerr // not a record, so not our file
	}
	return rec.SchemaVersion >= 1 &&
		sanitizeEntity(rec.Entity.Path) == prefix &&
		rec.ExportedAt.UTC().Format(timestampLayout) == ts, nil
}
