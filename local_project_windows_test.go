package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWindowsCopiesFolder(t *testing.T) {
	source := filepath.Join(t.TempDir(), "Проект")
	if err := os.MkdirAll(filepath.Join(source, "node_modules"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"bot.py": "print('ok')", ".env": "TOKEN=private", "node_modules/stub": "vendor",
	} {
		if err := os.WriteFile(filepath.Join(source, filepath.FromSlash(name)), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}

	destination := t.TempDir()
	if err := copyLocalProject(destination, []string{source}); err != nil {
		t.Fatal(err)
	}
	root, err := projectRoot(destination)
	if err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Name() != "bot.py" {
		t.Fatalf("unexpected staged files: %v", files)
	}
	generated, err := dockerfile(root, "")
	if err != nil || generated == "" {
		t.Fatalf("cannot generate Dockerfile: %v", err)
	}
}
