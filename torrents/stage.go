package torrents

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Stage is a random directory name recorded with the job. Never adopt an
// existing folder just because its name looks like an info hash.
func (i *Item) staging() string { return filepath.Join(i.Root, ".homeflix", i.Stage) }

func (i *Item) initStage() error {
	r, err := os.OpenRoot(i.Root)
	if err != nil {
		return err
	}
	defer r.Close()
	if err = r.Mkdir(".homeflix", 0700); err != nil && !os.IsExist(err) {
		return err
	}
	if st, e := r.Lstat(".homeflix"); e != nil || !st.IsDir() {
		return errors.New("unsafe downloads staging folder")
	}
	if i.Stage == "" {
		name := i.ID + "-" + rand.Text()
		if err := r.Mkdir(filepath.Join(".homeflix", name), 0700); err != nil {
			return err
		}
		i.Stage = name
	}
	if !i.validStage() {
		return errors.New("invalid download folder")
	}
	st, err := r.Lstat(filepath.Join(".homeflix", i.Stage))
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return errors.New("unsafe download folder")
	}
	return nil
}

func (i *Item) validStage() bool {
	return len(i.ID) == 40 && filepath.Base(i.Stage) == i.Stage && strings.HasPrefix(i.Stage, i.ID+"-")
}

func (i *Item) cleanup() {
	if !i.validStage() {
		return
	}
	r, err := os.OpenRoot(i.Root)
	if err != nil {
		return
	}
	defer r.Close()
	if st, e := r.Lstat(".homeflix"); e == nil && st.IsDir() {
		if r.RemoveAll(filepath.Join(".homeflix", i.Stage)) == nil {
			i.Stage = ""
		}
	}
}

type output struct {
	path string
	size int64
}

// Link exclusively before removing staging. If publication was interrupted,
// a link to the same inode is the only existing destination we can accept.
func (i *Item) publish(files []output) error {
	r, err := os.OpenRoot(i.Root)
	if err != nil {
		return err
	}
	defer r.Close()
	for _, f := range files {
		rel := f.path
		if !filepath.IsLocal(rel) || filepath.Clean(rel) != rel || strings.HasPrefix(rel, ".") {
			return errors.New("unsafe download name")
		}
		src := filepath.Join(".homeflix", i.Stage, rel)
		st, err := r.Lstat(src)
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() || st.Size() != f.size {
			return fmt.Errorf("%s is incomplete", rel)
		}
		dir := ""
		for _, name := range strings.Split(filepath.Dir(rel), string(filepath.Separator)) {
			if name == "." {
				continue
			}
			dir = filepath.Join(dir, name)
			if err := r.Mkdir(dir, 0755); err != nil && !os.IsExist(err) {
				return err
			}
			if s, e := r.Lstat(dir); e != nil || !s.IsDir() {
				return fmt.Errorf("unsafe destination %s", dir)
			}
		}
		if dest, err := r.Lstat(rel); err == nil && !os.SameFile(st, dest) {
			return fmt.Errorf("another file named %s is already there", rel)
		}
	}
	// Check the whole batch for conflicts before publishing its first file.
	for _, f := range files {
		rel := f.path
		src := filepath.Join(".homeflix", i.Stage, rel)
		if err := r.Link(src, rel); err != nil {
			st, e := r.Lstat(src)
			if e != nil {
				return e
			}
			if dest, e := r.Lstat(rel); e != nil || !os.SameFile(st, dest) {
				return fmt.Errorf("cannot save %s: %w", rel, err)
			}
		}
	}
	return nil
}
