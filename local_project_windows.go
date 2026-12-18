package main

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

func (m *manager) deployLocal(files []string, p project) (string, error) {
	if err := p.validate(); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "dockermanager-")
	if err != nil {
		return "", err
	}
	queued := false
	defer func() {
		if !queued {
			_ = os.RemoveAll(dir)
		}
	}()
	source := filepath.Join(dir, "source")
	if err := os.Mkdir(source, 0700); err != nil {
		return "", err
	}
	if err := copyLocalProject(source, files); err != nil {
		return "", err
	}
	id, err := m.queueBuild(dir, source, p)
	queued = err == nil
	return id, err
}

func copyLocalProject(dst string, paths []string) error {
	if len(paths) == 0 || len(paths) > maxFiles {
		return errors.New("выберите от 1 до 4000 файлов проекта или папку")
	}
	if len(paths) == 1 && strings.EqualFold(filepath.Ext(paths[0]), ".zip") {
		info, err := os.Lstat(paths[0])
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			if info.Size() > maxUpload {
				return errors.New("размер ZIP превышает 64 МБ")
			}
			z, err := zip.OpenReader(paths[0])
			if err != nil {
				return err
			}
			defer z.Close()
			return extractZIP(&z.Reader, dst)
		}
	}

	remaining, count := int64(maxUpload), 0
	for _, root := range paths {
		base := filepath.Dir(root)
		if base == root {
			return errors.New("выберите папку проекта вместо диска целиком")
		}
		err := filepath.WalkDir(root, func(file string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if skipProjectEntry(entry.Name()) {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if entry.IsDir() {
				return nil
			}
			if !entry.Type().IsRegular() {
				return fmt.Errorf("ссылки и специальные файлы не поддерживаются: %s", file)
			}
			count++
			if count > maxFiles {
				return errors.New("в проекте больше 4000 файлов")
			}
			rel, err := filepath.Rel(base, file)
			if err != nil {
				return err
			}
			return saveFile(dst, filepath.ToSlash(rel), &remaining, func() (io.ReadCloser, error) {
				return os.Open(file)
			})
		})
		if err != nil {
			return err
		}
	}
	return nil
}
