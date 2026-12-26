package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// walkStats records what a walk could not see, so the output can say so.
type walkStats struct {
	unreadable int // directories that could not be opened or listed
}

// note appends a line about anything the walk skipped.
func (ws walkStats) note(sb *strings.Builder) {
	if ws.unreadable > 0 {
		fmt.Fprintf(sb, "(%d directories could not be read and were skipped)\n", ws.unreadable)
	}
}

// walk visits start (a root-relative slash path, st its Lstat result) and,
// when it is a directory, everything below it: depth first, entries in name
// order, each directory before its contents. Only plain directories and
// regular files are visited; symbolic links and special files are skipped
// without being opened. A directory named .git below start is not entered.
// visit may return fs.SkipDir for a directory to skip its contents; any other
// error stops the walk and is returned. The context is checked before every
// entry.
//
// Directories are opened through openDir, so one swapped for a FIFO or a link
// after it was listed is refused rather than opened.
func (r *Root) walk(ctx context.Context, start string, st fs.FileInfo, visit func(p string, fi fs.FileInfo) error) (walkStats, error) {
	var ws walkStats
	err := r.walkEntry(ctx, start, st, start, visit, &ws)
	if errors.Is(err, fs.SkipDir) {
		err = nil
	}
	return ws, err
}

func (r *Root) walkEntry(ctx context.Context, p string, fi fs.FileInfo, start string, visit func(string, fs.FileInfo) error, ws *walkStats) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !fi.IsDir() {
		if fi.Mode().IsRegular() {
			return visit(p, fi)
		}
		return nil
	}
	if p != start && fi.Name() == ".git" {
		return nil
	}
	if err := visit(p, fi); err != nil {
		if errors.Is(err, fs.SkipDir) {
			return nil
		}
		return err
	}
	d, err := r.openDir(p, fi)
	if err != nil {
		ws.unreadable++
		return nil
	}
	names, err := d.Readdirnames(-1)
	d.Close()
	if err != nil {
		ws.unreadable++
		return nil
	}
	sort.Strings(names)
	for _, name := range names {
		child := path.Join(p, name)
		cfi, err := r.fsys.Lstat(filepath.FromSlash(child))
		if err != nil {
			continue // vanished since the listing
		}
		if err := r.walkEntry(ctx, child, cfi, start, visit, ws); err != nil {
			return err
		}
	}
	return nil
}

// openDir opens the root-relative slash path rel, given st, its Lstat result,
// only if it is a directory. Like openRegular it opens non-blocking through
// os.Root and checks that the opened file is the very directory that was
// checked, so a FIFO or link swapped in between can neither hang the caller
// nor be followed.
func (r *Root) openDir(rel string, st fs.FileInfo) (*os.File, error) {
	if !st.IsDir() {
		return nil, errors.New("not a directory")
	}
	f, err := r.fsys.OpenFile(filepath.FromSlash(rel), openFlags, 0)
	if err != nil {
		return nil, err
	}
	got, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !got.IsDir() || !os.SameFile(st, got) {
		f.Close()
		return nil, errors.New("directory changed while it was being opened")
	}
	return f, nil
}
